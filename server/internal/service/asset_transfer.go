package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var (
	ErrAssetStorageDisabled = errors.New("asset storage is not configured")
	ErrAssetUploadBusy      = errors.New("asset transfer is already in progress")
	ErrAssetQuota           = errors.New("asset storage limit reached")
)

// AssetBytes is the private byte-storage seam. The transfer service owns the
// durable ledger, authorization and quotas; an adapter never grants access.
type AssetBytes interface {
	ID() string
	ResumeOrStart(context.Context, string) (assetstore.Upload, error)
	PutPart(context.Context, assetstore.Upload, int32, assetstore.ObjectSpec, io.Reader) (assetstore.Part, error)
	Seal(context.Context, assetstore.Upload, []assetstore.Part, assetstore.ObjectSpec) (assetstore.Receipt, error)
	Open(context.Context, string, *assetstore.ByteRange) (io.ReadCloser, error)
	AbortStaging(context.Context, string) error
	Delete(context.Context, string) error
}

type AssetStoragePolicy struct {
	QuotaBytes       int64
	MaxFileBytes     int64
	MaxActiveUploads int64
	MaxParallelParts int
	SessionTTL       time.Duration
}

func DefaultAssetStoragePolicy() AssetStoragePolicy {
	return AssetStoragePolicy{QuotaBytes: 1 << 40, MaxFileBytes: 64 << 30, MaxActiveUploads: 8, MaxParallelParts: 4, SessionTTL: 24 * time.Hour}
}

// AssetTransferService keeps network and file IO outside database transactions.
// Workspace locking serializes only short claims/commits, including quota
// reservations, against catalog edits and workspace deletion.
type AssetTransferService struct {
	Queries   *db.Queries
	TxStarter TxStarter
	Bytes     AssetBytes
	Policy    AssetStoragePolicy

	scopeGuard              func(context.Context, *db.Queries) error
	pluginOutputVersion     pgtype.UUID
	workerDataOperation     *db.DataOperationRun
	workerAnnotationRelease *annotationReleaseWorkerScope
	serviceIdentity         bool
}

type annotationReleaseWorkerScope struct {
	Preparation db.AnnotationReleasePreparation
}

func (p AssetStoragePolicy) Validate() error {
	if p.QuotaBytes < 0 || p.QuotaBytes > 9007199254740991 || p.MaxFileBytes < 0 || p.MaxFileBytes > assetstore.MaxPartSize*assetstore.MaxParts || p.MaxActiveUploads < 1 || p.MaxActiveUploads > 1024 || p.MaxParallelParts < 1 || p.MaxParallelParts > 16 || p.SessionTTL < time.Hour || p.SessionTTL > 7*24*time.Hour {
		return ErrAssetInvalid
	}
	return nil
}
func (s *AssetTransferService) ready() error {
	if s.Bytes == nil || s.Policy.Validate() != nil {
		return ErrAssetStorageDisabled
	}
	return nil
}

func transferTime(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }
func transferConflict(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAssetConflict
	}
	return assetWriteError(err)
}
func (s *AssetTransferService) transaction(ctx context.Context, ws, actor pgtype.UUID, fn func(*db.Queries, db.Member) error) error {
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if _, err = q.LockAssetTransferWorkspace(ctx, ws); err != nil {
		return err
	}
	var member db.Member
	if s.workerDataOperation != nil {
		if ws != s.workerDataOperation.WorkspaceID || actor != s.workerDataOperation.CreatedBy {
			return ErrDataOperationDenied
		}
		current, err := q.LockDataOperation(ctx, db.LockDataOperationParams{
			WorkspaceID: ws, ID: s.workerDataOperation.ID,
		})
		if err != nil || current.LeaseToken != s.workerDataOperation.LeaseToken || current.Status != "running" ||
			current.CancelRequested || current.PauseRequested {
			return ErrDataOperationConflict
		}
	} else if s.workerAnnotationRelease != nil {
		if _, err := s.annotationReleaseTask(ctx, q, ws, actor); err != nil {
			return err
		}
	} else if s.serviceIdentity {
		if s.scopeGuard == nil {
			return ErrDataOperationDenied
		}
	} else {
		member, err = q.LockAssetTransferMember(ctx, db.LockAssetTransferMemberParams{WorkspaceID: ws, UserID: actor})
		if err != nil {
			return err
		}
	}
	if s.scopeGuard != nil {
		if err := s.scopeGuard(ctx, q); err != nil {
			return err
		}
	}
	if err = fn(q, member); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UploadState deliberately excludes storage keys, provider IDs, ETags, and
// leases. Completed part numbers fit in a bounded response even at 10000 parts.
type AssetUploadState struct {
	ID                pgtype.UUID        `json:"id"`
	AssetID           pgtype.UUID        `json:"asset_id"`
	VersionID         pgtype.UUID        `json:"version_id"`
	FileID            pgtype.UUID        `json:"file_id"`
	Revision          int64              `json:"revision"`
	State             string             `json:"state"`
	SizeBytes         int64              `json:"size_bytes"`
	SHA256            string             `json:"sha256"`
	PartSize          int64              `json:"part_size"`
	PartCount         int32              `json:"part_count"`
	CompletedParts    []int32            `json:"completed_parts"`
	ExpiresAt         pgtype.Timestamptz `json:"expires_at"`
	SourceKind        string             `json:"source_kind,omitempty"`
	SourceReferenceID pgtype.UUID        `json:"source_reference_id"`
}

func uploadState(u db.AssetUploadSession, parts []db.AssetUploadPart) AssetUploadState {
	done := make([]int32, 0, len(parts))
	for _, p := range parts {
		if p.State == "complete" {
			done = append(done, p.PartNumber)
		}
	}
	state := u.State
	if state != "complete" && state != "cancelled" && !u.ExpiresAt.Time.After(time.Now()) {
		state = "expired"
	}
	return AssetUploadState{u.ID, u.AssetID, u.VersionID, u.FileID, u.Revision, state, u.ExpectedSize, u.ExpectedSha256, u.PartSize, u.PartCount, done, u.ExpiresAt, u.SourceKind, u.SourceReferenceID}
}
func backendUpload(u db.AssetUploadSession) assetstore.Upload {
	return assetstore.Upload{StoreID: u.StoreID, Key: u.ObjectKey, ID: u.BackendUploadID}
}
func (s *AssetTransferService) ownerUpload(ctx context.Context, q *db.Queries, ws, id, actor pgtype.UUID) (db.AssetUploadSession, error) {
	u, err := q.LockAssetUpload(ctx, db.LockAssetUploadParams{WorkspaceID: ws, ID: id})
	if err == nil && u.ActorID != actor {
		err = pgx.ErrNoRows
	}
	if err == nil && u.StoreID != s.Bytes.ID() {
		err = ErrAssetStorageDisabled
	}
	if err == nil {
		err = s.authorizePluginOutputVersion(ctx, q, ws, u.AssetID, u.VersionID)
	}
	return u, err
}

func (s *AssetTransferService) authorizePluginOutputVersion(ctx context.Context, q *db.Queries, ws, asset, version pgtype.UUID) error {
	if s.pluginOutputVersion.Valid {
		if s.pluginOutputVersion != version {
			return ErrDataOperationDenied
		}
		return nil
	}
	incomplete, err := q.HasIncompletePluginDataOperationOutput(ctx, db.HasIncompletePluginDataOperationOutputParams{
		WorkspaceID: ws, AssetID: asset, OutputVersionID: version,
	})
	if err == nil && incomplete {
		return ErrAssetConflict
	}
	return err
}
func (s *AssetTransferService) draft(ctx context.Context, q *db.Queries, ws, asset, version, file pgtype.UUID, revision int64) (db.AssetVersion, db.AssetFile, error) {
	var f db.AssetFile
	if s.workerDataOperation != nil {
		if ws != s.workerDataOperation.WorkspaceID || asset != s.workerDataOperation.AssetID {
			return db.AssetVersion{}, f, ErrDataOperationDenied
		}
		operation, err := q.GetDataOperation(ctx, db.GetDataOperationParams{
			WorkspaceID: ws, ID: s.workerDataOperation.ID,
		})
		if err != nil || operation.OutputVersionID != version {
			return db.AssetVersion{}, f, ErrDataOperationDenied
		}
	}
	a, err := q.LockAsset(ctx, db.LockAssetParams{WorkspaceID: ws, ID: asset})
	if err != nil {
		return db.AssetVersion{}, f, err
	}
	v, err := q.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: ws, AssetID: asset, ID: version})
	if err != nil {
		return v, f, err
	}
	if a.ArchivedAt.Valid || v.PublicationStatus != "draft" || v.Revision != revision {
		return v, f, ErrAssetConflict
	}
	if err := s.authorizePluginOutputVersion(ctx, q, ws, asset, version); err != nil {
		return v, f, err
	}
	candidate, err := q.GetDatasetReleaseCandidateForVersion(ctx, db.GetDatasetReleaseCandidateForVersionParams{
		WorkspaceID: ws, AssetID: asset, AssetVersionID: version,
	})
	if err == nil && candidate.Status != "preparing" {
		return v, f, ErrAssetConflict
	}
	if err == nil && s.workerAnnotationRelease != nil && candidate.AnnotationTaskID != s.workerAnnotationRelease.Preparation.AnnotationTaskID {
		return v, f, ErrDataOperationDenied
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return v, f, err
	}
	f, err = q.GetAssetFile(ctx, db.GetAssetFileParams{WorkspaceID: ws, AssetID: asset, VersionID: version, ID: file})
	return v, f, err
}

func (s *AssetTransferService) annotationReleaseTask(ctx context.Context, q *db.Queries, workspaceID, actorID pgtype.UUID) (db.AnnotationTask, error) {
	scope := s.workerAnnotationRelease
	if scope == nil || workspaceID != scope.Preparation.WorkspaceID || actorID != scope.Preparation.CreatedBy {
		return db.AnnotationTask{}, ErrDataOperationDenied
	}
	current, err := q.GetAnnotationReleasePreparation(ctx, db.GetAnnotationReleasePreparationParams{
		WorkspaceID: workspaceID, ID: scope.Preparation.ID,
	})
	if err != nil || current.Status != "running" || current.LeaseToken != scope.Preparation.LeaseToken {
		return db.AnnotationTask{}, ErrDataOperationConflict
	}
	task, err := q.GetAnnotationTask(ctx, db.GetAnnotationTaskParams{
		WorkspaceID: workspaceID, ID: current.AnnotationTaskID,
	})
	if err != nil || task.Status != "submitted" || task.Revision != current.AnnotationTaskRevision {
		return db.AnnotationTask{}, ErrAnnotationTaskConflict
	}
	return task, nil
}
func (s *AssetTransferService) current(ctx context.Context, q *db.Queries, u db.AssetUploadSession) error {
	if u.State == "cancelled" || u.State == "expired" || !u.ExpiresAt.Time.After(time.Now()) {
		return ErrAssetConflict
	}
	_, f, err := s.draft(ctx, q, u.WorkspaceID, u.AssetID, u.VersionID, u.FileID, u.Revision)
	if err != nil {
		return err
	}
	if !f.SizeBytes.Valid || !f.Sha256.Valid || f.SizeBytes.Int64 != u.ExpectedSize || f.Sha256.String != u.ExpectedSha256 {
		return ErrAssetConflict
	}
	return nil
}

type AssetUploadInput struct {
	ClientToken      string      `json:"client_token"`
	AttachmentSource pgtype.UUID `json:"-"`
	FileID           string      `json:"file_id"`
	Revision         int64       `json:"revision"`
}

// Reserve commits a durable intent before the first external operation. Retry
// identity belongs to the human initiating it, not to a browser-selected key.
func (s *AssetTransferService) Reserve(ctx context.Context, ws, asset, version, actor pgtype.UUID, in AssetUploadInput) (AssetUploadState, error) {
	var u db.AssetUploadSession
	client, err := assetUUID(in.ClientToken)
	if err != nil {
		return AssetUploadState{}, err
	}
	file, err := assetUUID(in.FileID)
	if err != nil || in.Revision < 1 {
		return AssetUploadState{}, ErrAssetInvalid
	}
	err = s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		prior, e := q.GetAssetUploadByToken(ctx, db.GetAssetUploadByTokenParams{WorkspaceID: ws, ActorID: actor, ClientToken: client})
		if e == nil {
			if prior.AssetID != asset || prior.VersionID != version || prior.FileID != file || prior.Revision != in.Revision || (in.AttachmentSource.Valid && (prior.SourceKind != "attachment" || prior.SourceReferenceID != in.AttachmentSource)) {
				return ErrAssetConflict
			}
			if err := s.authorizePluginOutputVersion(ctx, q, ws, asset, version); err != nil {
				return err
			}
			if prior.StoreID != s.Bytes.ID() {
				return ErrAssetStorageDisabled
			}
			u = prior
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		_, f, e := s.draft(ctx, q, ws, asset, version, file, in.Revision)
		if e != nil {
			return e
		}
		if !f.SizeBytes.Valid || !f.Sha256.Valid || !assetSHA.MatchString(f.Sha256.String) {
			return assetInvalid("upload needs declared size and SHA-256")
		}
		if f.SizeBytes.Int64 > s.Policy.MaxFileBytes {
			return ErrAssetQuota
		}
		if _, e = q.GetActiveAssetObjectReceipt(ctx, db.GetActiveAssetObjectReceiptParams{WorkspaceID: ws, AssetID: asset, VersionID: version, FileID: file}); e == nil {
			return ErrAssetConflict
		} else if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		usage, e := q.AssetStorageUsage(ctx, ws)
		if e != nil {
			return e
		}
		if usage.ActiveUploads >= s.Policy.MaxActiveUploads || f.SizeBytes.Int64 > s.Policy.QuotaBytes-usage.ReservedBytes {
			return ErrAssetQuota
		}
		partSize := int64(8 << 20)
		if f.SizeBytes.Int64 > partSize*assetstore.MaxParts {
			partSize = assetstore.MaxPartSize
		}
		count := max(int64(1), (f.SizeBytes.Int64+partSize-1)/partSize)
		id := dbid.NewV7()
		key := fmt.Sprintf("workspaces/%s/uploads/%s", ws.String(), id.String())
		if in.AttachmentSource.Valid {
			if _, e = q.GetAttachment(ctx, db.GetAttachmentParams{WorkspaceID: ws, ID: in.AttachmentSource}); e != nil {
				return e
			}
		}
		u, e = q.CreateAssetUpload(ctx, db.CreateAssetUploadParams{ID: id, WorkspaceID: ws, AssetID: asset, VersionID: version, FileID: file, ActorID: actor, ClientToken: client, Revision: in.Revision, StoreID: s.Bytes.ID(), ObjectKey: key, ExpectedSize: f.SizeBytes.Int64, ExpectedSha256: f.Sha256.String, PartSize: partSize, PartCount: int32(count), ExpiresAt: transferTime(time.Now().Add(s.Policy.SessionTTL))})
		if e == nil && in.AttachmentSource.Valid {
			u, e = q.BindAssetUploadAttachmentSource(ctx, db.BindAssetUploadAttachmentSourceParams{WorkspaceID: ws, ID: u.ID, SourceReferenceID: in.AttachmentSource})
		}
		return transferConflict(e)
	})
	return uploadState(u, nil), err
}

func (s *AssetTransferService) State(ctx context.Context, ws, id, actor pgtype.UUID) (AssetUploadState, error) {
	var u db.AssetUploadSession
	var parts []db.AssetUploadPart
	err := s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) (err error) {
		u, err = s.ownerUpload(ctx, q, ws, id, actor)
		if err != nil {
			return err
		}
		parts, err = q.ListAssetUploadParts(ctx, db.ListAssetUploadPartsParams{WorkspaceID: ws, UploadID: id})
		return err
	})
	return uploadState(u, parts), err
}

// Initialize can safely retry after an expired lease. A storage multipart
// created before the provider ID was recorded is found by the unique key.
func (s *AssetTransferService) Initialize(ctx context.Context, ws, id, actor pgtype.UUID) (AssetUploadState, error) {
	var u db.AssetUploadSession
	token := dbid.NewV7()
	claimed := false
	err := s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) (err error) {
		u, err = s.ownerUpload(ctx, q, ws, id, actor)
		if err != nil {
			return err
		}
		if u.State == "complete" {
			return nil
		}
		if err = s.current(ctx, q, u); err != nil {
			return err
		}
		if u.State == "uploading" {
			return nil
		}
		if u.State != "initializing" {
			return ErrAssetConflict
		}
		u, err = q.ClaimAssetUpload(ctx, db.ClaimAssetUploadParams{WorkspaceID: ws, ID: id, State: "initializing", LeaseToken: token, LeaseUntil: transferTime(time.Now().Add(2 * time.Minute))})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssetUploadBusy
		}
		claimed = err == nil
		return err
	})
	if err != nil || !claimed {
		return uploadState(u, nil), err
	}
	operation, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	upload, err := s.Bytes.ResumeOrStart(operation, u.ObjectKey)
	if err != nil {
		return AssetUploadState{}, err
	}
	if upload.StoreID != u.StoreID || upload.Key != u.ObjectKey || upload.ID == "" {
		return AssetUploadState{}, assetstore.ErrIntegrity
	}
	err = s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		current, e := s.ownerUpload(ctx, q, ws, id, actor)
		if e != nil {
			return e
		}
		if e = s.current(ctx, q, current); e != nil {
			return e
		}
		u, e = q.FinishAssetUploadInitialization(ctx, db.FinishAssetUploadInitializationParams{WorkspaceID: ws, ID: id, LeaseToken: token, BackendUploadID: upload.ID})
		return transferConflict(e)
	})
	return uploadState(u, nil), err
}

func expectedPartSize(u db.AssetUploadSession, number int32) (int64, error) {
	if number < 1 || number > u.PartCount {
		return 0, ErrAssetInvalid
	}
	if number < u.PartCount {
		return u.PartSize, nil
	}
	return u.ExpectedSize - int64(number-1)*u.PartSize, nil
}

// PutPart is immutable per slot: a retry must declare the same size and hash.
// Only a successfully persisted ETag makes the part eligible for sealing.
func (s *AssetTransferService) PutPart(ctx context.Context, ws, id, actor pgtype.UUID, number int32, spec assetstore.ObjectSpec, body io.Reader) error {
	if !assetSHA.MatchString(spec.SHA256) || body == nil {
		return ErrAssetInvalid
	}
	var u db.AssetUploadSession
	token := dbid.NewV7()
	claimed := false
	err := s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) (err error) {
		u, err = s.ownerUpload(ctx, q, ws, id, actor)
		if err != nil {
			return err
		}
		if err = s.current(ctx, q, u); err != nil {
			return err
		}
		if u.State != "uploading" {
			return ErrAssetConflict
		}
		size, e := expectedPartSize(u, number)
		if e != nil || size != spec.Size {
			return ErrAssetInvalid
		}
		parts, e := q.ListAssetUploadParts(ctx, db.ListAssetUploadPartsParams{WorkspaceID: ws, UploadID: id})
		if e != nil {
			return e
		}
		active := 0
		for _, p := range parts {
			if p.PartNumber == number {
				if p.SizeBytes != spec.Size || p.Sha256 != spec.SHA256 {
					return ErrAssetConflict
				}
				if p.State == "complete" {
					return nil
				}
			}
			if p.State == "writing" && p.LeaseUntil.Time.After(time.Now()) {
				active++
			}
		}
		if active >= s.Policy.MaxParallelParts {
			return ErrAssetUploadBusy
		}
		_, err = q.ClaimAssetUploadPart(ctx, db.ClaimAssetUploadPartParams{WorkspaceID: ws, UploadID: id, PartNumber: number, SizeBytes: spec.Size, Sha256: spec.SHA256, LeaseToken: token, LeaseUntil: transferTime(time.Now().Add(10 * time.Minute))})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssetUploadBusy
		}
		claimed = err == nil
		return err
	})
	if err != nil || !claimed {
		return err
	}
	operation, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	part, err := s.Bytes.PutPart(operation, backendUpload(u), number, spec, body)
	if err != nil {
		release, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelRelease()
		_ = s.Queries.ReleaseAssetUploadPartLease(release, db.ReleaseAssetUploadPartLeaseParams{WorkspaceID: ws, UploadID: id, PartNumber: number, LeaseToken: token})
		return err
	}
	return s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		current, e := s.ownerUpload(ctx, q, ws, id, actor)
		if e != nil {
			return e
		}
		if current.State != "uploading" {
			return ErrAssetConflict
		}
		if e = s.current(ctx, q, current); e != nil {
			return e
		}
		_, e = q.CompleteAssetUploadPart(ctx, db.CompleteAssetUploadPartParams{WorkspaceID: ws, UploadID: id, PartNumber: number, LeaseToken: token, Etag: part.ETag})
		return transferConflict(e)
	})
}

func (s *AssetTransferService) Complete(ctx context.Context, ws, id, actor pgtype.UUID) (AssetUploadState, error) {
	var u db.AssetUploadSession
	var parts []db.AssetUploadPart
	token := dbid.NewV7()
	claimed := false
	err := s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) (err error) {
		u, err = s.ownerUpload(ctx, q, ws, id, actor)
		if err != nil {
			return err
		}
		if u.State == "complete" {
			return nil
		}
		if err = s.current(ctx, q, u); err != nil {
			return err
		}
		if u.State != "uploading" && u.State != "sealing" {
			return ErrAssetConflict
		}
		parts, err = q.ListAssetUploadParts(ctx, db.ListAssetUploadPartsParams{WorkspaceID: ws, UploadID: id})
		if err != nil {
			return err
		}
		if len(parts) != int(u.PartCount) {
			return ErrAssetConflict
		}
		for i, p := range parts {
			if p.State != "complete" || p.PartNumber != int32(i+1) {
				return ErrAssetUploadBusy
			}
		}
		u, err = q.ClaimAssetUpload(ctx, db.ClaimAssetUploadParams{WorkspaceID: ws, ID: id, State: "sealing", LeaseToken: token, LeaseUntil: transferTime(time.Now().Add(45 * time.Minute))})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssetUploadBusy
		}
		claimed = err == nil
		return err
	})
	if err != nil || !claimed {
		return uploadState(u, parts), err
	}
	storedParts := make([]assetstore.Part, 0, len(parts))
	for _, p := range parts {
		storedParts = append(storedParts, assetstore.Part{Number: p.PartNumber, Size: p.SizeBytes, SHA256: p.Sha256, ETag: p.Etag})
	}
	operation, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	receipt, err := s.Bytes.Seal(operation, backendUpload(u), storedParts, assetstore.ObjectSpec{Size: u.ExpectedSize, SHA256: u.ExpectedSha256})
	if err != nil {
		// Completion is immutable and a subsequent retry reads the object back.
		// Releasing this lease does not assume the external completion failed.
		release, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelRelease()
		_ = s.Queries.ReleaseAssetUploadLease(release, db.ReleaseAssetUploadLeaseParams{WorkspaceID: ws, ID: id, LeaseToken: token})
		return AssetUploadState{}, err
	}
	if receipt.StoreID != u.StoreID || receipt.Key != u.ObjectKey || receipt.Size != u.ExpectedSize || receipt.SHA256 != u.ExpectedSha256 {
		return AssetUploadState{}, assetstore.ErrIntegrity
	}
	err = s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		current, e := s.ownerUpload(ctx, q, ws, id, actor)
		if e != nil {
			return e
		}
		if current.State != "sealing" || current.LeaseToken != token {
			return ErrAssetConflict
		}
		if e = s.current(ctx, q, current); e != nil {
			return e
		}
		_, e = q.CreateAssetObjectReceipt(ctx, db.CreateAssetObjectReceiptParams{ID: id, WorkspaceID: ws, AssetID: u.AssetID, VersionID: u.VersionID, FileID: u.FileID, StoreID: receipt.StoreID, ObjectKey: receipt.Key, SizeBytes: receipt.Size, Sha256: receipt.SHA256})
		if e != nil {
			return transferConflict(e)
		}
		if e = q.VerifyAssetFile(ctx, db.VerifyAssetFileParams{WorkspaceID: ws, ID: u.FileID, SizeBytes: pgtype.Int8{Int64: receipt.Size, Valid: true}, Sha256: pgtype.Text{String: receipt.SHA256, Valid: true}}); e != nil {
			return e
		}
		u, e = q.FinishAssetUpload(ctx, db.FinishAssetUploadParams{WorkspaceID: ws, ID: id, LeaseToken: token})
		if e != nil {
			return transferConflict(e)
		}
		v, e := q.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: ws, AssetID: u.AssetID, ID: u.VersionID})
		if e != nil {
			return e
		}
		if _, e = refreshAssetManifest(ctx, q, v); e != nil {
			return e
		}
		if e = q.ScheduleAssetStagingCleanup(ctx, db.ScheduleAssetStagingCleanupParams{ID: id, WorkspaceID: ws, StoreID: u.StoreID, ObjectKey: u.ObjectKey, BackendUploadID: u.BackendUploadID}); e != nil {
			return e
		}
		if e = (&AssetService{}).audit(ctx, q, ws, u.AssetID, u.VersionID, actor, "file_managed", u.Revision); e != nil {
			return e
		}
		if u.SourceKind == "attachment" {
			return (&AssetService{}).audit(ctx, q, ws, u.AssetID, u.VersionID, actor, "attachment_imported", u.Revision)
		}
		return nil
	})
	return uploadState(u, parts), err
}

func (s *AssetTransferService) Cancel(ctx context.Context, ws, id, actor pgtype.UUID) error {
	return s.transaction(ctx, ws, actor, func(q *db.Queries, member db.Member) error {
		u, e := q.LockAssetUpload(ctx, db.LockAssetUploadParams{WorkspaceID: ws, ID: id})
		if e != nil {
			return e
		}
		if u.ActorID != actor && member.Role != "owner" && member.Role != "admin" {
			return pgx.ErrNoRows
		}
		u, e = q.CancelAssetUpload(ctx, db.CancelAssetUploadParams{WorkspaceID: ws, ID: id})
		if e != nil {
			return transferConflict(e)
		}
		return q.ScheduleAssetCleanup(ctx, db.ScheduleAssetCleanupParams{ID: id, WorkspaceID: ws, StoreID: u.StoreID, ObjectKey: u.ObjectKey, BackendUploadID: u.BackendUploadID, NotBefore: transferTime(time.Now().Add(time.Hour))})
	})
}

// Canonical manifest v1 binds normalized content paths, all declared file
// bytes/roles/types, and typed metadata (including class and split mapping).
// It excludes machine locations, storage keys, timestamps, and reviewer claims.
func assetManifest(kind string, metadata []byte, files []db.AssetFile, receipts []db.AssetObjectReceipt) (string, bool, error) {
	if len(files) == 0 {
		return "", false, nil
	}
	byID := map[pgtype.UUID]db.AssetObjectReceipt{}
	for _, r := range receipts {
		if !r.DetachedAt.Valid && !r.DeletedAt.Valid {
			byID[r.FileID] = r
		}
	}
	type entry struct {
		Path        string `json:"path"`
		Role        string `json:"role"`
		Size        int64  `json:"size"`
		SHA256      string `json:"sha256"`
		ContentType string `json:"content_type"`
	}
	manifest := struct {
		Schema   string        `json:"schema"`
		Kind     string        `json:"kind"`
		Metadata AssetMetadata `json:"metadata"`
		Files    []entry       `json:"files"`
	}{Schema: "multica.asset-manifest.v1", Kind: kind, Files: make([]entry, 0, len(files))}
	if err := json.Unmarshal(metadata, &manifest.Metadata); err != nil {
		return "", false, err
	}
	ordered := slices.Clone(files)
	slices.SortFunc(ordered, func(a, b db.AssetFile) int {
		if a.RelativePath < b.RelativePath {
			return -1
		}
		if a.RelativePath > b.RelativePath {
			return 1
		}
		return 0
	})
	for _, f := range ordered {
		r, ok := byID[f.ID]
		if !ok || !f.SizeBytes.Valid || !f.Sha256.Valid || r.SizeBytes != f.SizeBytes.Int64 || r.Sha256 != f.Sha256.String {
			return "", false, nil
		}
		manifest.Files = append(manifest.Files, entry{f.RelativePath, f.Role, r.SizeBytes, r.Sha256, f.ContentType})
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return "", false, err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), true, nil
}

func refreshAssetManifest(ctx context.Context, q *db.Queries, v db.AssetVersion) (db.AssetVersion, error) {
	a, err := q.GetAsset(ctx, db.GetAssetParams{WorkspaceID: v.WorkspaceID, ID: v.AssetID})
	if err != nil {
		return v, err
	}
	files, err := q.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: v.WorkspaceID, AssetID: v.AssetID, VersionID: v.ID, PageLimit: 1001})
	if err != nil {
		return v, err
	}
	receipts, err := q.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: v.WorkspaceID, AssetID: v.AssetID, VersionID: v.ID})
	if err != nil {
		return v, err
	}
	digest, verified, err := assetManifest(a.Kind, v.Metadata, files, receipts)
	if err != nil {
		return v, err
	}
	evidence := db.SetAssetManifestEvidenceParams{WorkspaceID: v.WorkspaceID, AssetID: v.AssetID, ID: v.ID, VerificationStatus: "pending"}
	if verified {
		evidence.VerificationStatus = "verified"
		evidence.ManifestDigest = assetText(digest)
		evidence.VerifiedAt = transferTime(time.Now())
	}
	return q.SetAssetManifestEvidence(ctx, evidence)
}

// List returns only the caller's active, resumable intents for this version.
// The full completed-part set is read on selecting an individual intent.
func (s *AssetTransferService) List(ctx context.Context, ws, asset, version, actor pgtype.UUID, cursor string, limit int32) (AssetPage[AssetUploadState], error) {
	out := AssetPage[AssetUploadState]{Items: []AssetUploadState{}}
	if limit < 1 || limit > 100 {
		return out, ErrAssetInvalid
	}
	scope := assetScope(ws, asset, version, actor, "uploads")
	c, err := readAssetCursor(cursor, scope)
	if err != nil {
		return out, err
	}
	before, _ := optionalAssetUUID(c.ID)
	err = s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		if _, e := q.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: ws, AssetID: asset, ID: version}); e != nil {
			return e
		}
		rows, e := q.ListAssetUploadsByActor(ctx, db.ListAssetUploadsByActorParams{WorkspaceID: ws, ActorID: actor, AssetID: asset, VersionID: version, BeforeID: before, BeforeTime: transferTime(c.Time), PageLimit: limit + 1})
		if e != nil {
			return e
		}
		if len(rows) > int(limit) {
			rows = rows[:limit]
			last := rows[len(rows)-1]
			out.NextCursor = writeAssetCursor(assetCursor{Scope: scope, ID: last.ID.String(), Time: last.CreatedAt.Time})
		}
		for _, u := range rows {
			out.Items = append(out.Items, uploadState(u, nil))
		}
		return nil
	})
	return out, err
}
