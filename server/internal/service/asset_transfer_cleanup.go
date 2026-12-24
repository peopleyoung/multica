package service

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Sweep cleans only ledger-owned, expired/unreferenced keys. Cleanup intents
// outlive workspace metadata and are retried after external or database errors.
// No bucket prefix deletion, user path, or attachment store is involved.
func (s *AssetTransferService) Sweep(ctx context.Context) (int, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	expired, err := q.ExpireAssetUploads(ctx, s.Bytes.ID())
	if err != nil {
		return 0, err
	}
	for _, u := range expired {
		if err = q.ScheduleAssetCleanup(ctx, db.ScheduleAssetCleanupParams{ID: u.ID, WorkspaceID: u.WorkspaceID, StoreID: u.StoreID, ObjectKey: u.ObjectKey, BackendUploadID: u.BackendUploadID, NotBefore: transferTime(time.Now().Add(time.Hour))}); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	completed := 0
	for i := 0; i < 20; i++ {
		if err = ctx.Err(); err != nil {
			return completed, err
		}
		token := dbid.NewV7()
		intent, e := s.claimCleanup(ctx, token)
		if errors.Is(e, pgx.ErrNoRows) {
			break
		}
		if e != nil {
			return completed, e
		}
		inUse, e := s.Queries.AssetObjectInUse(ctx, db.AssetObjectInUseParams{StoreID: intent.StoreID, ObjectKey: intent.ObjectKey, IncludeReceipts: intent.Mode == "object"})
		if e == nil && !inUse {
			operation, cancel := context.WithTimeout(ctx, 2*time.Minute)
			e = s.Bytes.AbortStaging(operation, intent.ObjectKey)
			if e == nil && intent.Mode == "object" {
				e = s.Bytes.Delete(operation, intent.ObjectKey)
			}
			cancel()
			if e == nil {
				e = s.Queries.FinishAssetCleanup(ctx, db.FinishAssetCleanupParams{ID: intent.ID, LeaseToken: token})
				if e == nil {
					completed++
					continue
				}
			}
		}
		retry, cancelRetry := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		retryErr := s.Queries.RetryAssetCleanup(retry, db.RetryAssetCleanupParams{ID: intent.ID, LeaseToken: token, NotBefore: transferTime(time.Now().Add(time.Hour))})
		cancelRetry()
		if e != nil {
			return completed, e
		}
		if retryErr != nil {
			return completed, retryErr
		}
	}
	return completed, nil
}

// ManagedFile is an authorized read grant. Its receipt comes from byte
// read-back, never from a user-supplied key or a published declaration alone.
type ManagedFile struct {
	File    db.AssetFile
	Size    int64
	SHA256  string
	StoreID string
	key     string
}

func (s *AssetTransferService) AuthorizeFile(ctx context.Context, ws, asset, version, file, actor pgtype.UUID) (ManagedFile, error) {
	var grant ManagedFile
	var expectedAnnotationSHA string
	err := s.transaction(ctx, ws, actor, func(q *db.Queries, _ db.Member) error {
		if s.workerAnnotationRelease != nil {
			task, err := s.annotationReleaseTask(ctx, q, ws, actor)
			if err != nil || asset != task.AssetID || version != task.AssetVersionID {
				return ErrAnnotationTaskConflict
			}
			item, err := q.GetAnnotationTaskItemByAssetFile(ctx, db.GetAnnotationTaskItemByAssetFileParams{
				WorkspaceID: ws, TaskID: task.ID, AssetFileID: file,
			})
			if err != nil || item.ContentSha256 == "" {
				return ErrDataOperationDenied
			}
			expectedAnnotationSHA = item.ContentSha256
		}
		if s.workerDataOperation != nil {
			if ws != s.workerDataOperation.WorkspaceID || actor != s.workerDataOperation.CreatedBy ||
				asset != s.workerDataOperation.AssetID || version != s.workerDataOperation.SourceVersionID {
				return ErrDataOperationDenied
			}
			files, err := decodeDataOperationFiles(s.workerDataOperation.SourceFiles)
			if err != nil {
				return err
			}
			allowed := false
			for _, snapshot := range files {
				if snapshot.ID == file.String() {
					allowed = true
					break
				}
			}
			if !allowed {
				return ErrDataOperationDenied
			}
		}
		if err := s.authorizePluginOutputVersion(ctx, q, ws, asset, version); err != nil {
			return err
		}
		if _, err := q.GetAsset(ctx, db.GetAssetParams{WorkspaceID: ws, ID: asset}); err != nil {
			return err
		}
		f, err := q.GetAssetFile(ctx, db.GetAssetFileParams{WorkspaceID: ws, AssetID: asset, VersionID: version, ID: file})
		if err != nil {
			return err
		}
		r, err := q.GetActiveAssetObjectReceipt(ctx, db.GetActiveAssetObjectReceiptParams{WorkspaceID: ws, AssetID: asset, VersionID: version, FileID: file})
		if err != nil {
			return err
		}
		if !f.SizeBytes.Valid || !f.Sha256.Valid || r.SizeBytes != f.SizeBytes.Int64 || r.Sha256 != f.Sha256.String ||
			(expectedAnnotationSHA != "" && expectedAnnotationSHA != f.Sha256.String) {
			return ErrAssetConflict
		}
		if r.StoreID != s.Bytes.ID() {
			return ErrAssetStorageDisabled
		}
		grant = ManagedFile{File: f, Size: r.SizeBytes, SHA256: r.Sha256, StoreID: r.StoreID, key: r.ObjectKey}
		return (&AssetService{}).audit(ctx, q, ws, asset, version, actor, "file_download_authorized", 0)
	})
	return grant, err
}

func (s *AssetTransferService) OpenFile(ctx context.Context, grant ManagedFile, span *assetstore.ByteRange) (io.ReadCloser, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if grant.key == "" || grant.StoreID != s.Bytes.ID() || (span != nil && (span.Offset < 0 || span.Length <= 0 || span.Offset >= grant.Size || span.Length > grant.Size-span.Offset)) {
		return nil, ErrAssetInvalid
	}
	return s.Bytes.Open(ctx, grant.key, span)
}

// The backup pin and cleanup claim take the same short advisory lock. Use
// separate statements so READ COMMITTED sees a pin committed while waiting.
func (s *AssetTransferService) claimCleanup(ctx context.Context, token pgtype.UUID) (db.AssetCleanupIntent, error) {
	var intent db.AssetCleanupIntent
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return intent, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	if err = q.LockAssetStorageMaintenance(ctx, s.Bytes.ID()); err != nil {
		return intent, err
	}
	intent, err = q.ClaimAssetCleanup(ctx, db.ClaimAssetCleanupParams{StoreID: s.Bytes.ID(), LeaseToken: token, LeaseUntil: transferTime(time.Now().Add(5 * time.Minute))})
	if err != nil {
		return intent, err
	}
	return intent, tx.Commit(ctx)
}
