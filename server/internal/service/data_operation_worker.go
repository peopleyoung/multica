package service

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	_ "golang.org/x/image/webp"
)

const (
	dataOperationLeaseDuration = 90 * time.Second
	maxExtractedFileBytes      = int64(2 << 30)
	maxExtractedTotalBytes     = int64(10 << 30)
	maxExtractedFiles          = 1000
	maxArchiveExpansionRatio   = uint64(200)
	dataOperationTaskTimeout   = 2 * time.Hour
)

type dataOperationProgress struct {
	Stage          string `json:"stage"`
	CompletedItems int    `json:"completed_items"`
	TotalItems     int    `json:"total_items"`
	CompletedBytes int64  `json:"completed_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	Checkpoint     string `json:"checkpoint,omitempty"`
}

type dataOperationProgressCallback func(dataOperationProgress, dataOperationReport) error

type dataOperationIssue struct {
	FileID string `json:"file_id"`
	Path   string `json:"path"`
	Code   string `json:"code"`
}

type dataOperationReport struct {
	CheckedFiles      int                  `json:"checked_files"`
	CheckedBytes      int64                `json:"checked_bytes"`
	ImageFiles        int                  `json:"image_files"`
	DuplicateGroups   [][]string           `json:"duplicate_groups,omitempty"`
	Issues            []dataOperationIssue `json:"issues,omitempty"`
	OutputFiles       int                  `json:"output_files,omitempty"`
	OutputBytes       int64                `json:"output_bytes,omitempty"`
	VideosProcessed   int                  `json:"videos_processed,omitempty"`
	FramesExtracted   int                  `json:"frames_extracted,omitempty"`
	ProcessingVersion string               `json:"processing_version,omitempty"`
}

type dataOperationOutput struct {
	RelativePath string `json:"relative_path"`
	Role         string `json:"role"`
	ContentType  string `json:"content_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"sha256"`
}

type dataOperationStagedOutput struct {
	dataOperationOutput
	ObjectKey string `json:"object_key"`
}

type dataOperationOutputPlan struct {
	StoreID              string                      `json:"store_id,omitempty"`
	SourceManifestDigest string                      `json:"source_manifest_digest,omitempty"`
	Operation            string                      `json:"operation,omitempty"`
	OptionsDigest        string                      `json:"options_digest,omitempty"`
	ProcessorVersion     string                      `json:"processor_version,omitempty"`
	Complete             bool                        `json:"complete,omitempty"`
	Files                []dataOperationOutput       `json:"files"`
	Staging              []dataOperationStagedOutput `json:"staging,omitempty"`
}

const dataOperationProcessorVersion = "1"

type dataOperationLease struct {
	queries *db.Queries
	run     db.DataOperationRun
	cancel  context.CancelFunc
	stop    chan struct{}
	done    chan struct{}
}

func (s *DataOperationService) Tick(ctx context.Context) (int, error) {
	if s.Transfers == nil {
		return 0, ErrAssetStorageDisabled
	}
	expired, err := s.expirePluginDataOperations(ctx)
	if err != nil {
		return 0, err
	}
	capacity := s.WorkerCapacity
	if capacity == nil {
		capacity = &DatasetWorkerCapacity{TxStarter: s.TxStarter, Queries: s.Queries}
	}
	tx, queries, available, err := capacity.BeginClaim(ctx)
	if err != nil {
		return expired, err
	}
	if !available {
		return expired, nil
	}
	run, err := queries.ClaimNextDataOperation(ctx, db.ClaimNextDataOperationParams{
		LeaseToken: dbid.NewV7(), LeaseUntil: transferTime(time.Now().Add(dataOperationLeaseDuration)),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		return expired, nil
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return expired, err
	}
	if err := tx.Commit(ctx); err != nil {
		return expired, err
	}
	if err := s.reconcileDataOperation(ctx, run); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return expired + 1, err
	}
	return expired + 1, nil
}

func (s *DataOperationService) expirePluginDataOperations(ctx context.Context) (int, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	runs, err := q.ExpirePluginDataOperations(ctx)
	if err != nil {
		return 0, err
	}
	for _, run := range runs {
		if err := schedulePluginDataOperationOutputCleanup(ctx, q, run); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(runs), nil
}

func (s *DataOperationService) reconcileDataOperation(parent context.Context, run db.DataOperationRun) error {
	taskCtx, cancelTask := context.WithTimeout(parent, dataOperationTaskTimeout)
	defer cancelTask()
	operationCtx, lease := s.startDataOperationLease(taskCtx, run)
	defer lease.stopAndWait()
	if run.CancelRequested {
		return s.finishDataOperation(run, "cancelled", dataOperationReport{}, "", false)
	}
	if run.PauseRequested {
		return s.finishDataOperation(run, "paused", dataOperationReport{}, "", false)
	}
	files, err := decodeDataOperationFiles(run.SourceFiles)
	if err != nil {
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "invalid_snapshot", false)
	}
	workerTransfers := s.workerTransfers(run)
	inputDir, err := os.MkdirTemp("", "multica-data-input-")
	if err != nil {
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "worker_storage_unavailable", true)
	}
	defer os.RemoveAll(inputDir)
	progressCallback := func(progress dataOperationProgress, report dataOperationReport) error {
		return s.saveDataOperationProgress(run, progress, report, run.OutputVersionID, run.OutputPlan, run.OutputManifestDigest)
	}
	materialized, err := s.materializeDataOperationInputs(operationCtx, workerTransfers, run, files, inputDir, progressCallback)
	if err != nil {
		if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
			return nil
		}
		if errors.Is(err, assetstore.ErrIntegrity) || errors.Is(err, ErrDataOperationInvalid) || errors.Is(err, ErrAssetConflict) {
			return s.finishDataOperation(run, "failed", dataOperationReport{}, "input_integrity", false)
		}
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "input_unavailable", true)
	}
	if err := s.verifyDataOperationSource(operationCtx, run); err != nil {
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "source_changed", false)
	}
	if run.Operation == "inspect" || run.Operation == "clean" {
		var totalBytes int64
		for _, file := range files {
			totalBytes += file.SizeBytes
		}
		report, err := inspectDataOperation(operationCtx, files, materialized, run.Operation == "clean", func(completed int, bytes int64, report dataOperationReport) error {
			checkpoint := ""
			if completed > 0 && completed <= len(files) {
				checkpoint = files[completed-1].RelativePath
			}
			return progressCallback(dataOperationProgress{
				Stage: "checking", CompletedItems: completed, TotalItems: len(files),
				CompletedBytes: bytes, TotalBytes: totalBytes, Checkpoint: checkpoint,
			}, report)
		})
		if err != nil {
			if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
				return nil
			}
			if errors.Is(err, ErrDataOperationInvalid) || errors.Is(err, assetstore.ErrIntegrity) {
				return s.finishDataOperation(run, "failed", report, "input_integrity", false)
			}
			return s.finishDataOperation(run, "failed", report, "inspection_unavailable", true)
		}
		if err := s.verifyDataOperationSource(operationCtx, run); err != nil {
			return s.finishDataOperation(run, "failed", report, "source_changed", false)
		}
		return s.finishDataOperation(run, "succeeded", report, "", false)
	}
	if run.Operation != "unzip" && run.Operation != "extract_video_frames" {
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "invalid_snapshot", false)
	}
	outputDir, err := os.MkdirTemp("", "multica-data-output-")
	if err != nil {
		return s.finishDataOperation(run, "failed", dataOperationReport{}, "worker_storage_unavailable", true)
	}
	defer os.RemoveAll(outputDir)
	var outputs []localDataOperationOutput
	var report dataOperationReport
	outputs, report, err = s.restoreDataOperationCheckpoint(operationCtx, run, outputDir)
	if err != nil {
		return s.finishDataOperation(run, "failed", report, "checkpoint_unavailable", true)
	}
	restoredCheckpoint := len(outputs) > 0
	if restoredCheckpoint {
		_ = json.Unmarshal(run.Report, &report)
	} else if run.Operation == "unzip" {
		if len(files) != 1 {
			return s.finishDataOperation(run, "failed", report, "invalid_snapshot", false)
		}
		outputs, report, err = extractDataArchive(operationCtx, files[0], materialized[files[0].ID], outputDir, func(completed, totalItems int, completedBytes, totalBytes int64, checkpoint string, report dataOperationReport) error {
			return progressCallback(dataOperationProgress{
				Stage: "extracting", CompletedItems: completed, TotalItems: totalItems,
				CompletedBytes: completedBytes, TotalBytes: totalBytes, Checkpoint: checkpoint,
			}, report)
		})
	} else {
		var options videoFrameOptions
		if err := json.Unmarshal(run.Options, &options); err != nil {
			return s.finishDataOperation(run, "failed", report, "invalid_snapshot", false)
		}
		outputs, report, err = extractVideoFrames(operationCtx, files, materialized, outputDir, options, func(completed, totalItems int, completedBytes, totalBytes int64, checkpoint string, report dataOperationReport) error {
			return progressCallback(dataOperationProgress{
				Stage: "extracting", CompletedItems: int(completed), TotalItems: int(totalItems),
				CompletedBytes: completedBytes, TotalBytes: totalBytes, Checkpoint: checkpoint,
			}, report)
		})
	}
	if err != nil {
		if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
			return nil
		}
		if errors.Is(err, ErrDataOperationInvalid) || errors.Is(err, ErrAssetQuota) || errors.Is(err, assetstore.ErrIntegrity) {
			if run.Operation == "unzip" {
				return s.finishDataOperation(run, "failed", report, "archive_rejected", false)
			}
			return s.finishDataOperation(run, "failed", report, "video_processing_rejected", false)
		}
		if run.Operation == "unzip" {
			return s.finishDataOperation(run, "failed", report, "archive_unavailable", true)
		}
		return s.finishDataOperation(run, "failed", report, "video_processing_unavailable", true)
	}
	if !restoredCheckpoint {
		checkpointPlan, err := s.persistDataOperationCheckpoint(operationCtx, run, outputs, report)
		if err != nil {
			if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
				return nil
			}
			return s.finishDataOperation(run, "failed", report, "checkpoint_unavailable", true)
		}
		run.OutputPlan = checkpointPlan
	}
	if state, controlErr := s.requestedControlState(run); controlErr == nil && state != "" {
		return s.finishDataOperation(run, state, report, "", false)
	}
	if err := s.verifyDataOperationSource(operationCtx, run); err != nil {
		return s.finishDataOperation(run, "failed", report, "source_changed", false)
	}
	for _, output := range outputs {
		if output.declaration.SizeBytes > s.Transfers.Policy.MaxFileBytes {
			return s.finishDataOperation(run, "failed", report, "output_file_too_large", false)
		}
	}
	version, outputPlan, err := s.prepareDataOperationOutput(operationCtx, run, outputs)
	if err != nil {
		if errors.Is(err, ErrAssetInvalid) || errors.Is(err, ErrAssetConflict) || errors.Is(err, ErrDataOperationConflict) {
			return s.finishDataOperation(run, "failed", report, "output_conflict", false)
		}
		return s.finishDataOperation(run, "failed", report, "output_unavailable", true)
	}
	run.OutputVersionID = version.ID
	run.OutputPlan = outputPlan
	if err := s.saveDataOperationProgress(run, dataOperationProgress{Stage: "uploading", TotalItems: len(outputs), TotalBytes: report.OutputBytes}, report, version.ID, outputPlan, pgtype.Text{}); err != nil {
		return err
	}
	var uploadedBytes int64
	for index, output := range outputs {
		if state, controlErr := s.requestedControlState(run); controlErr != nil {
			return s.finishDataOperation(run, "failed", report, "control_state_unavailable", true)
		} else if state != "" {
			return s.finishDataOperation(run, state, report, "", false)
		}
		if err := s.uploadDataOperationFile(operationCtx, workerTransfers, run, version, output); err != nil {
			if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
				return nil
			}
			return s.finishDataOperation(run, "failed", report, "output_upload_failed", true)
		}
		uploadedBytes += output.declaration.SizeBytes
		progress := dataOperationProgress{Stage: "uploading", CompletedItems: index + 1, TotalItems: len(outputs), CompletedBytes: uploadedBytes, TotalBytes: report.OutputBytes, Checkpoint: output.declaration.RelativePath}
		if err := s.saveDataOperationProgress(run, progress, report, version.ID, outputPlan, pgtype.Text{}); err != nil {
			return err
		}
	}
	manifest, err := verifyDataOperationOutput(operationCtx, s.Queries, run, version.ID)
	if err != nil {
		if state, controlErr := s.finishForRequestedControl(run); controlErr == nil && state != "" {
			return nil
		}
		return s.finishDataOperation(run, "failed", report, "output_integrity", true)
	}
	run.OutputManifestDigest = pgtype.Text{String: manifest, Valid: true}
	return s.finishDataOperation(run, "succeeded", report, "", false)
}

func (s *DataOperationService) workerTransfers(run db.DataOperationRun) *AssetTransferService {
	transfers := *s.Transfers
	transfers.workerDataOperation = &run
	return &transfers
}

func (s *DataOperationService) startDataOperationLease(parent context.Context, run db.DataOperationRun) (context.Context, *dataOperationLease) {
	ctx, cancel := context.WithCancel(parent)
	lease := &dataOperationLease{queries: s.Queries, run: run, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(lease.done)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-lease.stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				requestCtx, requestCancel := context.WithTimeout(ctx, 5*time.Second)
				current, err := lease.queries.RenewDataOperationLease(requestCtx, db.RenewDataOperationLeaseParams{
					WorkspaceID: run.WorkspaceID, ID: run.ID, LeaseToken: run.LeaseToken,
					LeaseUntil: transferTime(time.Now().Add(dataOperationLeaseDuration)),
				})
				requestCancel()
				if err != nil || current.CancelRequested || current.PauseRequested {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, lease
}

func (l *dataOperationLease) stopAndWait() {
	close(l.stop)
	l.cancel()
	<-l.done
}

func (s *DataOperationService) requestedControlState(run db.DataOperationRun) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, err := s.Queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: run.WorkspaceID, ID: run.ID})
	if err != nil {
		return "", err
	}
	if current.LeaseToken != run.LeaseToken {
		return "", ErrDataOperationConflict
	}
	if current.CancelRequested {
		return "cancelled", nil
	}
	if current.PauseRequested {
		return "paused", nil
	}
	return "", nil
}

func (s *DataOperationService) finishForRequestedControl(run db.DataOperationRun) (string, error) {
	state, err := s.requestedControlState(run)
	if err != nil || state == "" {
		return state, err
	}
	err = s.finishDataOperation(run, state, dataOperationReport{}, "", false)
	return state, err
}

func (s *DataOperationService) finishDataOperation(run db.DataOperationRun, state string, report dataOperationReport, code string, retryable bool) error {
	progress := dataOperationProgress{Stage: state}
	progressRaw, _ := json.Marshal(progress)
	reportRaw, _ := json.Marshal(report)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	current, err := queries.FinishDataOperation(ctx, db.FinishDataOperationParams{
		WorkspaceID: run.WorkspaceID, ID: run.ID, LeaseToken: run.LeaseToken, Status: state,
		Progress: progressRaw, Report: reportRaw, OutputManifestDigest: run.OutputManifestDigest,
		ErrorCode: code, Retryable: retryable,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDataOperationConflict
	}
	if err != nil {
		return err
	}
	var supplement db.CreateDataOperationResultSupplementRow
	if current.Status == "succeeded" || current.Status == "failed" || current.Status == "cancelled" {
		content := fmt.Sprintf(
			"Data operation %s finished with status %s. Call multica_get_data_operation with operation_id %s to inspect its report and output before continuing.",
			current.ID.String(), current.Status, current.ID.String(),
		)
		supplement, err = queries.CreateDataOperationResultSupplement(ctx, db.CreateDataOperationResultSupplementParams{
			WorkspaceID: current.WorkspaceID, OperationID: current.ID, Content: content,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if supplement.RuntimeID.Valid && supplement.TaskID.Valid && s.NotifyTaskSupplementAvailable != nil {
		s.NotifyTaskSupplementAvailable(supplement.RuntimeID.String(), supplement.TaskID.String())
	}
	if current.Status == "succeeded" || current.Status == "cancelled" || (current.Status == "failed" && !current.Retryable) {
		if err := s.removeDataOperationCheckpoint(current); err != nil {
			return err
		}
	}
	return s.pruneDeletedWorkspaceDataOperation(current)
}

func (s *DataOperationService) saveDataOperationProgress(run db.DataOperationRun, progress dataOperationProgress, report dataOperationReport, version pgtype.UUID, plan []byte, manifest pgtype.Text) error {
	progressRaw, _ := json.Marshal(progress)
	reportRaw, _ := json.Marshal(report)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := s.Queries.SaveDataOperationProgress(ctx, db.SaveDataOperationProgressParams{
		WorkspaceID: run.WorkspaceID, ID: run.ID, LeaseToken: run.LeaseToken,
		Progress: progressRaw, Report: reportRaw, OutputVersionID: version,
		OutputPlan: plan, OutputManifestDigest: manifest,
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrDataOperationConflict
	}
	return nil
}

func decodeDataOperationFiles(raw []byte) ([]DataOperationFile, error) {
	var files []DataOperationFile
	if len(raw) == 0 || json.Unmarshal(raw, &files) != nil || len(files) == 0 || len(files) > maxDataOperationFiles {
		return nil, ErrDataOperationInvalid
	}
	for _, file := range files {
		if _, err := util.ParseUUID(file.ID); err != nil || file.RelativePath == "" || file.SizeBytes <= 0 || !assetSHA.MatchString(file.SHA256) {
			return nil, ErrDataOperationInvalid
		}
	}
	return files, nil
}

func (s *DataOperationService) verifyDataOperationSource(ctx context.Context, run db.DataOperationRun) error {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if _, err := queries.LockAssetTransferWorkspace(ctx, run.WorkspaceID); err != nil {
		return err
	}
	if err := verifyDataOperationSourceManifest(ctx, queries, run); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func verifyDataOperationSourceManifest(ctx context.Context, queries *db.Queries, run db.DataOperationRun) error {
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: run.WorkspaceID, ID: run.AssetID})
	if err != nil {
		return err
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, ID: run.SourceVersionID})
	if err != nil {
		return err
	}
	if asset.Kind != "dataset" || asset.ArchivedAt.Valid || version.VerificationStatus != "verified" ||
		!version.ManifestDigest.Valid || version.ManifestDigest.String != run.SourceManifestDigest {
		return ErrDataOperationConflict
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return err
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, VersionID: run.SourceVersionID, PageLimit: 1001})
	if err != nil {
		return err
	}
	if len(files) > maxDataOperationFiles {
		return ErrAssetQuota
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, VersionID: run.SourceVersionID})
	if err != nil {
		return err
	}
	digest, complete, err := assetManifest(asset.Kind, version.Metadata, files, receipts)
	if err != nil {
		return err
	}
	if !complete || digest != run.SourceManifestDigest {
		return ErrDataOperationConflict
	}
	return nil
}

func (s *DataOperationService) materializeDataOperationInputs(ctx context.Context, transfers *AssetTransferService, run db.DataOperationRun, files []DataOperationFile, dir string, onProgress dataOperationProgressCallback) (map[string]string, error) {
	paths := make(map[string]string, len(files))
	var completedBytes int64
	var totalBytes int64
	for _, file := range files {
		totalBytes += file.SizeBytes
	}
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fileID, err := util.ParseUUID(file.ID)
		if err != nil {
			return nil, ErrDataOperationInvalid
		}
		assetID, err := util.ParseUUID(run.AssetID.String())
		if err != nil {
			return nil, ErrDataOperationInvalid
		}
		versionID, err := util.ParseUUID(run.SourceVersionID.String())
		if err != nil {
			return nil, ErrDataOperationInvalid
		}
		grant, err := transfers.AuthorizeFile(ctx, run.WorkspaceID, assetID, versionID, fileID, run.CreatedBy)
		if err != nil {
			return nil, err
		}
		if grant.File.RelativePath != file.RelativePath || grant.Size != file.SizeBytes || grant.SHA256 != file.SHA256 {
			return nil, assetstore.ErrIntegrity
		}
		reader, err := transfers.OpenFile(ctx, grant, nil)
		if err != nil {
			return nil, err
		}
		output, err := os.CreateTemp(dir, "source-*")
		if err != nil {
			reader.Close()
			return nil, err
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(output, hasher), io.LimitReader(dataOperationContextReader{ctx: ctx, reader: reader}, file.SizeBytes+1))
		closeErr := output.Close()
		readerErr := reader.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if readerErr != nil {
			return nil, readerErr
		}
		if written != file.SizeBytes || hex.EncodeToString(hasher.Sum(nil)) != file.SHA256 {
			return nil, assetstore.ErrIntegrity
		}
		paths[file.ID] = output.Name()
		completedBytes += written
		if err := onProgress(dataOperationProgress{
			Stage: "materializing", CompletedItems: index + 1, TotalItems: len(files),
			CompletedBytes: completedBytes, TotalBytes: totalBytes, Checkpoint: file.RelativePath,
		}, dataOperationReport{}); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

type dataOperationContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r dataOperationContextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func inspectDataOperation(ctx context.Context, files []DataOperationFile, local map[string]string, deep bool, onProgress func(int, int64, dataOperationReport) error) (dataOperationReport, error) {
	report := dataOperationReport{Issues: []dataOperationIssue{}}
	duplicates := make(map[string][]string)
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		localPath := local[file.ID]
		input, err := os.Open(localPath)
		if err != nil {
			return report, err
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(hasher, dataOperationContextReader{ctx: ctx, reader: input})
		closeErr := input.Close()
		if copyErr != nil {
			return report, copyErr
		}
		if closeErr != nil {
			return report, closeErr
		}
		if written != file.SizeBytes || hex.EncodeToString(hasher.Sum(nil)) != file.SHA256 {
			return report, assetstore.ErrIntegrity
		}
		report.CheckedFiles++
		report.CheckedBytes += written
		duplicates[file.SHA256] = append(duplicates[file.SHA256], file.RelativePath)
		if deep && strings.HasPrefix(file.ContentType, "image/") {
			report.ImageFiles++
			imageFile, err := os.Open(localPath)
			if err != nil {
				return report, err
			}
			config, _, decodeErr := image.DecodeConfig(io.LimitReader(dataOperationContextReader{ctx: ctx, reader: imageFile}, maxExtractedFileBytes))
			imageFile.Close()
			if decodeErr == nil && (config.Width <= 0 || config.Height <= 0 || config.Width > 50000 || config.Height > 50000 || int64(config.Width)*int64(config.Height) > 100_000_000) {
				decodeErr = ErrDataOperationInvalid
			}
			if decodeErr == nil {
				imageFile, err = os.Open(localPath)
				if err != nil {
					return report, err
				}
				_, _, decodeErr = image.Decode(io.LimitReader(dataOperationContextReader{ctx: ctx, reader: imageFile}, maxExtractedFileBytes))
				imageFile.Close()
			}
			if decodeErr != nil {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				report.Issues = appendBoundedIssue(report.Issues, dataOperationIssue{FileID: file.ID, Path: file.RelativePath, Code: "image_decode_failed"})
			}
		}
		if err := onProgress(index+1, report.CheckedBytes, report); err != nil {
			return report, err
		}
	}
	for _, paths := range duplicates {
		if len(paths) > 1 && len(report.DuplicateGroups) < 100 {
			report.DuplicateGroups = append(report.DuplicateGroups, paths)
		}
	}
	sort.Slice(report.DuplicateGroups, func(i, j int) bool { return report.DuplicateGroups[i][0] < report.DuplicateGroups[j][0] })
	return report, nil
}

func appendBoundedIssue(issues []dataOperationIssue, issue dataOperationIssue) []dataOperationIssue {
	if len(issues) >= 1000 {
		return issues
	}
	return append(issues, issue)
}

func extractDataArchive(ctx context.Context, source DataOperationFile, archivePath, outputDir string, onProgress func(int, int, int64, int64, string, dataOperationReport) error) ([]localDataOperationOutput, dataOperationReport, error) {
	report := dataOperationReport{Issues: []dataOperationIssue{}}
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, report, ErrDataOperationInvalid
	}
	defer reader.Close()
	if len(reader.File) == 0 || len(reader.File) > maxExtractedFiles {
		return nil, report, ErrAssetQuota
	}
	type archiveEntry struct {
		file *zip.File
		name string
	}
	entries := make([]archiveEntry, 0, len(reader.File))
	seenPaths := make(map[string]struct{}, len(reader.File))
	seenFiles := make(map[string]struct{}, len(reader.File))
	var declaredTotal uint64
	for _, file := range reader.File {
		if err := ctx.Err(); err != nil {
			return nil, report, err
		}
		name, directory, err := normalizeArchivePath(file.Name)
		if err != nil {
			return nil, report, err
		}
		mode := file.Mode()
		if mode&os.ModeSymlink != 0 || (!directory && !mode.IsRegular()) {
			return nil, report, ErrDataOperationInvalid
		}
		canonical := strings.ToLower(name)
		if _, exists := seenPaths[canonical]; exists {
			return nil, report, ErrDataOperationInvalid
		}
		seenPaths[canonical] = struct{}{}
		if directory {
			continue
		}
		seenFiles[canonical] = struct{}{}
		if file.UncompressedSize64 > uint64(maxExtractedFileBytes) || file.UncompressedSize64 == 0 {
			return nil, report, ErrAssetQuota
		}
		declaredTotal += file.UncompressedSize64
		if declaredTotal > uint64(maxExtractedTotalBytes) || file.CompressedSize64 == 0 || file.UncompressedSize64/file.CompressedSize64 > maxArchiveExpansionRatio {
			return nil, report, ErrAssetQuota
		}
		entries = append(entries, archiveEntry{file: file, name: name})
	}
	if len(entries) == 0 {
		return nil, report, ErrDataOperationInvalid
	}
	for name := range seenFiles {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, collision := seenFiles[parent]; collision {
				return nil, report, ErrDataOperationInvalid
			}
		}
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return nil, report, err
	}
	defer root.Close()
	base := strings.TrimSuffix(path.Base(source.RelativePath), path.Ext(source.RelativePath))
	base = sanitizeArchiveBase(base)
	outputs := make([]localDataOperationOutput, 0, len(entries))
	var actualTotal int64
	for index, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, report, err
		}
		name := path.Join("unpacked", base, entry.name)
		if err := root.MkdirAll(path.Dir(name), 0700); err != nil {
			return nil, report, err
		}
		output, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, report, err
		}
		input, err := entry.file.Open()
		if err != nil {
			output.Close()
			return nil, report, ErrDataOperationInvalid
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(output, hasher), io.LimitReader(dataOperationContextReader{ctx: ctx, reader: input}, int64(entry.file.UncompressedSize64)+1))
		closeOutputErr := output.Close()
		closeInputErr := input.Close()
		if copyErr != nil {
			return nil, report, copyErr
		}
		if closeOutputErr != nil {
			return nil, report, closeOutputErr
		}
		if closeInputErr != nil || uint64(written) != entry.file.UncompressedSize64 {
			return nil, report, ErrDataOperationInvalid
		}
		actualTotal += written
		if actualTotal > maxExtractedTotalBytes {
			return nil, report, ErrAssetQuota
		}
		contentType := mime.TypeByExtension(path.Ext(name))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		outputs = append(outputs, localDataOperationOutput{
			declaration: dataOperationOutput{RelativePath: name, Role: "data", ContentType: contentType,
				SizeBytes: written, SHA256: hex.EncodeToString(hasher.Sum(nil))},
			localPath: filepath.Join(outputDir, filepath.FromSlash(name)),
		})
		report.OutputFiles = len(outputs)
		report.OutputBytes = actualTotal
		if err := onProgress(index+1, len(entries), actualTotal, int64(declaredTotal), name, report); err != nil {
			return nil, report, err
		}
	}
	sort.Slice(outputs, func(i, j int) bool { return outputs[i].declaration.RelativePath < outputs[j].declaration.RelativePath })
	report.OutputFiles = len(outputs)
	report.OutputBytes = actualTotal
	return outputs, report, nil
}

type localDataOperationOutput struct {
	declaration dataOperationOutput
	localPath   string
}

func normalizeArchivePath(name string) (string, bool, error) {
	if name == "" || strings.ContainsAny(name, "\\:\x00\r\n") || path.IsAbs(name) {
		return "", false, ErrDataOperationInvalid
	}
	directory := strings.HasSuffix(name, "/")
	trimmed := strings.TrimSuffix(name, "/")
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || cleaned != trimmed || !fs.ValidPath(cleaned) {
		return "", false, ErrDataOperationInvalid
	}
	return cleaned, directory, nil
}

func sanitizeArchiveBase(value string) string {
	var builder strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			builder.WriteRune(r)
		} else {
			builder.WriteByte('_')
		}
		if builder.Len() >= 80 {
			break
		}
	}
	if builder.Len() == 0 {
		return "archive"
	}
	return builder.String()
}

func dataOperationOptionsDigest(options []byte) string {
	digest := sha256.Sum256(options)
	return hex.EncodeToString(digest[:])
}

func (s *DataOperationService) restoreDataOperationCheckpoint(ctx context.Context, run db.DataOperationRun, outputDir string) ([]localDataOperationOutput, dataOperationReport, error) {
	var plan dataOperationOutputPlan
	if len(run.OutputPlan) == 0 || json.Unmarshal(run.OutputPlan, &plan) != nil ||
		plan.SourceManifestDigest != run.SourceManifestDigest || plan.Operation != run.Operation ||
		plan.StoreID != s.Transfers.Bytes.ID() ||
		plan.OptionsDigest != dataOperationOptionsDigest(run.Options) || plan.ProcessorVersion != dataOperationProcessorVersion ||
		!plan.Complete || len(plan.Files) == 0 || len(plan.Files) != len(plan.Staging) {
		return nil, dataOperationReport{}, nil
	}
	outputs := make([]localDataOperationOutput, 0, len(plan.Files))
	for index, declaration := range plan.Files {
		staged := plan.Staging[index]
		if staged.dataOperationOutput != declaration || staged.ObjectKey == "" {
			return nil, dataOperationReport{}, nil
		}
		reader, err := s.Transfers.Bytes.Open(ctx, staged.ObjectKey, nil)
		if err != nil {
			return nil, dataOperationReport{}, nil
		}
		localFile, err := os.CreateTemp(outputDir, "restored-output-*")
		if err != nil {
			reader.Close()
			return nil, dataOperationReport{}, err
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(localFile, hasher), io.LimitReader(dataOperationContextReader{ctx: ctx, reader: reader}, declaration.SizeBytes+1))
		closeFileErr := localFile.Close()
		closeReaderErr := reader.Close()
		if copyErr != nil || closeFileErr != nil || closeReaderErr != nil || written != declaration.SizeBytes || hex.EncodeToString(hasher.Sum(nil)) != declaration.SHA256 {
			_ = os.Remove(localFile.Name())
			return nil, dataOperationReport{}, nil
		}
		outputs = append(outputs, localDataOperationOutput{declaration: declaration, localPath: localFile.Name()})
	}
	var report dataOperationReport
	if json.Unmarshal(run.Report, &report) != nil {
		return nil, dataOperationReport{}, nil
	}
	return outputs, report, nil
}

func (s *DataOperationService) persistDataOperationCheckpoint(ctx context.Context, run db.DataOperationRun, outputs []localDataOperationOutput, report dataOperationReport) ([]byte, error) {
	plan := dataOperationOutputPlan{
		StoreID:              s.Transfers.Bytes.ID(),
		SourceManifestDigest: run.SourceManifestDigest,
		Operation:            run.Operation,
		OptionsDigest:        dataOperationOptionsDigest(run.Options),
		ProcessorVersion:     dataOperationProcessorVersion,
		Files:                make([]dataOperationOutput, 0, len(outputs)),
		Staging:              make([]dataOperationStagedOutput, 0, len(outputs)),
	}
	var checkpointedBytes int64
	var stagedKeys []string
	checkpointCommitted := false
	defer func() {
		if checkpointCommitted {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, key := range stagedKeys {
			s.cleanupDataOperationStaging(cleanupCtx, key)
		}
	}()
	for _, output := range outputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := "workspaces/" + run.WorkspaceID.String() + "/data-operation-staging/" + run.ID.String() + "/" + run.LeaseToken.String() + "/" + dataOperationOptionsDigest([]byte(output.declaration.RelativePath))
		if err := s.Queries.ScheduleDataOperationStagingCleanup(ctx, db.ScheduleDataOperationStagingCleanupParams{
			ID: dataOperationFileID(run.ID, "staging/"+key), WorkspaceID: run.WorkspaceID,
			StoreID: s.Transfers.Bytes.ID(), ObjectKey: key,
		}); err != nil {
			return nil, err
		}
		staged, err := s.storeDataOperationOutput(ctx, key, output)
		if err != nil {
			return nil, err
		}
		stagedKeys = append(stagedKeys, staged)
		plan.Files = append(plan.Files, output.declaration)
		plan.Staging = append(plan.Staging, dataOperationStagedOutput{dataOperationOutput: output.declaration, ObjectKey: staged})
		checkpointedBytes += output.declaration.SizeBytes
		progress := dataOperationProgress{
			Stage: "checkpointing", CompletedItems: len(plan.Files), TotalItems: len(outputs),
			CompletedBytes: checkpointedBytes, TotalBytes: report.OutputBytes, Checkpoint: output.declaration.RelativePath,
		}
		planRaw, err := json.Marshal(plan)
		if err != nil {
			return nil, err
		}
		if err := s.saveDataOperationProgress(run, progress, report, run.OutputVersionID, planRaw, run.OutputManifestDigest); err != nil {
			return nil, err
		}
	}
	plan.Complete = true
	planRaw, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	if err := s.saveDataOperationProgress(run, dataOperationProgress{
		Stage: "checkpointed", CompletedItems: len(outputs), TotalItems: len(outputs),
		CompletedBytes: report.OutputBytes, TotalBytes: report.OutputBytes,
	}, report, run.OutputVersionID, planRaw, run.OutputManifestDigest); err != nil {
		return nil, err
	}
	var previousPlan dataOperationOutputPlan
	if json.Unmarshal(run.OutputPlan, &previousPlan) == nil {
		currentKeys := make(map[string]struct{}, len(plan.Staging))
		for _, staged := range plan.Staging {
			currentKeys[staged.ObjectKey] = struct{}{}
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, staged := range previousPlan.Staging {
			if staged.ObjectKey == "" {
				continue
			}
			if _, retained := currentKeys[staged.ObjectKey]; !retained {
				s.cleanupDataOperationStaging(cleanupCtx, staged.ObjectKey)
			}
		}
	}
	checkpointCommitted = true
	return planRaw, nil
}

func (s *DataOperationService) storeDataOperationOutput(ctx context.Context, key string, output localDataOperationOutput) (string, error) {
	upload, err := s.Transfers.Bytes.ResumeOrStart(ctx, key)
	if err != nil {
		return "", err
	}
	file, err := os.Open(output.localPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	const partSize int64 = 64 << 20
	partCount := int32((output.declaration.SizeBytes + partSize - 1) / partSize)
	parts := make([]assetstore.Part, 0, partCount)
	for number := int32(1); number <= partCount; number++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		offset := int64(number-1) * partSize
		size := min(partSize, output.declaration.SizeBytes-offset)
		hasher := sha256.New()
		if _, err := io.Copy(hasher, io.NewSectionReader(file, offset, size)); err != nil {
			return "", err
		}
		digest := hex.EncodeToString(hasher.Sum(nil))
		part, err := s.Transfers.Bytes.PutPart(ctx, upload, number, assetstore.ObjectSpec{Size: size, SHA256: digest}, io.NewSectionReader(file, offset, size))
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	if _, err := s.Transfers.Bytes.Seal(ctx, upload, parts, assetstore.ObjectSpec{Size: output.declaration.SizeBytes, SHA256: output.declaration.SHA256}); err != nil {
		return "", err
	}
	return key, nil
}

func (s *DataOperationService) cleanupDataOperationStaging(ctx context.Context, key string) {
	_ = s.Transfers.Bytes.AbortStaging(ctx, key)
	_ = s.Transfers.Bytes.Delete(ctx, key)
}

func (s *DataOperationService) removeDataOperationCheckpoint(run db.DataOperationRun) error {
	var plan dataOperationOutputPlan
	if json.Unmarshal(run.OutputPlan, &plan) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, staged := range plan.Staging {
		if staged.ObjectKey == "" {
			continue
		}
		s.cleanupDataOperationStaging(ctx, staged.ObjectKey)
	}
	return nil
}

func (s *DataOperationService) prepareDataOperationOutput(ctx context.Context, run db.DataOperationRun, outputs []localDataOperationOutput) (db.AssetVersion, []byte, error) {
	versionID := dataOperationVersionID(run.ID)
	plan := make([]dataOperationOutput, 0, len(outputs))
	files := make([]AssetFileInput, 0, len(outputs))
	for _, output := range outputs {
		plan = append(plan, output.declaration)
		size := output.declaration.SizeBytes
		files = append(files, AssetFileInput{RelativePath: output.declaration.RelativePath,
			Role: output.declaration.Role, SizeBytes: &size, SHA256: output.declaration.SHA256,
			ContentType: output.declaration.ContentType})
	}
	var priorPlan dataOperationOutputPlan
	_ = json.Unmarshal(run.OutputPlan, &priorPlan)
	planRaw, err := json.Marshal(dataOperationOutputPlan{
		SourceManifestDigest: run.SourceManifestDigest,
		StoreID:              s.Transfers.Bytes.ID(),
		Operation:            run.Operation,
		OptionsDigest:        dataOperationOptionsDigest(run.Options),
		ProcessorVersion:     dataOperationProcessorVersion,
		Complete:             len(priorPlan.Staging) == len(plan) && len(plan) > 0,
		Files:                plan,
		Staging:              priorPlan.Staging,
	})
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	var version db.AssetVersion
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return version, nil, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if _, err := queries.LockAssetTransferWorkspace(ctx, run.WorkspaceID); err != nil {
		return version, nil, err
	}
	currentRun, err := queries.LockDataOperation(ctx, db.LockDataOperationParams{WorkspaceID: run.WorkspaceID, ID: run.ID})
	if err != nil || currentRun.LeaseToken != run.LeaseToken || currentRun.Status != "running" || currentRun.CancelRequested || currentRun.PauseRequested {
		return version, nil, ErrDataOperationConflict
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: run.WorkspaceID, ID: run.AssetID})
	if err != nil {
		return version, nil, err
	}
	if asset.Kind != "dataset" || asset.ArchivedAt.Valid {
		return version, nil, ErrDataOperationConflict
	}
	linked, err := queries.AttachDataOperationOutputVersion(ctx, db.AttachDataOperationOutputVersionParams{
		WorkspaceID: run.WorkspaceID, ID: run.ID, LeaseToken: run.LeaseToken, OutputVersionID: versionID,
	})
	if err != nil {
		return version, nil, err
	}
	if linked != 1 {
		return version, nil, ErrDataOperationConflict
	}
	if existing, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, ID: versionID}); err == nil {
		version = existing
		if version.PublicationStatus != "draft" || version.Revision != 1 {
			return version, nil, ErrDataOperationConflict
		}
		filesInDB, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, VersionID: versionID, PageLimit: 1001})
		if err != nil || len(filesInDB) != len(files) {
			return version, nil, ErrDataOperationConflict
		}
		for index, file := range filesInDB {
			if file.RelativePath != files[index].RelativePath || !file.SizeBytes.Valid || file.SizeBytes.Int64 != *files[index].SizeBytes || !file.Sha256.Valid || file.Sha256.String != files[index].SHA256 {
				return version, nil, ErrDataOperationConflict
			}
		}
		return version, planRaw, tx.Commit(ctx)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return version, nil, err
	}
	version, err = registerDataOperationOutput(ctx, queries, run, files)
	if err != nil {
		return version, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return version, nil, err
	}
	return version, planRaw, nil
}

func registerDataOperationOutput(ctx context.Context, queries *db.Queries, run db.DataOperationRun, files []AssetFileInput) (db.AssetVersion, error) {
	_, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, ID: run.SourceVersionID})
	if err != nil {
		return db.AssetVersion{}, err
	}
	metadata, _ := json.Marshal(AssetMetadata{Format: "derived"})
	version, err := queries.CreateAssetVersion(ctx, db.CreateAssetVersionParams{
		ID: dataOperationVersionID(run.ID), WorkspaceID: run.WorkspaceID, AssetID: run.AssetID,
		Label: "operation-" + run.ID.String(), Metadata: metadata,
		SourceSummary: "Data operation " + run.Operation + " from " + run.SourceVersionID.String(),
		CreatedBy:     run.CreatedBy,
	})
	if err != nil {
		return db.AssetVersion{}, assetWriteError(err)
	}
	for _, file := range files {
		if err := queries.CreateAssetFile(ctx, db.CreateAssetFileParams{
			ID: dataOperationFileID(run.ID, file.RelativePath), WorkspaceID: run.WorkspaceID,
			AssetID: run.AssetID, VersionID: version.ID, RelativePath: file.RelativePath,
			Role: file.Role, SizeBytes: pgtype.Int8{Int64: *file.SizeBytes, Valid: true},
			Sha256: pgtype.Text{String: file.SHA256, Valid: true}, ContentType: file.ContentType,
		}); err != nil {
			return db.AssetVersion{}, err
		}
	}
	if err := queries.CreateAssetRelation(ctx, db.CreateAssetRelationParams{
		ID: dataOperationFileID(run.ID, "relation"), WorkspaceID: run.WorkspaceID,
		AssetID: run.AssetID, VersionID: version.ID, SourceVersionID: run.SourceVersionID,
		Kind: "derived_from",
	}); err != nil {
		return db.AssetVersion{}, err
	}
	if err := (&AssetService{}).audit(ctx, queries, run.WorkspaceID, run.AssetID, version.ID, run.CreatedBy, "data_operation_output_registered", version.Revision); err != nil {
		return db.AssetVersion{}, err
	}
	if err := queries.TouchAsset(ctx, db.TouchAssetParams{WorkspaceID: run.WorkspaceID, ID: run.AssetID}); err != nil {
		return db.AssetVersion{}, err
	}
	return version, nil
}

func dataOperationVersionID(run pgtype.UUID) pgtype.UUID {
	id := uuid.NewSHA1(uuid.UUID(run.Bytes), []byte("output-version"))
	return pgtype.UUID{Bytes: id, Valid: true}
}

func dataOperationFileID(run pgtype.UUID, name string) pgtype.UUID {
	id := uuid.NewSHA1(uuid.UUID(run.Bytes), []byte(name))
	return pgtype.UUID{Bytes: id, Valid: true}
}

func (s *DataOperationService) uploadDataOperationFile(ctx context.Context, transfers *AssetTransferService, run db.DataOperationRun, version db.AssetVersion, output localDataOperationOutput) error {
	fileID := dataOperationFileID(run.ID, output.declaration.RelativePath)
	clientToken := dataOperationFileID(run.ID, "upload/"+output.declaration.RelativePath)
	state, err := transfers.Reserve(ctx, run.WorkspaceID, run.AssetID, version.ID, run.CreatedBy, AssetUploadInput{
		ClientToken: clientToken.String(), FileID: fileID.String(), Revision: version.Revision,
	})
	if err != nil || state.State == "complete" {
		return err
	}
	state, err = transfers.Initialize(ctx, run.WorkspaceID, state.ID, run.CreatedBy)
	if err != nil {
		return err
	}
	file, err := os.Open(output.localPath)
	if err != nil {
		return err
	}
	defer file.Close()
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
		if _, err := io.Copy(hasher, io.NewSectionReader(file, offset, partSize)); err != nil {
			return err
		}
		digest := hex.EncodeToString(hasher.Sum(nil))
		if err := transfers.PutPart(ctx, run.WorkspaceID, state.ID, run.CreatedBy, part,
			assetstore.ObjectSpec{Size: partSize, SHA256: digest}, io.NewSectionReader(file, offset, partSize)); err != nil {
			return err
		}
	}
	_, err = transfers.Complete(ctx, run.WorkspaceID, state.ID, run.CreatedBy)
	return err
}

func verifyDataOperationOutput(ctx context.Context, queries *db.Queries, run db.DataOperationRun, versionID pgtype.UUID) (string, error) {
	current, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, ID: versionID})
	if err != nil {
		return "", err
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, VersionID: versionID, PageLimit: 1001})
	if err != nil {
		return "", err
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: run.WorkspaceID, AssetID: run.AssetID, VersionID: versionID})
	if err != nil {
		return "", err
	}
	digest, complete, err := assetManifest("dataset", current.Metadata, files, receipts)
	if err != nil {
		return "", err
	}
	if !complete || len(files) == 0 || len(files) != len(receipts) {
		return "", ErrDataOperationConflict
	}
	if current.VerificationStatus != "verified" || !current.ManifestDigest.Valid || current.ManifestDigest.String != digest {
		return "", ErrDataOperationConflict
	}
	return digest, nil
}

func (s *DataOperationService) pruneDeletedWorkspaceDataOperation(run db.DataOperationRun) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.Queries.PruneDeletedWorkspaceDataOperation(ctx, db.PruneDeletedWorkspaceDataOperationParams{
		WorkspaceID: run.WorkspaceID, ID: run.ID,
	})
	return err
}
