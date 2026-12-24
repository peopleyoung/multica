package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var ErrAssetInvalid = errors.New("invalid asset input")
var ErrAssetConflict = errors.New("asset changed; refresh before retrying")

// AssetService owns catalog declarations. No method reads external files or
// upgrades a user's declaration to verification or human review evidence.
type AssetService struct {
	Queries   *db.Queries
	TxStarter TxStarter
}

type AssetMetadata struct {
	Format            string             `json:"format,omitempty"`
	Framework         string             `json:"framework,omitempty"`
	TaskType          string             `json:"task_type,omitempty"`
	SampleCount       *int64             `json:"sample_count,omitempty"`
	Classes           []string           `json:"classes,omitempty"`
	Split             string             `json:"split,omitempty"`
	BaseModel         string             `json:"base_model,omitempty"`
	Metrics           map[string]float64 `json:"metrics,omitempty"`
	EvaluationContext string             `json:"evaluation_context,omitempty"`
}
type AssetFileInput struct {
	RelativePath string `json:"relative_path"`
	Role         string `json:"role"`
	SizeBytes    *int64 `json:"size_bytes"`
	SHA256       string `json:"sha256"`
	ContentType  string `json:"content_type"`
}
type AssetLocationInput struct {
	Kind        string `json:"kind"`
	ReferenceID string `json:"reference_id"`
	Node        string `json:"node"`
	Path        string `json:"path"`
	Description string `json:"description"`
}
type AssetRelationInput struct {
	SourceVersionID string `json:"source_version_id"`
	Kind            string `json:"kind"`
}
type AssetVersionInput struct {
	Label         string               `json:"label"`
	Revision      int64                `json:"revision"`
	Metadata      AssetMetadata        `json:"metadata"`
	SourceSummary string               `json:"source_summary"`
	Files         []AssetFileInput     `json:"files"`
	Locations     []AssetLocationInput `json:"locations"`
	Relations     []AssetRelationInput `json:"relations"`
}
type AssetCreateInput struct {
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	ProjectID   string            `json:"project_id"`
	OwnerID     string            `json:"owner_id"`
	Tags        []string          `json:"tags"`
	Version     AssetVersionInput `json:"version"`
}

// RawMessage keeps JSON metadata an object rather than base64-encoded bytes.
type AssetVersionResponse struct {
	ID                 pgtype.UUID        `json:"id"`
	WorkspaceID        pgtype.UUID        `json:"workspace_id"`
	AssetID            pgtype.UUID        `json:"asset_id"`
	Label              string             `json:"label"`
	Revision           int64              `json:"revision"`
	PublicationStatus  string             `json:"publication_status"`
	VerificationStatus string             `json:"verification_status"`
	ReviewStatus       string             `json:"review_status"`
	Metadata           json.RawMessage    `json:"metadata"`
	SourceSummary      string             `json:"source_summary"`
	ManifestDigest     pgtype.Text        `json:"manifest_digest"`
	VerifiedAt         pgtype.Timestamptz `json:"verified_at"`
	CreatedAt          pgtype.Timestamptz `json:"created_at"`
	PublishedAt        pgtype.Timestamptz `json:"published_at"`
	FilesManaged       bool               `json:"files_managed"`
}

func AssetVersionDTO(v db.AssetVersion) AssetVersionResponse {
	return AssetVersionResponse{v.ID, v.WorkspaceID, v.AssetID, v.Label, v.Revision, v.PublicationStatus, v.VerificationStatus, v.ReviewStatus, json.RawMessage(v.Metadata), v.SourceSummary, v.ManifestDigest, v.VerifiedAt, v.CreatedAt, v.PublishedAt, v.ManifestDigest.Valid && v.VerificationStatus == "verified"}
}

type AssetRecord struct {
	Asset   db.Asset             `json:"asset"`
	Version AssetVersionResponse `json:"version"`
}
type AssetDetail struct {
	Asset     db.Asset                          `json:"asset"`
	Version   AssetVersionResponse              `json:"version"`
	Locations []db.ListAssetLocationsRow        `json:"locations"`
	Relations []db.ListAssetVersionRelationsRow `json:"relations"`
}
type AssetPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}
type AssetFilters struct {
	Search       string `json:"search"`
	Kind         string `json:"kind"`
	Publication  string `json:"publication"`
	Format       string `json:"format"`
	Framework    string `json:"framework"`
	TaskType     string `json:"task_type"`
	Verification string `json:"verification"`
	Review       string `json:"review"`
	ProjectID    string `json:"project_id"`
	Tag          string `json:"tag"`
	Sort         string `json:"sort"`
}
type AssetListResponse struct {
	AssetPage[AssetRecord]
	AppliedFilters AssetFilters `json:"applied_filters"`
}
type assetCursor struct {
	Scope string    `json:"scope"`
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	Name  string    `json:"name"`
	Path  string    `json:"path"`
}

func assetScope(values ...any) string {
	b, _ := json.Marshal(values)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func readAssetCursor(raw, scope string) (assetCursor, error) {
	var c assetCursor
	if raw == "" {
		return c, nil
	}
	if len(raw) > 4096 {
		return c, ErrAssetInvalid
	}
	b, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil {
		return c, ErrAssetInvalid
	}
	if json.Unmarshal(b, &c) != nil || c.Scope != scope {
		return c, ErrAssetInvalid
	}
	if c.ID != "" {
		if _, e = util.ParseUUID(c.ID); e != nil {
			return c, ErrAssetInvalid
		}
	}
	if c.ID == "" && c.Path == "" {
		return c, ErrAssetInvalid
	}
	return c, nil
}
func writeAssetCursor(c assetCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}
func assetUUID(v string) (pgtype.UUID, error) {
	id, e := util.ParseUUID(v)
	if e != nil {
		return id, ErrAssetInvalid
	}
	return id, nil
}
func optionalAssetUUID(v string) (pgtype.UUID, error) {
	if v == "" {
		return pgtype.UUID{}, nil
	}
	return assetUUID(v)
}
func assetText(v string) pgtype.Text    { return pgtype.Text{String: v, Valid: v != ""} }
func assetInvalid(message string) error { return fmt.Errorf("%w: %s", ErrAssetInvalid, message) }
func assetWriteError(e error) error {
	var p *pgconn.PgError
	if errors.As(e, &p) && p.Code == "23505" {
		return ErrAssetConflict
	}
	return e
}

var assetSHA = regexp.MustCompile(`^[a-f0-9]{64}$`)

func normalizeAssetVersion(v *AssetVersionInput) error {
	v.Label = strings.TrimSpace(v.Label)
	v.SourceSummary = strings.TrimSpace(v.SourceSummary)
	if v.Label == "" || len(v.Label) > 100 || v.SourceSummary == "" || len(v.SourceSummary) > 4000 || len(v.Files) > 1000 || len(v.Locations) > 20 || len(v.Relations) > 20 {
		return assetInvalid("label, source or collection bounds")
	}
	m := v.Metadata
	for _, s := range []string{m.Format, m.Framework, m.TaskType, m.Split, m.BaseModel, m.EvaluationContext} {
		if len(s) > 2000 {
			return assetInvalid("metadata too long")
		}
	}
	if m.SampleCount != nil && (*m.SampleCount < 0 || *m.SampleCount > 9007199254740991) {
		return assetInvalid("invalid sample count")
	}
	if len(m.Classes) > 200 || len(m.Metrics) > 30 {
		return assetInvalid("metadata collection too large")
	}
	for _, s := range m.Classes {
		if s == "" || len(s) > 100 {
			return assetInvalid("invalid class")
		}
	}
	for k, n := range m.Metrics {
		if k == "" || len(k) > 100 || math.IsInf(n, 0) || math.IsNaN(n) {
			return assetInvalid("invalid metric")
		}
	}
	if len(m.Metrics) > 0 && strings.TrimSpace(m.EvaluationContext) == "" {
		return assetInvalid("metrics require evaluation context")
	}
	paths := map[string]bool{}
	for i := range v.Files {
		f := &v.Files[i]
		f.SHA256 = strings.ToLower(f.SHA256)
		if f.Role == "" {
			f.Role = "data"
		}
		if f.RelativePath == "" || f.RelativePath == "." || strings.Contains(f.RelativePath, ":") || len(f.RelativePath) > 1000 || path.IsAbs(f.RelativePath) || path.Clean(f.RelativePath) != f.RelativePath || strings.Contains(f.RelativePath, "\\") || strings.ContainsRune(f.RelativePath, 0) || f.RelativePath == ".." || strings.HasPrefix(f.RelativePath, "../") || paths[f.RelativePath] {
			return assetInvalid("invalid or duplicate relative file path")
		}
		paths[f.RelativePath] = true
		if len(f.Role) > 100 || len(f.ContentType) > 200 || (f.SizeBytes != nil && (*f.SizeBytes < 0 || *f.SizeBytes > 9007199254740991)) || (f.SHA256 != "" && !assetSHA.MatchString(f.SHA256)) {
			return assetInvalid("invalid file declaration")
		}
	}
	for _, l := range v.Locations {
		if len(l.Path) > 2000 || len(l.Node) > 200 || len(l.Description) > 2000 || strings.ContainsRune(l.Path, 0) {
			return assetInvalid("invalid location")
		}
		switch l.Kind {
		case "external":
			if l.ReferenceID != "" || strings.TrimSpace(l.Description+l.Path) == "" {
				return assetInvalid("external location requires description")
			}
			if strings.Contains(l.Path, "://") || strings.ContainsAny(l.Path, "?#") {
				return assetInvalid("use a location description, not a credentialed or signed URL")
			}
		case "issue", "preannotation", "project_resource":
			if _, e := assetUUID(l.ReferenceID); e != nil {
				return assetInvalid("invalid source reference")
			}
		default:
			return assetInvalid("unknown location kind")
		}
	}
	seen := map[string]bool{}
	for _, r := range v.Relations {
		if _, e := assetUUID(r.SourceVersionID); e != nil {
			return e
		}
		if seen[r.SourceVersionID] {
			return assetInvalid("duplicate source version")
		}
		seen[r.SourceVersionID] = true
		switch r.Kind {
		case "derived_from", "fine_tuned_from", "converted_from":
		default:
			return assetInvalid("unknown relation kind")
		}
	}
	return nil
}
func (s *AssetService) audit(ctx context.Context, q *db.Queries, ws, asset, version, actor pgtype.UUID, action string, revision int64) error {
	return q.CreateAssetAudit(ctx, db.CreateAssetAuditParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: asset, VersionID: version, ActorID: actor, Action: action, Revision: pgtype.Int8{Int64: revision, Valid: revision > 0}})
}

// Unchanged declarations retain identity, including their independent storage
// receipts. A changed declaration gets a new ID and must be verified again.
func (s *AssetService) retainDraftFiles(ctx context.Context, q *db.Queries, ws, asset, version pgtype.UUID, files []AssetFileInput) ([]AssetFileInput, error) {
	prior, err := q.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: ws, AssetID: asset, VersionID: version, PageLimit: 1001})
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]db.AssetFile, len(prior))
	for _, f := range prior {
		byPath[f.RelativePath] = f
	}
	keep := make([]pgtype.UUID, 0, len(files))
	insert := make([]AssetFileInput, 0, len(files))
	for _, f := range files {
		old, exists := byPath[f.RelativePath]
		size := pgtype.Int8{}
		if f.SizeBytes != nil {
			size = pgtype.Int8{Int64: *f.SizeBytes, Valid: true}
		}
		if exists && old.Role == f.Role && old.SizeBytes == size && old.Sha256 == assetText(f.SHA256) && old.ContentType == f.ContentType {
			keep = append(keep, old.ID)
		} else {
			insert = append(insert, f)
		}
	}
	detached, err := q.DetachAssetObjectReceiptsExcept(ctx, db.DetachAssetObjectReceiptsExceptParams{WorkspaceID: ws, AssetID: asset, VersionID: version, KeepIds: keep})
	if err != nil {
		return nil, err
	}
	for _, r := range detached {
		if err = q.ScheduleAssetCleanup(ctx, db.ScheduleAssetCleanupParams{ID: r.ID, WorkspaceID: ws, StoreID: r.StoreID, ObjectKey: r.ObjectKey, NotBefore: transferTime(time.Now().Add(30 * 24 * time.Hour))}); err != nil {
			return nil, err
		}
	}
	if err = q.DeleteAssetDraftFilesExcept(ctx, db.DeleteAssetDraftFilesExceptParams{WorkspaceID: ws, AssetID: asset, VersionID: version, KeepIds: keep}); err != nil {
		return nil, err
	}
	return insert, nil
}
func (s *AssetService) writeChildren(ctx context.Context, q *db.Queries, ws, asset, version pgtype.UUID, v AssetVersionInput) error {
	for _, f := range v.Files {
		var size pgtype.Int8
		if f.SizeBytes != nil {
			size = pgtype.Int8{Int64: *f.SizeBytes, Valid: true}
		}
		if e := q.CreateAssetFile(ctx, db.CreateAssetFileParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: asset, VersionID: version, RelativePath: f.RelativePath, Role: f.Role, SizeBytes: size, Sha256: assetText(f.SHA256), ContentType: f.ContentType}); e != nil {
			return e
		}
	}
	for _, l := range v.Locations {
		ref, e := optionalAssetUUID(l.ReferenceID)
		if e != nil {
			return e
		}
		if ref.Valid {
			valid, e := q.ValidateAssetLocationReference(ctx, db.ValidateAssetLocationReferenceParams{WorkspaceID: ws, ReferenceID: ref, Kind: l.Kind})
			if e != nil {
				return e
			}
			if !valid {
				return assetInvalid("source reference unavailable")
			}
		}
		if e = q.CreateAssetLocation(ctx, db.CreateAssetLocationParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: asset, VersionID: version, Kind: l.Kind, ReferenceID: ref, Node: l.Node, Path: l.Path, Description: l.Description}); e != nil {
			return e
		}
	}
	for _, r := range v.Relations {
		id, e := assetUUID(r.SourceVersionID)
		if e != nil {
			return e
		}
		if id == version {
			return assetInvalid("self relation")
		}
		valid, e := q.ValidateAssetSourceVersion(ctx, db.ValidateAssetSourceVersionParams{WorkspaceID: ws, ID: id})
		if e != nil {
			return e
		}
		if !valid {
			return assetInvalid("source version unavailable")
		}
		if e = q.CreateAssetRelation(ctx, db.CreateAssetRelationParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: asset, VersionID: version, SourceVersionID: id, Kind: r.Kind}); e != nil {
			return e
		}
	}
	return nil
}
func (s *AssetService) Register(ctx context.Context, ws, actor pgtype.UUID, in AssetCreateInput) (db.Asset, db.AssetVersion, error) {
	var a db.Asset
	var v db.AssetVersion
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 || len(in.Description) > 4000 || (in.Kind != "dataset" && in.Kind != "model") || len(in.Tags) > 30 {
		return a, v, ErrAssetInvalid
	}
	tags := make([]string, 0, len(in.Tags))
	seenTags := make(map[string]bool, len(in.Tags))
	for _, tag := range in.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || len(tag) > 100 {
			return a, v, ErrAssetInvalid
		}
		if !seenTags[tag] {
			tags = append(tags, tag)
			seenTags[tag] = true
		}
	}
	in.Tags = tags
	if e := normalizeAssetVersion(&in.Version); e != nil {
		return a, v, e
	}
	owner, e := assetUUID(in.OwnerID)
	if e != nil {
		return a, v, e
	}
	project, e := optionalAssetUUID(in.ProjectID)
	if e != nil {
		return a, v, e
	}
	tx, e := s.TxStarter.Begin(ctx)
	if e != nil {
		return a, v, e
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if _, e = q.LockWorkspaceForChatSessionCreate(ctx, ws); e != nil {
		return a, v, e
	}
	if _, e = q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: owner, WorkspaceID: ws}); e != nil {
		return a, v, assetInvalid("owner is not a workspace member")
	}
	if project.Valid {
		if _, e = q.LockProjectForChatSessionCreate(ctx, db.LockProjectForChatSessionCreateParams{ID: project, WorkspaceID: ws}); e != nil {
			return a, v, assetInvalid("project unavailable")
		}
	}
	if in.Tags == nil {
		in.Tags = []string{}
	}
	a, e = q.CreateAsset(ctx, db.CreateAssetParams{ID: dbid.NewV7(), WorkspaceID: ws, Kind: in.Kind, Name: in.Name, Description: in.Description, ProjectID: project, OwnerID: owner, Tags: in.Tags})
	if e != nil {
		return a, v, assetWriteError(e)
	}
	raw, _ := json.Marshal(in.Version.Metadata)
	v, e = q.CreateAssetVersion(ctx, db.CreateAssetVersionParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: a.ID, Label: in.Version.Label, Metadata: raw, SourceSummary: in.Version.SourceSummary, CreatedBy: actor})
	if e != nil {
		return a, v, assetWriteError(e)
	}
	if e = s.writeChildren(ctx, q, ws, a.ID, v.ID, in.Version); e != nil {
		return a, v, e
	}
	if e = s.audit(ctx, q, ws, a.ID, v.ID, actor, "registered", v.Revision); e != nil {
		return a, v, e
	}
	return a, v, tx.Commit(ctx)
}

// SaveVersion locks the parent before every mutation, serializing archive,
// draft editing and publication. Published declarations can only be replaced
// by creating another version; neither a file hash nor a path is verification.
func (s *AssetService) SaveVersion(ctx context.Context, ws, asset, version, actor pgtype.UUID, in AssetVersionInput, publish bool) (db.AssetVersion, error) {
	var v db.AssetVersion
	if !publish {
		if e := normalizeAssetVersion(&in); e != nil {
			return v, e
		}
	}
	tx, e := s.TxStarter.Begin(ctx)
	if e != nil {
		return v, e
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if _, e = q.LockWorkspaceForChatSessionCreate(ctx, ws); e != nil {
		return v, e
	}
	a, e := q.LockAsset(ctx, db.LockAssetParams{WorkspaceID: ws, ID: asset})
	if e != nil {
		return v, e
	}
	if a.ArchivedAt.Valid {
		return v, ErrAssetConflict
	}
	action := "version_created"
	if !version.Valid {
		if publish {
			return v, ErrAssetInvalid
		}
		raw, _ := json.Marshal(in.Metadata)
		v, e = q.CreateAssetVersion(ctx, db.CreateAssetVersionParams{ID: dbid.NewV7(), WorkspaceID: ws, AssetID: asset, Label: in.Label, Metadata: raw, SourceSummary: in.SourceSummary, CreatedBy: actor})
	} else {
		prior, err := q.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: ws, AssetID: asset, ID: version})
		if err != nil {
			return v, err
		}
		if publish && prior.PublicationStatus == "published" && in.Revision == prior.Revision-1 {
			return prior, nil
		}
		if a.Kind == "dataset" {
			if err := requireReadyDataOperationOutput(ctx, q, prior); err != nil {
				return v, err
			}
		}
		candidate, candidateErr := q.GetDatasetReleaseCandidateForVersion(ctx, db.GetDatasetReleaseCandidateForVersionParams{
			WorkspaceID: ws, AssetID: asset, AssetVersionID: version,
		})
		hasCandidate := candidateErr == nil
		if candidateErr != nil && !errors.Is(candidateErr, pgx.ErrNoRows) {
			return v, candidateErr
		}
		if hasCandidate {
			if !publish || candidate.Status != "approved" || candidate.FrozenRevision != prior.Revision ||
				!candidate.CandidateManifestDigest.Valid || !prior.ManifestDigest.Valid ||
				candidate.CandidateManifestDigest.String != prior.ManifestDigest.String ||
				prior.VerificationStatus != "verified" || prior.ReviewStatus != "approved" {
				return v, ErrAssetConflict
			}
			files, err := q.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: ws, AssetID: asset, VersionID: version, PageLimit: 1001})
			if err != nil {
				return v, err
			}
			receipts, err := q.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: ws, AssetID: asset, VersionID: version})
			if err != nil {
				return v, err
			}
			digest, complete, err := assetManifest(a.Kind, prior.Metadata, files, receipts)
			if err != nil || !complete || digest != candidate.CandidateManifestDigest.String {
				return v, ErrAssetConflict
			}
		}
		if prior.PublicationStatus != "draft" || prior.Revision != in.Revision {
			return v, ErrAssetConflict
		}
		if publish {
			action = "published"
			v, e = q.PublishAssetVersion(ctx, db.PublishAssetVersionParams{WorkspaceID: ws, AssetID: asset, ID: version, Revision: in.Revision})
		} else {
			action = "draft_updated"
			raw, _ := json.Marshal(in.Metadata)
			v, e = q.UpdateAssetDraft(ctx, db.UpdateAssetDraftParams{WorkspaceID: ws, AssetID: asset, ID: version, Label: in.Label, Metadata: raw, SourceSummary: in.SourceSummary, Revision: in.Revision})
			if e == nil {
				in.Files, e = s.retainDraftFiles(ctx, q, ws, asset, version, in.Files)
			}
			if e == nil {
				e = q.DeleteAssetDraftLocations(ctx, db.DeleteAssetDraftLocationsParams{WorkspaceID: ws, AssetID: asset, VersionID: version})
			}
			if e == nil {
				e = q.DeleteAssetDraftRelations(ctx, db.DeleteAssetDraftRelationsParams{WorkspaceID: ws, AssetID: asset, VersionID: version})
			}
		}
	}
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			e = ErrAssetConflict
		}
		return v, assetWriteError(e)
	}
	if publish && version.Valid {
		candidate, candidateErr := q.GetDatasetReleaseCandidateForVersion(ctx, db.GetDatasetReleaseCandidateForVersionParams{
			WorkspaceID: ws, AssetID: asset, AssetVersionID: version,
		})
		if candidateErr == nil {
			publishedCandidate, err := q.MarkDatasetReleaseCandidatePublished(ctx, db.MarkDatasetReleaseCandidatePublishedParams{
				WorkspaceID: ws, ID: candidate.ID, Revision: candidate.Revision,
				PublishedRevision: pgtype.Int8{Int64: v.Revision, Valid: true},
			})
			if err != nil {
				return db.AssetVersion{}, ErrAssetConflict
			}
			if err := q.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
				ID: dbid.NewV7(), WorkspaceID: ws, CandidateID: candidate.ID,
				Revision: publishedCandidate.Revision, Action: "published", ActorID: actor,
				Details: []byte(`{}`),
			}); err != nil {
				return db.AssetVersion{}, err
			}
		} else if !errors.Is(candidateErr, pgx.ErrNoRows) {
			return db.AssetVersion{}, candidateErr
		}
	}
	if !publish {
		if e = s.writeChildren(ctx, q, ws, asset, v.ID, in); e != nil {
			return v, e
		}
		if v, e = refreshAssetManifest(ctx, q, v); e != nil {
			return v, e
		}
	}
	if e = q.TouchAsset(ctx, db.TouchAssetParams{WorkspaceID: ws, ID: asset}); e != nil {
		return v, e
	}
	if e = s.audit(ctx, q, ws, asset, v.ID, actor, action, v.Revision); e != nil {
		return v, e
	}
	return v, tx.Commit(ctx)
}
func (s *AssetService) Archive(ctx context.Context, ws, asset, actor pgtype.UUID) (db.Asset, error) {
	var a db.Asset
	tx, e := s.TxStarter.Begin(ctx)
	if e != nil {
		return a, e
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if _, e = q.LockWorkspaceForChatSessionCreate(ctx, ws); e != nil {
		return a, e
	}
	a, e = q.LockAsset(ctx, db.LockAssetParams{WorkspaceID: ws, ID: asset})
	if e != nil {
		return a, e
	}
	if a.ArchivedAt.Valid {
		return a, nil
	}
	a, e = q.ArchiveAsset(ctx, db.ArchiveAssetParams{WorkspaceID: ws, ID: asset})
	if e != nil {
		return a, e
	}
	if e = s.audit(ctx, q, ws, asset, pgtype.UUID{}, actor, "archived", 0); e != nil {
		return a, e
	}
	return a, tx.Commit(ctx)
}
func NormalizeAssetFilters(f AssetFilters) (AssetFilters, error) {
	if f.Publication == "" {
		f.Publication = "published"
	}
	if f.Sort == "" {
		f.Sort = "updated_desc"
	}
	if f.Kind != "" && f.Kind != "dataset" && f.Kind != "model" {
		return f, ErrAssetInvalid
	}
	if f.Publication != "published" && f.Publication != "draft" && f.Publication != "all" && f.Publication != "archived" {
		return f, ErrAssetInvalid
	}
	if f.Sort != "updated_desc" && f.Sort != "name_asc" {
		return f, ErrAssetInvalid
	}
	if f.Verification != "" && f.Verification != "pending" && f.Verification != "verified" && f.Verification != "failed" {
		return f, ErrAssetInvalid
	}
	if f.Review != "" && f.Review != "unknown" && f.Review != "pending" && f.Review != "approved" && f.Review != "rejected" {
		return f, ErrAssetInvalid
	}
	for _, s := range []string{f.Search, f.Format, f.Framework, f.TaskType, f.Tag} {
		if len(s) > 200 {
			return f, ErrAssetInvalid
		}
	}
	_, e := optionalAssetUUID(f.ProjectID)
	return f, e
}
func (s *AssetService) List(ctx context.Context, ws pgtype.UUID, f AssetFilters, rawCursor string, limit int32) (AssetListResponse, error) {
	out := AssetListResponse{AssetPage: AssetPage[AssetRecord]{Items: []AssetRecord{}}}
	f, e := NormalizeAssetFilters(f)
	if e != nil {
		return out, e
	}
	out.AppliedFilters = f
	if limit < 1 || limit > 100 {
		return out, ErrAssetInvalid
	}
	scope := assetScope(ws, "list", f)
	c, e := readAssetCursor(rawCursor, scope)
	if e != nil {
		return out, e
	}
	id, _ := optionalAssetUUID(c.ID)
	project, _ := optionalAssetUUID(f.ProjectID)
	rows, e := s.Queries.ListAssets(ctx, db.ListAssetsParams{WorkspaceID: ws, Search: f.Search, Kind: f.Kind, Publication: f.Publication, Format: f.Format, Framework: f.Framework, TaskType: f.TaskType, Verification: f.Verification, Review: f.Review, ProjectID: project, Tag: f.Tag, Sort: f.Sort, BeforeID: id, BeforeTime: pgtype.Timestamptz{Time: c.Time, Valid: id.Valid}, BeforeName: c.Name, PageLimit: limit + 1})
	if e != nil {
		return out, e
	}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1].Asset
		out.NextCursor = writeAssetCursor(assetCursor{Scope: scope, ID: util.UUIDToString(last.ID), Time: last.UpdatedAt.Time, Name: last.Name})
	}
	for _, row := range rows {
		out.Items = append(out.Items, AssetRecord{row.Asset, AssetVersionDTO(row.AssetVersion)})
	}
	return out, nil
}
func (s *AssetService) Versions(ctx context.Context, ws, asset pgtype.UUID, cursor string, limit int32) (AssetPage[AssetVersionResponse], error) {
	out := AssetPage[AssetVersionResponse]{Items: []AssetVersionResponse{}}
	if limit < 1 || limit > 100 {
		return out, ErrAssetInvalid
	}
	scope := assetScope(ws, asset, "versions")
	c, e := readAssetCursor(cursor, scope)
	if e != nil {
		return out, e
	}
	id, _ := optionalAssetUUID(c.ID)
	rows, e := s.Queries.ListAssetVersions(ctx, db.ListAssetVersionsParams{WorkspaceID: ws, AssetID: asset, BeforeID: id, BeforeTime: pgtype.Timestamptz{Time: c.Time, Valid: id.Valid}, PageLimit: limit + 1})
	if e != nil {
		return out, e
	}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = writeAssetCursor(assetCursor{Scope: scope, ID: util.UUIDToString(last.ID), Time: last.CreatedAt.Time})
	}
	for _, v := range rows {
		out.Items = append(out.Items, AssetVersionDTO(v))
	}
	return out, nil
}
func (s *AssetService) Detail(ctx context.Context, ws, asset, version pgtype.UUID) (AssetDetail, error) {
	var out AssetDetail
	a, e := s.Queries.GetAsset(ctx, db.GetAssetParams{WorkspaceID: ws, ID: asset})
	if e != nil {
		return out, e
	}
	out.Asset = a
	var v db.AssetVersion
	if version.Valid {
		v, e = s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: ws, AssetID: asset, ID: version})
	} else {
		var vs []db.AssetVersion
		vs, e = s.Queries.ListAssetVersions(ctx, db.ListAssetVersionsParams{WorkspaceID: ws, AssetID: asset, PageLimit: 1})
		if e == nil {
			if len(vs) == 0 {
				return out, pgx.ErrNoRows
			}
			v = vs[0]
		}
	}
	if e != nil {
		return out, e
	}
	out.Version = AssetVersionDTO(v)
	out.Locations, e = s.Queries.ListAssetLocations(ctx, db.ListAssetLocationsParams{WorkspaceID: ws, AssetID: asset, VersionID: v.ID})
	if e != nil {
		return out, e
	}
	out.Relations, e = s.Queries.ListAssetVersionRelations(ctx, db.ListAssetVersionRelationsParams{WorkspaceID: ws, AssetID: asset, VersionID: v.ID})
	return out, e
}

type AssetFileResponse struct {
	db.AssetFile
	Managed bool `json:"managed"`
}

func (s *AssetService) Files(ctx context.Context, ws, asset, version pgtype.UUID, cursor string, limit int32) (AssetPage[AssetFileResponse], error) {
	out := AssetPage[AssetFileResponse]{Items: []AssetFileResponse{}}
	if limit < 1 || limit > 100 {
		return out, ErrAssetInvalid
	}
	scope := assetScope(ws, asset, version, "files")
	c, e := readAssetCursor(cursor, scope)
	if e != nil {
		return out, e
	}
	rows, e := s.Queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: ws, AssetID: asset, VersionID: version, BeforePath: assetText(c.Path), PageLimit: limit + 1})
	if e != nil {
		return out, e
	}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		out.NextCursor = writeAssetCursor(assetCursor{Scope: scope, Path: rows[len(rows)-1].RelativePath})
	}
	receipts, e := s.Queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: ws, AssetID: asset, VersionID: version})
	if e != nil {
		return out, e
	}
	byFile := make(map[pgtype.UUID]db.AssetObjectReceipt, len(receipts))
	for _, r := range receipts {
		byFile[r.FileID] = r
	}
	for _, f := range rows {
		r, ok := byFile[f.ID]
		managed := ok && f.SizeBytes.Valid && f.Sha256.Valid && f.SizeBytes.Int64 == r.SizeBytes && f.Sha256.String == r.Sha256
		out.Items = append(out.Items, AssetFileResponse{AssetFile: f, Managed: managed})
	}
	return out, nil
}
func (s *AssetService) Lineage(ctx context.Context, ws, asset pgtype.UUID, cursor string, limit int32) (AssetPage[db.ListAssetRelationsRow], error) {
	out := AssetPage[db.ListAssetRelationsRow]{Items: []db.ListAssetRelationsRow{}}
	if limit < 1 || limit > 100 {
		return out, ErrAssetInvalid
	}
	scope := assetScope(ws, asset, "lineage")
	c, e := readAssetCursor(cursor, scope)
	if e != nil {
		return out, e
	}
	id, _ := optionalAssetUUID(c.ID)
	rows, e := s.Queries.ListAssetRelations(ctx, db.ListAssetRelationsParams{WorkspaceID: ws, AssetID: asset, BeforeID: id, PageLimit: limit + 1})
	if e != nil {
		return out, e
	}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		out.NextCursor = writeAssetCursor(assetCursor{Scope: scope, ID: util.UUIDToString(rows[len(rows)-1].ID)})
	}
	out.Items = rows
	return out, nil
}

// DecodeAssetInput rejects unknown verification/status fields, trailing JSON
// and payloads that exceed the endpoint's bound (set by the HTTP adapter).
func DecodeAssetInput(reader io.Reader, out any) error {
	d := json.NewDecoder(reader)
	var raw json.RawMessage
	if d.Decode(&raw) != nil || d.Decode(new(any)) != io.EOF {
		return ErrAssetInvalid
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return ErrAssetInvalid
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if strict.Decode(out) != nil {
		return ErrAssetInvalid
	}
	return nil
}
