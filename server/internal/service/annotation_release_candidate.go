package service

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const annotationReleaseManifestPath = "multica/annotations.json"

type AnnotationReleaseCandidate struct {
	Candidate db.DatasetReleaseCandidate `json:"candidate"`
	Version   db.AssetVersion            `json:"version"`
}

type AnnotationReleaseReviewInput struct {
	WorkspaceID      pgtype.UUID
	CandidateID      pgtype.UUID
	ActorID          pgtype.UUID
	ExpectedRevision int64
	Reason           string
}

type AnnotationReleasePrepareInput struct {
	WorkspaceID      pgtype.UUID
	TaskID           pgtype.UUID
	ActorID          pgtype.UUID
	ExpectedRevision int64
	RetryKey         string
	Origin           DatasetToolOrigin
	Preparation      *db.AnnotationReleasePreparation
}

type annotationReleaseArchiveCheckpoint struct {
	StoreID   string `json:"store_id"`
	ObjectKey string `json:"object_key"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

func (s *AnnotationTaskService) ReleaseCandidateForTask(ctx context.Context, workspaceID, taskID pgtype.UUID) (AnnotationReleaseCandidate, error) {
	candidate, err := s.Queries.GetLatestDatasetReleaseCandidateForTask(ctx, db.GetLatestDatasetReleaseCandidateForTaskParams{
		WorkspaceID: workspaceID, AnnotationTaskID: taskID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version, err := s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: candidate.AssetID, ID: candidate.AssetVersionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	return AnnotationReleaseCandidate{Candidate: candidate, Version: version}, nil
}

func (s *AnnotationTaskService) ReleaseCandidateForVersion(ctx context.Context, workspaceID, assetID, versionID pgtype.UUID) (AnnotationReleaseCandidate, error) {
	candidate, err := s.Queries.GetDatasetReleaseCandidateForVersion(ctx, db.GetDatasetReleaseCandidateForVersionParams{
		WorkspaceID: workspaceID, AssetID: assetID, AssetVersionID: versionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version, err := s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: assetID, ID: versionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	return AnnotationReleaseCandidate{Candidate: candidate, Version: version}, nil
}

type annotationReleaseManifest struct {
	Schema               string                          `json:"schema"`
	TaskID               string                          `json:"task_id"`
	SourceAssetID        string                          `json:"source_asset_id"`
	SourceVersionID      string                          `json:"source_version_id"`
	SourceManifestDigest string                          `json:"source_manifest_digest"`
	SnapshotDigest       string                          `json:"snapshot_digest"`
	Labels               AnnotationLabelSchema           `json:"labels"`
	Items                []annotationReleaseManifestItem `json:"items"`
}

type annotationReleaseManifestItem struct {
	ItemID             string          `json:"item_id"`
	SourceFileID       string          `json:"source_file_id"`
	SourcePath         string          `json:"source_path"`
	SourceSHA256       string          `json:"source_sha256"`
	SubmissionID       string          `json:"submission_id"`
	SubmissionRevision int64           `json:"submission_revision"`
	ContentDigest      string          `json:"content_digest"`
	Annotations        json.RawMessage `json:"annotations"`
}

type annotationReleaseFile struct {
	path   string
	size   int64
	sha256 string
}

func annotationSnapshotDigest(task db.AnnotationTask, items []annotationValidationSnapshotItem) (string, error) {
	labelDigest := sha256.Sum256(task.LabelSchema)
	digestSnapshot := annotationValidationSnapshotDigest{
		SourceManifestDigest: task.SourceManifestDigest,
		LabelSchemaDigest:    hex.EncodeToString(labelDigest[:]),
		Items:                make([]annotationValidationDigestItem, 0, len(items)),
	}
	for _, item := range items {
		if item.ItemStatus != "submitted" || item.SubmissionID == nil || item.SubmissionRevisionActual == nil ||
			*item.SubmissionRevisionActual != item.SubmissionRevision || item.ContentDigest == nil ||
			item.SubmittedBy == nil || len(item.Annotations) == 0 || string(item.Annotations) == "null" {
			return "", ErrAnnotationTaskConflict
		}
		digestSnapshot.Items = append(digestSnapshot.Items, annotationValidationDigestItem{
			ItemID: item.ItemID, AssetFileID: item.AssetFileID, RelativePath: item.RelativePath,
			ContentSHA256: item.ContentSHA256, Ordinal: item.Ordinal, ItemStatus: item.ItemStatus,
			ItemSubmissionRevision: item.SubmissionRevision, SubmissionID: *item.SubmissionID,
			SubmissionRevision: *item.SubmissionRevisionActual, ContentDigest: *item.ContentDigest,
		})
	}
	raw, err := json.Marshal(digestSnapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func annotationDeterministicID(namespace pgtype.UUID, name string) pgtype.UUID {
	id := uuid.NewSHA1(uuid.UUID(namespace.Bytes), []byte(name))
	return pgtype.UUID{Bytes: id, Valid: true}
}

func verifyAnnotationSourceManifest(ctx context.Context, queries *db.Queries, task db.AnnotationTask) error {
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, ID: task.AssetVersionID,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (version.VerificationStatus != "verified" || !version.ManifestDigest.Valid ||
		version.ManifestDigest.String != task.SourceManifestDigest) {
		return ErrAnnotationTaskSourceChanged
	}
	if err != nil {
		return err
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return err
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{
		WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, VersionID: task.AssetVersionID, PageLimit: 1001,
	})
	if err != nil {
		return err
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{
		WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, VersionID: task.AssetVersionID,
	})
	if err != nil {
		return err
	}
	digest, complete, err := assetManifest("dataset", version.Metadata, files, receipts)
	if err != nil || !complete || digest != task.SourceManifestDigest {
		return ErrAnnotationTaskSourceChanged
	}
	return nil
}

func (s *AnnotationTaskService) PrepareRelease(ctx context.Context, input AnnotationReleasePrepareInput) (AnnotationReleaseCandidate, error) {
	workspaceID, taskID, actorID, expectedRevision := input.WorkspaceID, input.TaskID, input.ActorID, input.ExpectedRevision
	if !workspaceID.Valid || !taskID.Valid || !actorID.Valid || expectedRevision < 1 || !input.Origin.valid() {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskInvalid
	}
	if s.Transfers == nil {
		return AnnotationReleaseCandidate{}, ErrAssetStorageDisabled
	}
	existing, err := s.completedReleasePreparation(ctx, input)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	validated, err := s.Validate(ctx, workspaceID, taskID, actorID)
	if err != nil || !validated.Passed {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	task, report, items, err := s.releaseSnapshot(ctx, workspaceID, taskID, expectedRevision)
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	snapshotDigest, err := annotationSnapshotDigest(task, items)
	if err != nil || snapshotDigest != report.SnapshotDigest {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	archive, file, err := s.prepareAnnotationReleaseArchive(ctx, task, actorID, items, snapshotDigest, input.Preparation)
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	defer os.Remove(archive)
	candidateID := annotationDeterministicID(task.ID, snapshotDigest)
	versionID := annotationDeterministicID(candidateID, "asset-version")
	fileID := annotationDeterministicID(candidateID, annotationReleaseManifestPath)
	clientToken := annotationDeterministicID(candidateID, "upload/"+annotationReleaseManifestPath)
	version, candidate, err := s.registerPreparingAnnotationRelease(ctx, task, report, snapshotDigest, candidateID, versionID, fileID, actorID, file, input.Origin)
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	if candidate.Status == "pending_review" || candidate.Status == "approved" || candidate.Status == "published" {
		return AnnotationReleaseCandidate{Candidate: candidate, Version: version}, nil
	}
	if candidate.Status != "preparing" {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	if err := s.uploadAnnotationReleaseFile(ctx, task, actorID, version, fileID, clientToken, archive, file); err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version, err = s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: task.AssetID, ID: versionID,
	})
	if err != nil || version.VerificationStatus != "verified" || !version.ManifestDigest.Valid {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	candidate, err = s.finishPreparingAnnotationRelease(ctx, task, candidate, version, actorID)
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version.ReviewStatus = "pending"
	return AnnotationReleaseCandidate{Candidate: candidate, Version: version}, nil
}

func (s *AnnotationTaskService) prepareAnnotationReleaseArchive(
	ctx context.Context,
	task db.AnnotationTask,
	actorID pgtype.UUID,
	items []annotationValidationSnapshotItem,
	snapshotDigest string,
	preparation *db.AnnotationReleasePreparation,
) (string, annotationReleaseFile, error) {
	if preparation != nil {
		if s.Transfers == nil || s.Transfers.workerAnnotationRelease == nil {
			return "", annotationReleaseFile{}, ErrDataOperationDenied
		}
		if _, err := s.Transfers.annotationReleaseTask(ctx, s.Queries, task.WorkspaceID, actorID); err != nil {
			return "", annotationReleaseFile{}, err
		}
		var checkpoint annotationReleaseArchiveCheckpoint
		if json.Unmarshal(preparation.ArchiveCheckpoint, &checkpoint) == nil {
			archive, file, err := s.restoreAnnotationReleaseArchiveCheckpoint(ctx, task.WorkspaceID, *preparation, checkpoint)
			if err == nil {
				return archive, file, nil
			}
		}
	}
	archive, file, err := s.createAnnotationReleaseArchive(ctx, task, actorID, items, snapshotDigest)
	if err != nil || preparation == nil {
		return archive, file, err
	}
	_, err = s.persistAnnotationReleaseArchiveCheckpoint(ctx, *preparation, archive, file)
	if err != nil {
		_ = os.Remove(archive)
		return "", annotationReleaseFile{}, err
	}
	return archive, file, nil
}

func (s *AnnotationTaskService) restoreAnnotationReleaseArchiveCheckpoint(
	ctx context.Context,
	workspaceID pgtype.UUID,
	preparation db.AnnotationReleasePreparation,
	checkpoint annotationReleaseArchiveCheckpoint,
) (string, annotationReleaseFile, error) {
	keyPrefix := "workspaces/" + workspaceID.String() + "/annotation-release-staging/" + preparation.ID.String() + "/"
	if s.Transfers == nil || checkpoint.StoreID != s.Transfers.Bytes.ID() ||
		!strings.HasPrefix(checkpoint.ObjectKey, keyPrefix) || checkpoint.SizeBytes <= 0 ||
		checkpoint.SizeBytes > s.Transfers.Policy.MaxFileBytes || len(checkpoint.SHA256) != 64 {
		return "", annotationReleaseFile{}, ErrAnnotationTaskConflict
	}
	reader, err := s.Transfers.Bytes.Open(ctx, checkpoint.ObjectKey, nil)
	if err != nil {
		return "", annotationReleaseFile{}, err
	}
	file, err := os.CreateTemp("", "multica-annotation-release-restored-*.zip")
	if err != nil {
		_ = reader.Close()
		return "", annotationReleaseFile{}, err
	}
	archivePath := file.Name()
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(annotationContextReader{ctx: ctx, reader: reader}, checkpoint.SizeBytes+1))
	closeFileErr := file.Close()
	closeReaderErr := reader.Close()
	if copyErr != nil || closeFileErr != nil || closeReaderErr != nil || written != checkpoint.SizeBytes ||
		hex.EncodeToString(hasher.Sum(nil)) != checkpoint.SHA256 {
		_ = os.Remove(archivePath)
		if copyErr != nil {
			return "", annotationReleaseFile{}, copyErr
		}
		if closeFileErr != nil {
			return "", annotationReleaseFile{}, closeFileErr
		}
		if closeReaderErr != nil {
			return "", annotationReleaseFile{}, closeReaderErr
		}
		return "", annotationReleaseFile{}, assetstore.ErrIntegrity
	}
	return archivePath, annotationReleaseFile{path: "annotation-package.zip", size: checkpoint.SizeBytes, sha256: checkpoint.SHA256}, nil
}

func (s *AnnotationTaskService) persistAnnotationReleaseArchiveCheckpoint(
	ctx context.Context,
	preparation db.AnnotationReleasePreparation,
	archivePath string,
	file annotationReleaseFile,
) (annotationReleaseArchiveCheckpoint, error) {
	key := "workspaces/" + preparation.WorkspaceID.String() + "/annotation-release-staging/" +
		preparation.ID.String() + "/" + preparation.LeaseToken.String() + "/archive.zip"
	if err := s.Queries.ScheduleAnnotationReleaseStagingCleanup(ctx, db.ScheduleAnnotationReleaseStagingCleanupParams{
		ID:          annotationDeterministicID(preparation.ID, "archive-checkpoint-cleanup/"+preparation.LeaseToken.String()),
		WorkspaceID: preparation.WorkspaceID, StoreID: s.Transfers.Bytes.ID(), ObjectKey: key,
	}); err != nil {
		return annotationReleaseArchiveCheckpoint{}, err
	}
	dataOperations := DataOperationService{Transfers: s.Transfers}
	_, err := dataOperations.storeDataOperationOutput(ctx, key, localDataOperationOutput{
		declaration: dataOperationOutput{
			RelativePath: file.path, Role: "data", ContentType: "application/zip",
			SizeBytes: file.size, SHA256: file.sha256,
		},
		localPath: archivePath,
	})
	if err != nil {
		return annotationReleaseArchiveCheckpoint{}, err
	}
	checkpoint := annotationReleaseArchiveCheckpoint{
		StoreID: s.Transfers.Bytes.ID(), ObjectKey: key, SizeBytes: file.size, SHA256: file.sha256,
	}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return annotationReleaseArchiveCheckpoint{}, err
	}
	rows, err := s.Queries.SaveAnnotationReleaseArchiveCheckpoint(ctx, db.SaveAnnotationReleaseArchiveCheckpointParams{
		WorkspaceID: preparation.WorkspaceID, ID: preparation.ID, LeaseToken: preparation.LeaseToken,
		ArchiveCheckpoint: raw,
	})
	if err != nil {
		return annotationReleaseArchiveCheckpoint{}, err
	}
	if rows != 1 {
		return annotationReleaseArchiveCheckpoint{}, ErrAnnotationTaskConflict
	}
	return checkpoint, nil
}

func (s *AnnotationTaskService) completedReleasePreparation(ctx context.Context, input AnnotationReleasePrepareInput) (AnnotationReleaseCandidate, error) {
	candidate, err := s.Queries.GetCompletedDatasetReleaseCandidateByTaskRevision(ctx, db.GetCompletedDatasetReleaseCandidateByTaskRevisionParams{
		WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
		AnnotationTaskRevision: pgtype.Int8{Int64: input.ExpectedRevision, Valid: true},
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version, err := s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, ID: candidate.AssetVersionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	return AnnotationReleaseCandidate{Candidate: candidate, Version: version}, nil
}

func (s *AnnotationTaskService) releaseSnapshot(ctx context.Context, workspaceID, taskID pgtype.UUID, expectedRevision int64) (db.AnnotationTask, db.AnnotationValidationReport, []annotationValidationSnapshotItem, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	if task.Status != "submitted" || task.Revision != expectedRevision {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, ErrAnnotationTaskConflict
	}
	report, err := queries.GetLatestAnnotationValidationReport(ctx, db.GetLatestAnnotationValidationReportParams{WorkspaceID: workspaceID, TaskID: taskID})
	if err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	if !report.Passed || report.SourceManifestDigest != task.SourceManifestDigest {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, ErrAnnotationTaskConflict
	}
	snapshotRaw, err := queries.GetAnnotationTaskValidationSnapshot(ctx, db.GetAnnotationTaskValidationSnapshotParams{WorkspaceID: workspaceID, TaskID: taskID})
	if err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	var items []annotationValidationSnapshotItem
	if err := json.Unmarshal(snapshotRaw, &items); err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	if _, err := annotationSnapshotDigest(task, items); err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTask{}, db.AnnotationValidationReport{}, nil, err
	}
	return task, report, items, nil
}

func (s *AnnotationTaskService) createAnnotationReleaseArchive(ctx context.Context, task db.AnnotationTask, actorID pgtype.UUID, items []annotationValidationSnapshotItem, snapshotDigest string) (string, annotationReleaseFile, error) {
	if s.Transfers == nil || s.Transfers.Policy.MaxFileBytes <= 0 {
		return "", annotationReleaseFile{}, ErrAssetStorageDisabled
	}
	file, err := os.CreateTemp("", "multica-annotation-release-*.zip")
	if err != nil {
		return "", annotationReleaseFile{}, err
	}
	archivePath := file.Name()
	limited := &annotationReleaseLimitWriter{writer: file, limit: s.Transfers.Policy.MaxFileBytes}
	zipWriter := zip.NewWriter(limited)
	manifest := annotationReleaseManifest{
		Schema: "multica.annotation-package.v1", TaskID: task.ID.String(),
		SourceAssetID: task.AssetID.String(), SourceVersionID: task.AssetVersionID.String(),
		SourceManifestDigest: task.SourceManifestDigest, SnapshotDigest: snapshotDigest,
		Items: make([]annotationReleaseManifestItem, 0, len(items)),
	}
	if err := json.Unmarshal(task.LabelSchema, &manifest.Labels); err != nil {
		file.Close()
		os.Remove(archivePath)
		return "", annotationReleaseFile{}, ErrAnnotationTaskConflict
	}
	for index, item := range items {
		if err := ctx.Err(); err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, err
		}
		fileID, err := util.ParseUUID(item.AssetFileID)
		if err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, ErrAnnotationTaskConflict
		}
		grant, err := s.Transfers.AuthorizeFile(ctx, task.WorkspaceID, task.AssetID, task.AssetVersionID, fileID, actorID)
		if err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, err
		}
		if grant.File.RelativePath != item.RelativePath || grant.SHA256 != item.ContentSHA256 || grant.Size <= 0 {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, ErrAssetConflict
		}
		header := &zip.FileHeader{Name: path.Join("source", item.RelativePath), Method: zip.Deflate}
		header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
		entry, err := zipWriter.CreateHeader(header)
		if err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, err
		}
		reader, err := s.Transfers.OpenFile(ctx, grant, nil)
		if err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, err
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(entry, hasher), io.LimitReader(annotationContextReader{ctx: ctx, reader: reader}, grant.Size+1))
		closeErr := reader.Close()
		if copyErr != nil || closeErr != nil || written != grant.Size || hex.EncodeToString(hasher.Sum(nil)) != item.ContentSHA256 {
			file.Close()
			os.Remove(archivePath)
			if copyErr != nil {
				return "", annotationReleaseFile{}, copyErr
			}
			if closeErr != nil {
				return "", annotationReleaseFile{}, closeErr
			}
			return "", annotationReleaseFile{}, assetstore.ErrIntegrity
		}
		manifest.Items = append(manifest.Items, annotationReleaseManifestItem{
			ItemID: item.ItemID, SourceFileID: item.AssetFileID, SourcePath: item.RelativePath,
			SourceSHA256: item.ContentSHA256, SubmissionID: *item.SubmissionID,
			SubmissionRevision: *item.SubmissionRevisionActual, ContentDigest: *item.ContentDigest,
			Annotations: item.Annotations,
		})
		if err := reportAnnotationReleaseProgress(ctx, annotationReleaseProgress{
			Stage: "packaging", CompletedItems: index + 1, TotalItems: len(items), Checkpoint: item.RelativePath,
		}); err != nil {
			file.Close()
			os.Remove(archivePath)
			return "", annotationReleaseFile{}, err
		}
	}
	header := &zip.FileHeader{Name: annotationReleaseManifestPath, Method: zip.Deflate}
	header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
	entry, err := zipWriter.CreateHeader(header)
	if err == nil {
		encoder := json.NewEncoder(entry)
		err = encoder.Encode(manifest)
	}
	if err == nil {
		err = zipWriter.Close()
	} else {
		_ = zipWriter.Close()
	}
	if err != nil {
		file.Close()
		os.Remove(archivePath)
		return "", annotationReleaseFile{}, err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(archivePath)
		return "", annotationReleaseFile{}, err
	}
	info, err := file.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > s.Transfers.Policy.MaxFileBytes {
		file.Close()
		os.Remove(archivePath)
		if err != nil {
			return "", annotationReleaseFile{}, err
		}
		return "", annotationReleaseFile{}, ErrAssetQuota
	}
	if err := file.Close(); err != nil {
		os.Remove(archivePath)
		return "", annotationReleaseFile{}, err
	}
	input, err := os.Open(archivePath)
	if err != nil {
		os.Remove(archivePath)
		return "", annotationReleaseFile{}, err
	}
	hasher := sha256.New()
	size, copyErr := io.Copy(hasher, input)
	closeErr := input.Close()
	if copyErr != nil || closeErr != nil {
		os.Remove(archivePath)
		if copyErr != nil {
			return "", annotationReleaseFile{}, copyErr
		}
		return "", annotationReleaseFile{}, closeErr
	}
	return archivePath, annotationReleaseFile{path: "annotation-package.zip", size: size, sha256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

type annotationReleaseLimitWriter struct {
	writer io.Writer
	limit  int64
	wrote  int64
}

func (w *annotationReleaseLimitWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.wrote
	if remaining <= 0 {
		return 0, ErrAssetQuota
	}
	if int64(len(p)) > remaining {
		written, err := w.writer.Write(p[:remaining])
		w.wrote += int64(written)
		if err != nil {
			return written, err
		}
		return written, ErrAssetQuota
	}
	written, err := w.writer.Write(p)
	w.wrote += int64(written)
	return written, err
}

type annotationContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r annotationContextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func (s *AnnotationTaskService) registerPreparingAnnotationRelease(ctx context.Context, task db.AnnotationTask, report db.AnnotationValidationReport, snapshotDigest string, candidateID, versionID, fileID, actorID pgtype.UUID, file annotationReleaseFile, origin DatasetToolOrigin) (db.AssetVersion, db.DatasetReleaseCandidate, error) {
	var version db.AssetVersion
	var candidate db.DatasetReleaseCandidate
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return version, candidate, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if s.Transfers.workerAnnotationRelease != nil {
		if _, err := s.Transfers.annotationReleaseTask(ctx, queries, task.WorkspaceID, actorID); err != nil {
			return version, candidate, err
		}
	}
	currentTask, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: task.WorkspaceID, ID: task.ID})
	if err != nil {
		return version, candidate, err
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: task.WorkspaceID, ID: task.AssetID})
	if err != nil {
		return version, candidate, err
	}
	if currentTask.Status != "submitted" || currentTask.Revision != task.Revision || asset.Kind != "dataset" || asset.ArchivedAt.Valid {
		return version, candidate, ErrAnnotationTaskConflict
	}
	if err := verifyAnnotationSourceManifest(ctx, queries, task); err != nil {
		return version, candidate, err
	}
	latest, err := queries.GetLatestAnnotationValidationReport(ctx, db.GetLatestAnnotationValidationReportParams{WorkspaceID: task.WorkspaceID, TaskID: task.ID})
	if err != nil || !latest.Passed || latest.SnapshotDigest != snapshotDigest ||
		latest.SourceManifestDigest != report.SourceManifestDigest {
		return version, candidate, ErrAnnotationTaskConflict
	}
	if existing, err := queries.GetDatasetReleaseCandidateByTaskSnapshot(ctx, db.GetDatasetReleaseCandidateByTaskSnapshotParams{
		WorkspaceID: task.WorkspaceID, AnnotationTaskID: task.ID, AnnotationSnapshotDigest: snapshotDigest,
	}); err == nil {
		version, err = queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, ID: existing.AssetVersionID})
		if err != nil {
			return version, candidate, err
		}
		return version, existing, tx.Commit(ctx)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return version, candidate, err
	}
	metadata, _ := json.Marshal(AssetMetadata{Format: "multica-annotation-package"})
	version, err = queries.CreateAssetVersion(ctx, db.CreateAssetVersionParams{
		ID: versionID, WorkspaceID: task.WorkspaceID, AssetID: task.AssetID,
		Label: "annotations-" + candidateID.String(), Metadata: metadata,
		SourceSummary: "Annotation task " + task.ID.String(), CreatedBy: actorID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return version, candidate, ErrAnnotationTaskConflict
		}
		return version, candidate, err
	}
	if err := queries.CreateAssetFile(ctx, db.CreateAssetFileParams{
		ID: fileID, WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, VersionID: version.ID,
		RelativePath: file.path, Role: "data", SizeBytes: pgtype.Int8{Int64: file.size, Valid: true},
		Sha256: pgtype.Text{String: file.sha256, Valid: true}, ContentType: "application/zip",
	}); err != nil {
		return version, candidate, err
	}
	if err := queries.CreateAssetRelation(ctx, db.CreateAssetRelationParams{
		ID: annotationDeterministicID(candidateID, "source-relation"), WorkspaceID: task.WorkspaceID,
		AssetID: task.AssetID, VersionID: version.ID, SourceVersionID: task.AssetVersionID, Kind: "derived_from",
	}); err != nil {
		return version, candidate, err
	}
	if err := (&AssetService{}).audit(ctx, queries, task.WorkspaceID, task.AssetID, version.ID, actorID, "annotation_release_preparing", version.Revision); err != nil {
		return version, candidate, err
	}
	candidate, err = queries.CreatePreparingDatasetReleaseCandidate(ctx, db.CreatePreparingDatasetReleaseCandidateParams{
		ID: candidateID, WorkspaceID: task.WorkspaceID, AssetID: task.AssetID,
		AssetVersionID: version.ID, AnnotationTaskID: task.ID, ValidationReportID: report.ID,
		SourceManifestDigest: task.SourceManifestDigest, AnnotationSnapshotDigest: snapshotDigest,
		FrozenRevision: version.Revision, CreatedBy: actorID,
		OriginAgentTaskID: origin.AgentTaskID, OriginCapabilitySnapshotID: origin.CapabilitySnapshotID,
		AnnotationTaskRevision: pgtype.Int8{Int64: task.Revision, Valid: true},
	})
	if err != nil {
		return version, candidate, assetWriteError(err)
	}
	if err := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
		ID: dbid.NewV7(), WorkspaceID: task.WorkspaceID, CandidateID: candidateID,
		Revision: candidate.Revision, Action: "preparing", ActorID: actorID, Details: []byte(`{}`),
	}); err != nil {
		return version, candidate, err
	}
	if err := tx.Commit(ctx); err != nil {
		return version, candidate, err
	}
	return version, candidate, nil
}

func (s *AnnotationTaskService) uploadAnnotationReleaseFile(ctx context.Context, task db.AnnotationTask, actorID pgtype.UUID, version db.AssetVersion, fileID, clientToken pgtype.UUID, archivePath string, file annotationReleaseFile) error {
	state, err := s.Transfers.Reserve(ctx, task.WorkspaceID, task.AssetID, version.ID, actorID, AssetUploadInput{
		ClientToken: clientToken.String(), FileID: fileID.String(), Revision: version.Revision,
	})
	if err != nil || state.State == "complete" {
		return err
	}
	state, err = s.Transfers.Initialize(ctx, task.WorkspaceID, state.ID, actorID)
	if err != nil {
		return err
	}
	input, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer input.Close()
	for part := int32(1); part <= state.PartCount; part++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		offset := int64(part-1) * state.PartSize
		partSize := state.PartSize
		if part == state.PartCount {
			partSize = state.SizeBytes - offset
		}
		hasher := sha256.New()
		if _, err := io.Copy(hasher, io.NewSectionReader(input, offset, partSize)); err != nil {
			return err
		}
		if err := s.Transfers.PutPart(ctx, task.WorkspaceID, state.ID, actorID, part,
			assetstore.ObjectSpec{Size: partSize, SHA256: hex.EncodeToString(hasher.Sum(nil))}, io.NewSectionReader(input, offset, partSize)); err != nil {
			return err
		}
	}
	_, err = s.Transfers.Complete(ctx, task.WorkspaceID, state.ID, actorID)
	return err
}

func (s *AnnotationTaskService) finishPreparingAnnotationRelease(ctx context.Context, task db.AnnotationTask, candidate db.DatasetReleaseCandidate, version db.AssetVersion, actorID pgtype.UUID) (db.DatasetReleaseCandidate, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return candidate, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if s.Transfers.workerAnnotationRelease != nil {
		if _, err := s.Transfers.annotationReleaseTask(ctx, queries, task.WorkspaceID, actorID); err != nil {
			return candidate, err
		}
	}
	currentTask, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: task.WorkspaceID, ID: task.ID})
	if err != nil {
		return candidate, err
	}
	if currentTask.Status != "submitted" || currentTask.Revision != task.Revision {
		return candidate, ErrAnnotationTaskConflict
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: task.WorkspaceID, ID: task.AssetID})
	if err != nil || asset.ArchivedAt.Valid || asset.Kind != "dataset" {
		return candidate, ErrAnnotationTaskConflict
	}
	if err := verifyAnnotationSourceManifest(ctx, queries, task); err != nil {
		return candidate, err
	}
	currentVersion, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, ID: version.ID})
	if err != nil || currentVersion.Revision != candidate.FrozenRevision || currentVersion.VerificationStatus != "verified" ||
		!currentVersion.ManifestDigest.Valid || !version.ManifestDigest.Valid || currentVersion.ManifestDigest.String != version.ManifestDigest.String {
		return candidate, ErrAnnotationTaskConflict
	}
	latest, err := queries.GetLatestAnnotationValidationReport(ctx, db.GetLatestAnnotationValidationReportParams{WorkspaceID: task.WorkspaceID, TaskID: task.ID})
	if err != nil || !latest.Passed || latest.SnapshotDigest != candidate.AnnotationSnapshotDigest ||
		latest.SourceManifestDigest != candidate.SourceManifestDigest {
		return candidate, ErrAnnotationTaskConflict
	}
	updated, err := queries.FinalizeDatasetReleaseCandidate(ctx, db.FinalizeDatasetReleaseCandidateParams{
		WorkspaceID: task.WorkspaceID, ID: candidate.ID, Revision: candidate.Revision,
		CandidateManifestDigest: assetText(currentVersion.ManifestDigest.String),
	})
	if err != nil {
		return candidate, ErrAnnotationTaskConflict
	}
	if rows, err := queries.SetAssetVersionReviewStatus(ctx, db.SetAssetVersionReviewStatusParams{
		WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, ID: version.ID, ReviewStatus: "pending",
	}); err != nil || rows != 1 {
		return candidate, ErrAnnotationTaskConflict
	}
	if rows, err := queries.SetAnnotationTaskInReview(ctx, db.SetAnnotationTaskInReviewParams{
		WorkspaceID: task.WorkspaceID, ID: task.ID, Revision: task.Revision,
	}); err != nil || rows != 1 {
		return candidate, ErrAnnotationTaskConflict
	}
	if err := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
		ID: dbid.NewV7(), WorkspaceID: task.WorkspaceID, CandidateID: candidate.ID,
		Revision: updated.Revision, Action: "prepared", ActorID: actorID,
		Details: json.RawMessage(fmt.Sprintf(`{"manifest_digest":%q,"snapshot_digest":%q}`, currentVersion.ManifestDigest.String, candidate.AnnotationSnapshotDigest)),
	}); err != nil {
		return candidate, err
	}
	if err := tx.Commit(ctx); err != nil {
		return candidate, err
	}
	return updated, nil
}

func (s *AnnotationTaskService) ApproveReleaseCandidate(ctx context.Context, input AnnotationReleaseReviewInput) (AnnotationReleaseCandidate, error) {
	input.Reason = strings.TrimSpace(input.Reason)
	if !input.WorkspaceID.Valid || !input.CandidateID.Valid || !input.ActorID.Valid || input.ExpectedRevision < 1 || len(input.Reason) > 4000 {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskInvalid
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	candidate, err := queries.GetDatasetReleaseCandidate(ctx, db.GetDatasetReleaseCandidateParams{
		WorkspaceID: input.WorkspaceID, ID: input.CandidateID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{
		WorkspaceID: input.WorkspaceID, ID: candidate.AnnotationTaskID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: input.WorkspaceID, ID: candidate.AssetID})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	candidate, err = queries.LockDatasetReleaseCandidate(ctx, db.LockDatasetReleaseCandidateParams{
		WorkspaceID: input.WorkspaceID, ID: input.CandidateID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	if task.Status != "in_review" || asset.Kind != "dataset" || asset.ArchivedAt.Valid ||
		candidate.Status != "pending_review" || candidate.Revision != input.ExpectedRevision ||
		!candidate.CandidateManifestDigest.Valid {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, ID: candidate.AssetVersionID,
	})
	if err != nil || version.PublicationStatus != "draft" || version.Revision != candidate.FrozenRevision ||
		version.VerificationStatus != "verified" || version.ReviewStatus != "pending" || !version.ManifestDigest.Valid ||
		version.ManifestDigest.String != candidate.CandidateManifestDigest.String {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	if err := verifyAnnotationSourceManifest(ctx, queries, task); err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	report, err := queries.GetAnnotationValidationReport(ctx, db.GetAnnotationValidationReportParams{
		WorkspaceID: input.WorkspaceID, TaskID: task.ID, ID: candidate.ValidationReportID,
	})
	if err != nil || !report.Passed ||
		report.SnapshotDigest != candidate.AnnotationSnapshotDigest || report.SourceManifestDigest != candidate.SourceManifestDigest {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, VersionID: candidate.AssetVersionID, PageLimit: 1001,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, VersionID: candidate.AssetVersionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	digest, complete, err := assetManifest(asset.Kind, version.Metadata, files, receipts)
	if err != nil || !complete || digest != candidate.CandidateManifestDigest.String {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	approved, err := queries.ReviewDatasetReleaseCandidate(ctx, db.ReviewDatasetReleaseCandidateParams{
		WorkspaceID: input.WorkspaceID, ID: candidate.ID, Revision: input.ExpectedRevision,
		Status: "approved", ReviewedBy: input.ActorID, DecisionReason: input.Reason,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	if rows, err := queries.SetAssetVersionReviewStatus(ctx, db.SetAssetVersionReviewStatusParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, ID: candidate.AssetVersionID, ReviewStatus: "approved",
	}); err != nil || rows != 1 {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	if rows, err := queries.SetAnnotationTaskAccepted(ctx, db.SetAnnotationTaskAcceptedParams{
		WorkspaceID: input.WorkspaceID, ID: task.ID,
	}); err != nil || rows != 1 {
		return AnnotationReleaseCandidate{}, ErrAnnotationTaskConflict
	}
	details, _ := json.Marshal(map[string]string{
		"reason": input.Reason, "manifest_digest": candidate.CandidateManifestDigest.String,
		"snapshot_digest": candidate.AnnotationSnapshotDigest,
	})
	if err := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
		ID: dbid.NewV7(), WorkspaceID: input.WorkspaceID, CandidateID: candidate.ID,
		Revision: approved.Revision, Action: "approved", ActorID: input.ActorID, Details: details,
	}); err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	if err := (&AssetService{}).audit(ctx, queries, input.WorkspaceID, candidate.AssetID, candidate.AssetVersionID, input.ActorID, "annotation_release_approved", approved.Revision); err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	version, err = s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: input.WorkspaceID, AssetID: candidate.AssetID, ID: candidate.AssetVersionID,
	})
	if err != nil {
		return AnnotationReleaseCandidate{}, err
	}
	return AnnotationReleaseCandidate{Candidate: approved, Version: version}, nil
}
