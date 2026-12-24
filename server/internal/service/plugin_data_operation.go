package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
)

const (
	PluginDataOperation          = "plugin"
	pluginAssetGrantTTL          = 15 * time.Minute
	pluginAssetSyncDeadline      = 2 * time.Minute
	pluginAssetAsyncDeadline     = 2 * time.Hour
	MaxPluginDataOperationReport = 64 << 10
)

// PluginDataOperationExecution pins the installed tool that received the run.
// Its origin snapshot supplies the live binding and installation revocations.
type PluginDataOperationExecution struct {
	CapabilitySnapshotID        string   `json:"capability_snapshot_id"`
	BindingID                   string   `json:"binding_id"`
	BindingRevision             int64    `json:"binding_revision"`
	BindingRevocationGeneration int64    `json:"binding_revocation_generation"`
	RequiredScopes              []string `json:"required_scopes"`
	AuthorizationGeneration     int64    `json:"authorization_generation"`
	AgentID                     string   `json:"agent_id"`
	Provider                    string   `json:"provider"`
	ProviderID                  string   `json:"provider_id"`
	InstallationID              string   `json:"installation_id"`
	InstallationVersion         string   `json:"installation_version"`
	ManifestDigest              string   `json:"manifest_digest"`
	SchemaDigest                string   `json:"schema_digest"`
	CapabilityKey               string   `json:"capability_key"`
	ToolName                    string   `json:"tool_name"`
	Mode                        string   `json:"mode"`
	Result                      string   `json:"result"`
}

func DecodePluginDataOperationExecution(run db.DataOperationRun) (PluginDataOperationExecution, error) {
	var execution PluginDataOperationExecution
	if run.Operation != PluginDataOperation || json.Unmarshal(run.PluginExecution, &execution) != nil ||
		execution.AgentID == "" || execution.InstallationID == "" || execution.ToolName == "" ||
		execution.Mode != plugincontract.ManagedAssetSync && execution.Mode != plugincontract.ManagedAssetAsync ||
		execution.Result != plugincontract.ManagedAssetReport && execution.Result != plugincontract.ManagedAssetDataset {
		return execution, ErrDataOperationDenied
	}
	return execution, nil
}

type PluginDataOperationInput struct {
	DataOperationInput
	Execution PluginDataOperationExecution
	APIBase   string
}

// PluginDataOperationAuthority rechecks the originating capability and current
// member. It runs inside the same short transaction as transfer admission.
type PluginDataOperationAuthority func(context.Context, *db.Queries, db.DataOperationRun) error

func (s *DataOperationService) BeginPluginDataOperation(ctx context.Context, input PluginDataOperationInput, authorize PluginDataOperationAuthority) (plugincontract.ManagedAssetInvocation, error) {
	var invocation plugincontract.ManagedAssetInvocation
	if s == nil || s.Transfers == nil || s.Transfers.ready() != nil {
		return invocation, ErrAssetStorageDisabled
	}
	apiBase, err := url.Parse(input.APIBase)
	if err != nil || apiBase.Host == "" || apiBase.User != nil || apiBase.RawQuery != "" || apiBase.Fragment != "" ||
		(apiBase.Scheme != "https" && apiBase.Scheme != "http") {
		return invocation, ErrAssetStorageDisabled
	}
	if !input.WorkspaceID.Valid || !input.ActorID.Valid || !input.AssetID.Valid || !input.VersionID.Valid ||
		!input.Origin.AgentTaskID.Valid || !input.Origin.CapabilitySnapshotID.Valid ||
		strings.TrimSpace(input.IdempotencyKey) == "" || len(input.IdempotencyKey) > 200 ||
		len(input.FileIDs) > maxDataOperationFiles || authorize == nil {
		return invocation, ErrDataOperationInvalid
	}
	requested := make([]string, 0, len(input.FileIDs))
	seen := make(map[pgtype.UUID]bool, len(input.FileIDs))
	for _, id := range input.FileIDs {
		if !id.Valid || seen[id] {
			return invocation, ErrDataOperationInvalid
		}
		seen[id] = true
		requested = append(requested, id.String())
	}
	sort.Strings(requested)
	execution, err := json.Marshal(input.Execution)
	if err != nil {
		return invocation, err
	}
	digest, err := json.Marshal(struct {
		AssetID   string          `json:"asset_id"`
		VersionID string          `json:"version_id"`
		Files     []string        `json:"files"`
		Options   json.RawMessage `json:"options"`
		Execution json.RawMessage `json:"execution"`
	}{input.AssetID.String(), input.VersionID.String(), requested, input.Options, execution})
	if err != nil {
		return invocation, ErrDataOperationInvalid
	}
	requestDigest := dataOperationOptionsDigest(digest)
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return invocation, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if _, err := q.LockAssetTransferWorkspace(ctx, input.WorkspaceID); err != nil {
		return invocation, err
	}
	if _, err := q.LockAssetTransferMember(ctx, db.LockAssetTransferMemberParams{WorkspaceID: input.WorkspaceID, UserID: input.ActorID}); err != nil {
		return invocation, ErrDataOperationDenied
	}
	idempotency := db.GetDataOperationByIdempotencyKeyParams{
		WorkspaceID: input.WorkspaceID, CreatedBy: input.ActorID, IdempotencyKey: input.IdempotencyKey,
	}
	pin := db.DataOperationRun{
		WorkspaceID: input.WorkspaceID, CreatedBy: input.ActorID, Operation: PluginDataOperation, PluginExecution: execution,
		OriginAgentTaskID: input.Origin.AgentTaskID, OriginCapabilitySnapshotID: input.Origin.CapabilitySnapshotID,
	}
	if err := authorize(ctx, q, pin); err != nil {
		return invocation, err
	}
	prior, err := q.GetDataOperationByIdempotencyKey(ctx, idempotency)
	if err == nil {
		if prior.RequestDigest != requestDigest || prior.Operation != PluginDataOperation {
			return invocation, ErrDataOperationConflict
		}
		result := pluginDataOperationResult(prior)
		return plugincontract.ManagedAssetInvocation{Run: &result}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return invocation, err
	}
	version, files, err := s.resolveDataOperationSource(ctx, q, input.DataOperationInput, requested)
	if err != nil {
		return invocation, err
	}
	if len(files) == 0 {
		return invocation, ErrDataOperationInvalid
	}
	source, err := json.Marshal(files)
	if err != nil {
		return invocation, err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return invocation, err
	}
	token := plugincontract.ManagedAssetTokenPrefix + base64.RawURLEncoding.EncodeToString(random[:])
	now := time.Now().UTC()
	duration := pluginAssetAsyncDeadline
	if input.Execution.Mode == plugincontract.ManagedAssetSync {
		duration = pluginAssetSyncDeadline
	}
	deadline := now.Add(duration)
	expires := now.Add(min(duration, pluginAssetGrantTTL))
	row, err := q.CreatePluginDataOperation(ctx, db.CreatePluginDataOperationParams{
		ID: dbid.NewV7(), WorkspaceID: input.WorkspaceID, AssetID: input.AssetID,
		SourceVersionID: version.ID, SourceManifestDigest: version.ManifestDigest.String, SourceFiles: source,
		Options: input.Options, RequestDigest: requestDigest, IdempotencyKey: input.IdempotencyKey, CreatedBy: input.ActorID,
		OriginAgentTaskID: pin.OriginAgentTaskID, OriginCapabilitySnapshotID: pin.OriginCapabilitySnapshotID,
		PluginExecution: execution, PluginTokenHash: pgtype.Text{String: pluginDataOperationTokenHash(token), Valid: true},
		PluginGrantUntil: transferTime(expires), PluginDeadlineAt: transferTime(deadline),
	})
	if err != nil {
		return invocation, err
	}
	if err := tx.Commit(ctx); err != nil {
		return invocation, err
	}
	result := pluginDataOperationResult(row)
	grant := plugincontract.ManagedAssetGrant{
		RunID: row.ID.String(), URL: apiBase.JoinPath("dataset-runs", row.WorkspaceID.String(), row.ID.String()).String(),
		Token: token, ExpiresAt: expires, DeadlineAt: deadline,
	}
	return plugincontract.ManagedAssetInvocation{Run: &result, Grant: &grant}, nil
}

// PluginDataOperationDispatchResult returns the platform's result after the
// transport attempt. A synchronous success must already have a verified result.
// An ambiguous delivery keeps the run available until its recorded deadline.
func (s *DataOperationService) PluginDataOperationDispatchResult(ctx context.Context, workspaceID, runID, taskID pgtype.UUID, execution PluginDataOperationExecution, confirmed bool) (plugincontract.ManagedAssetRun, error) {
	var result plugincontract.ManagedAssetRun
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	row, err := q.LockDataOperation(ctx, db.LockDataOperationParams{WorkspaceID: workspaceID, ID: runID})
	if err != nil {
		return result, err
	}
	pinned, err := DecodePluginDataOperationExecution(row)
	if err != nil || row.OriginAgentTaskID != taskID || !reflect.DeepEqual(pinned, execution) {
		return result, ErrDataOperationDenied
	}
	if row.Status == "running" && confirmed && pinned.Mode == plugincontract.ManagedAssetSync {
		row, err = finishPluginDataOperation(ctx, q, row, "failed", "plugin_result_missing", json.RawMessage(`{}`), pgtype.Text{})
		if err != nil {
			return result, err
		}
		if err := schedulePluginDataOperationOutputCleanup(ctx, q, row); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return result, err
	}
	return pluginDataOperationResult(row), nil
}

func pluginDataOperationResult(run db.DataOperationRun) plugincontract.ManagedAssetRun {
	result := plugincontract.ManagedAssetRun{
		ID: run.ID.String(), AssetID: run.AssetID.String(), SourceVersionID: run.SourceVersionID.String(),
		Status: run.Status, Revision: run.Revision, ErrorCode: run.ErrorCode,
	}
	if run.Status == "succeeded" {
		result.Report = run.Report
		if run.OutputVersionID.Valid {
			result.OutputVersionID = run.OutputVersionID.String()
		}
	}
	return result
}

func pluginDataOperationTokenHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// PluginDataOperationAccess is created by a verified bearer grant. All asset
// operations use its fixed scope and check the grant again when committing.
type PluginDataOperationAccess struct {
	service   *DataOperationService
	run       db.DataOperationRun
	tokenHash string
	authority PluginDataOperationAuthority
}

func (s *DataOperationService) OpenPluginDataOperation(ctx context.Context, workspaceID, id pgtype.UUID, token string, authority PluginDataOperationAuthority) (*PluginDataOperationAccess, error) {
	if s == nil || s.Transfers == nil {
		return nil, ErrAssetStorageDisabled
	}
	if len(token) != len(plugincontract.ManagedAssetTokenPrefix)+43 || !strings.HasPrefix(token, plugincontract.ManagedAssetTokenPrefix) || authority == nil {
		return nil, ErrDataOperationDenied
	}
	run, err := s.Queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: workspaceID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDataOperationDenied
	}
	if err != nil {
		return nil, err
	}
	hash := pluginDataOperationTokenHash(token)
	if !activePluginDataOperationGrant(run, hash) {
		return nil, ErrDataOperationDenied
	}
	return &PluginDataOperationAccess{service: s, run: run, tokenHash: hash, authority: authority}, nil
}

func activePluginDataOperationGrant(run db.DataOperationRun, hash string) bool {
	now := time.Now()
	return run.Operation == PluginDataOperation && run.PluginTokenHash.Valid &&
		subtle.ConstantTimeCompare([]byte(run.PluginTokenHash.String), []byte(hash)) == 1 &&
		run.PluginGrantUntil.Valid && run.PluginGrantUntil.Time.After(now) &&
		run.PluginDeadlineAt.Valid && run.PluginDeadlineAt.Time.After(now)
}

func (a *PluginDataOperationAccess) current(ctx context.Context, q *db.Queries, allowCompleted bool) (db.DataOperationRun, error) {
	row, err := q.LockDataOperation(ctx, db.LockDataOperationParams{WorkspaceID: a.run.WorkspaceID, ID: a.run.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrDataOperationDenied
	}
	if err != nil {
		return row, err
	}
	if !activePluginDataOperationGrant(row, a.tokenHash) || row.CancelRequested ||
		(row.Status != "running" && !(allowCompleted && row.Status == "succeeded")) {
		return row, ErrDataOperationDenied
	}
	if err := a.authority(ctx, q, row); err != nil {
		return row, err
	}
	if row.Status == "succeeded" {
		return row, nil
	}
	return row, verifyDataOperationSourceManifest(ctx, q, row)
}

func (a *PluginDataOperationAccess) transaction(ctx context.Context, allowCompleted bool, fn func(*db.Queries, db.DataOperationRun) error) error {
	transfers := a.scopedTransfersForState(pgtype.UUID{}, allowCompleted)
	return transfers.transaction(ctx, a.run.WorkspaceID, a.run.CreatedBy, func(q *db.Queries, _ db.Member) error {
		row, err := a.current(ctx, q, allowCompleted)
		if err != nil {
			return err
		}
		return fn(q, row)
	})
}

type PluginDataOperationSource struct {
	AssetID        string              `json:"asset_id"`
	VersionID      string              `json:"version_id"`
	ManifestDigest string              `json:"manifest_digest"`
	Files          []DataOperationFile `json:"files"`
}

func (a *PluginDataOperationAccess) Source(ctx context.Context) (PluginDataOperationSource, error) {
	var source PluginDataOperationSource
	err := a.transaction(ctx, false, func(_ *db.Queries, run db.DataOperationRun) error {
		files, err := decodeDataOperationFiles(run.SourceFiles)
		source = PluginDataOperationSource{run.AssetID.String(), run.SourceVersionID.String(), run.SourceManifestDigest, files}
		return err
	})
	return source, err
}

func (a *PluginDataOperationAccess) Renew(ctx context.Context) (time.Time, error) {
	var expires time.Time
	err := a.transaction(ctx, false, func(q *db.Queries, run db.DataOperationRun) error {
		row, err := q.RenewPluginDataOperationGrant(ctx, db.RenewPluginDataOperationGrantParams{
			WorkspaceID: run.WorkspaceID, ID: run.ID, GrantUntil: transferTime(time.Now().UTC().Add(pluginAssetGrantTTL)),
		})
		expires = row.PluginGrantUntil.Time
		return err
	})
	return expires, err
}

func (a *PluginDataOperationAccess) scopedTransfers(output pgtype.UUID) *AssetTransferService {
	return a.scopedTransfersForState(output, false)
}

func (a *PluginDataOperationAccess) scopedTransfersForState(output pgtype.UUID, allowCompleted bool) *AssetTransferService {
	transfers := *a.service.Transfers
	transfers.pluginOutputVersion = output
	transfers.serviceIdentity = true
	transfers.scopeGuard = func(ctx context.Context, q *db.Queries) error {
		run, err := a.current(ctx, q, allowCompleted)
		if err == nil && output.Valid && run.OutputVersionID != output {
			err = ErrDataOperationDenied
		}
		return err
	}
	return &transfers
}

func (a *PluginDataOperationAccess) SourceFile(ctx context.Context, fileID pgtype.UUID) (ManagedFile, error) {
	files, err := decodeDataOperationFiles(a.run.SourceFiles)
	if err != nil {
		return ManagedFile{}, err
	}
	for _, file := range files {
		if file.ID != fileID.String() {
			continue
		}
		grant, err := a.scopedTransfers(pgtype.UUID{}).AuthorizeFile(ctx, a.run.WorkspaceID, a.run.AssetID, a.run.SourceVersionID, fileID, a.run.CreatedBy)
		if err == nil && (grant.SHA256 != file.SHA256 || grant.Size != file.SizeBytes || grant.File.RelativePath != file.RelativePath) {
			err = ErrDataOperationConflict
		}
		return grant, err
	}
	return ManagedFile{}, ErrDataOperationDenied
}

type PluginDataOperationOutput struct {
	VersionID string              `json:"version_id"`
	Revision  int64               `json:"revision"`
	Files     []DataOperationFile `json:"files"`
}

func (a *PluginDataOperationAccess) DeclareOutput(ctx context.Context, files []AssetFileInput) (PluginDataOperationOutput, error) {
	var output PluginDataOperationOutput
	execution, err := DecodePluginDataOperationExecution(a.run)
	if err != nil || execution.Result != plugincontract.ManagedAssetDataset {
		return output, ErrDataOperationDenied
	}
	declaration := AssetVersionInput{Label: "output", SourceSummary: "Plugin data operation", Files: files}
	if len(files) == 0 || normalizeAssetVersion(&declaration) != nil {
		return output, ErrDataOperationInvalid
	}
	files = declaration.Files
	sort.Slice(files, func(i, j int) bool { return files[i].RelativePath < files[j].RelativePath })
	output.VersionID = dataOperationVersionID(a.run.ID).String()
	output.Files = make([]DataOperationFile, 0, len(files))
	total := int64(0)
	for _, f := range files {
		if f.SizeBytes == nil || f.SHA256 == "" {
			return PluginDataOperationOutput{}, ErrDataOperationInvalid
		}
		if *f.SizeBytes > a.service.Transfers.Policy.MaxFileBytes || *f.SizeBytes > maxDataOperationInputBytes-total {
			return PluginDataOperationOutput{}, ErrAssetQuota
		}
		total += *f.SizeBytes
		output.Files = append(output.Files, DataOperationFile{
			ID: dataOperationFileID(a.run.ID, f.RelativePath).String(), RelativePath: f.RelativePath,
			SizeBytes: *f.SizeBytes, SHA256: f.SHA256, ContentType: f.ContentType,
		})
	}
	plan, err := json.Marshal(struct {
		Files []AssetFileInput `json:"files"`
	}{files})
	if err != nil {
		return PluginDataOperationOutput{}, err
	}
	err = a.transaction(ctx, false, func(q *db.Queries, run db.DataOperationRun) error {
		if run.OutputVersionID.Valid {
			if PluginSchemaDigest(run.OutputPlan) != PluginSchemaDigest(plan) {
				return ErrDataOperationConflict
			}
			version, err := q.GetAssetVersion(ctx, db.GetAssetVersionParams{
				WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, ID: run.OutputVersionID,
			})
			if err != nil {
				return err
			}
			output.Revision = version.Revision
			return nil
		}
		version, err := registerDataOperationOutput(ctx, q, run, files)
		if err != nil {
			return err
		}
		output.Revision = version.Revision
		_, err = q.AttachPluginDataOperationOutput(ctx, db.AttachPluginDataOperationOutputParams{
			WorkspaceID: run.WorkspaceID, ID: run.ID, OutputVersionID: version.ID, OutputPlan: plan,
		})
		return err
	})
	return output, err
}

func (a *PluginDataOperationAccess) OutputTransfers(ctx context.Context) (*AssetTransferService, db.DataOperationRun, error) {
	var transfers *AssetTransferService
	var run db.DataOperationRun
	transfers = a.scopedTransfers(pgtype.UUID{})
	err := transfers.transaction(ctx, a.run.WorkspaceID, a.run.CreatedBy, func(q *db.Queries, _ db.Member) error {
		current, err := a.current(ctx, q, false)
		if err != nil {
			return err
		}
		if !current.OutputVersionID.Valid {
			return ErrDataOperationDenied
		}
		run = current
		transfers = a.scopedTransfers(current.OutputVersionID)
		return nil
	})
	if err != nil {
		return nil, db.DataOperationRun{}, err
	}
	return transfers, run, nil
}

func (a *PluginDataOperationAccess) State(ctx context.Context) (plugincontract.ManagedAssetRun, error) {
	var result plugincontract.ManagedAssetRun
	err := a.transaction(ctx, true, func(_ *db.Queries, run db.DataOperationRun) error {
		result = pluginDataOperationResult(run)
		return nil
	})
	return result, err
}

func (a *PluginDataOperationAccess) Cancel(ctx context.Context, expectedRevision int64) (plugincontract.ManagedAssetRun, error) {
	if expectedRevision < 1 {
		return plugincontract.ManagedAssetRun{}, ErrDataOperationInvalid
	}
	var result plugincontract.ManagedAssetRun
	transfers := a.scopedTransfers(pgtype.UUID{})
	err := transfers.transaction(ctx, a.run.WorkspaceID, a.run.CreatedBy, func(q *db.Queries, _ db.Member) error {
		run, err := a.current(ctx, q, false)
		if err != nil {
			return err
		}
		updated, err := q.CancelDataOperation(ctx, db.CancelDataOperationParams{
			WorkspaceID: run.WorkspaceID, ID: run.ID, Revision: expectedRevision,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDataOperationConflict
		}
		if err != nil {
			return err
		}
		if updated.Status == "cancelled" {
			if err := schedulePluginDataOperationOutputCleanup(ctx, q, updated); err != nil {
				return err
			}
		}
		result = pluginDataOperationResult(updated)
		return nil
	})
	return result, err
}

func (a *PluginDataOperationAccess) Finish(ctx context.Context, report json.RawMessage) (plugincontract.ManagedAssetRun, error) {
	var result plugincontract.ManagedAssetRun
	if len(report) == 0 {
		report = json.RawMessage(`{}`)
	}
	var object map[string]json.RawMessage
	if len(report) > MaxPluginDataOperationReport || json.Unmarshal(report, &object) != nil || object == nil ||
		reportContainsPluginGrant(report) {
		return result, ErrDataOperationInvalid
	}
	err := a.transaction(ctx, true, func(q *db.Queries, run db.DataOperationRun) error {
		if run.Status == "succeeded" {
			if PluginSchemaDigest(run.Report) != PluginSchemaDigest(report) {
				return ErrDataOperationConflict
			}
			result = pluginDataOperationResult(run)
			return nil
		}
		execution, err := DecodePluginDataOperationExecution(run)
		if err != nil {
			return err
		}
		var manifest pgtype.Text
		if execution.Result == plugincontract.ManagedAssetDataset {
			if !run.OutputVersionID.Valid {
				return ErrDataOperationConflict
			}
			digest, err := verifyDataOperationOutput(ctx, q, run, run.OutputVersionID)
			if err != nil {
				return err
			}
			manifest = pgtype.Text{String: digest, Valid: true}
		}
		run, err = finishPluginDataOperation(ctx, q, run, "succeeded", "", report, manifest)
		if err == nil {
			result = pluginDataOperationResult(run)
		}
		return err
	})
	return result, err
}

func reportContainsPluginGrant(report []byte) bool {
	// Decode string escapes before checking for the bearer marker. The marker
	// is reserved to keep echoed grants out of model-visible operation reports.
	var decoded any
	if json.Unmarshal(report, &decoded) != nil {
		return true
	}
	raw, err := json.Marshal(decoded)
	return err != nil || bytes.Contains(raw, []byte(plugincontract.ManagedAssetTokenPrefix))
}

func finishPluginDataOperation(ctx context.Context, q *db.Queries, run db.DataOperationRun, status, code string, report json.RawMessage, manifest pgtype.Text) (db.DataOperationRun, error) {
	progress, err := json.Marshal(dataOperationProgress{Stage: status})
	if err != nil {
		return db.DataOperationRun{}, err
	}
	return q.FinishDataOperation(ctx, db.FinishDataOperationParams{
		WorkspaceID: run.WorkspaceID, ID: run.ID, LeaseToken: run.LeaseToken, Status: status,
		Progress: progress, Report: report, ErrorCode: code, OutputManifestDigest: manifest,
	})
}

func schedulePluginDataOperationOutputCleanup(ctx context.Context, q *db.Queries, run db.DataOperationRun) error {
	if !run.OutputVersionID.Valid {
		return nil
	}
	detached, err := q.DetachAssetObjectReceiptsExcept(ctx, db.DetachAssetObjectReceiptsExceptParams{
		WorkspaceID: run.WorkspaceID,
		AssetID:     run.AssetID,
		VersionID:   run.OutputVersionID,
		KeepIds:     []pgtype.UUID{},
	})
	if err != nil {
		return err
	}
	notBefore := transferTime(time.Now().UTC().Add(time.Hour))
	for _, receipt := range detached {
		if err := q.ScheduleAssetCleanup(ctx, db.ScheduleAssetCleanupParams{
			ID: receipt.ID, WorkspaceID: receipt.WorkspaceID, StoreID: receipt.StoreID,
			ObjectKey: receipt.ObjectKey, NotBefore: notBefore,
		}); err != nil {
			return err
		}
	}
	return nil
}
