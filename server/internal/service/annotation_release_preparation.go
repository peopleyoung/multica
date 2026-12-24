package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const (
	annotationReleasePreparationLease       = 2 * time.Minute
	annotationReleasePreparationTimeout     = 2 * time.Hour
	annotationReleasePreparationMaxAttempts = 5
)

type AnnotationReleasePreparationView struct {
	ID           string                      `json:"id"`
	TaskID       string                      `json:"task_id"`
	TaskRevision int64                       `json:"task_revision"`
	Status       string                      `json:"status"`
	Progress     json.RawMessage             `json:"progress"`
	ErrorCode    string                      `json:"error_code"`
	Candidate    *AnnotationReleaseCandidate `json:"candidate,omitempty"`
}

type annotationReleaseProgressKey struct{}

type annotationReleaseProgress struct {
	Stage          string `json:"stage"`
	CompletedItems int    `json:"completed_items"`
	TotalItems     int    `json:"total_items"`
	Checkpoint     string `json:"checkpoint,omitempty"`
}

func withAnnotationReleaseProgress(ctx context.Context, callback func(annotationReleaseProgress) error) context.Context {
	return context.WithValue(ctx, annotationReleaseProgressKey{}, callback)
}

func reportAnnotationReleaseProgress(ctx context.Context, progress annotationReleaseProgress) error {
	callback, ok := ctx.Value(annotationReleaseProgressKey{}).(func(annotationReleaseProgress) error)
	if !ok {
		return nil
	}
	return callback(progress)
}

func (s *AnnotationTaskService) EnqueueReleasePreparation(ctx context.Context, input AnnotationReleasePrepareInput) (AnnotationReleasePreparationView, error) {
	input.RetryKey = strings.TrimSpace(input.RetryKey)
	if !input.WorkspaceID.Valid || !input.TaskID.Valid || !input.ActorID.Valid || input.ExpectedRevision < 1 || !input.Origin.valid() {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskInvalid
	}
	if input.RetryKey != "" && len(input.RetryKey) > 200 {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskInvalid
	}
	if s.Transfers == nil {
		return AnnotationReleasePreparationView{}, ErrAssetStorageDisabled
	}
	prior, priorErr := s.Queries.GetLatestAnnotationReleasePreparationForTask(ctx, db.GetLatestAnnotationReleasePreparationForTaskParams{
		WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
	})
	if input.RetryKey != "" && priorErr == nil && prior.AnnotationTaskRevision == input.ExpectedRevision {
		retryID := annotationDeterministicID(input.TaskID, "release-preparation/retry/"+
			strconv.FormatInt(input.ExpectedRevision, 10)+"/"+prior.AnnotationSnapshotDigest+"/"+input.RetryKey)
		if existing, retryErr := s.Queries.GetAnnotationReleasePreparation(ctx, db.GetAnnotationReleasePreparationParams{
			WorkspaceID: input.WorkspaceID, ID: retryID,
		}); retryErr == nil {
			return s.releasePreparationView(ctx, existing)
		} else if !errors.Is(retryErr, pgx.ErrNoRows) {
			return AnnotationReleasePreparationView{}, retryErr
		}
	}
	if input.RetryKey == "" && priorErr == nil && prior.AnnotationTaskRevision == input.ExpectedRevision {
		if prior.Status != "succeeded" {
			return s.releasePreparationView(ctx, prior)
		}
		candidate, candidateErr := s.Queries.GetDatasetReleaseCandidate(ctx, db.GetDatasetReleaseCandidateParams{
			WorkspaceID: input.WorkspaceID, ID: prior.CandidateID,
		})
		if candidateErr != nil {
			return AnnotationReleasePreparationView{}, candidateErr
		}
		if candidate.Status == "pending_review" || candidate.Status == "approved" || candidate.Status == "published" {
			return s.releasePreparationView(ctx, prior)
		}
	}
	if priorErr != nil && !errors.Is(priorErr, pgx.ErrNoRows) {
		return AnnotationReleasePreparationView{}, priorErr
	}
	validated, err := s.Validate(ctx, input.WorkspaceID, input.TaskID, input.ActorID)
	if err != nil || !validated.Passed {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskConflict
	}
	task, report, items, err := s.releaseSnapshot(ctx, input.WorkspaceID, input.TaskID, input.ExpectedRevision)
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	snapshotDigest, err := annotationSnapshotDigest(task, items)
	if err != nil || snapshotDigest != report.SnapshotDigest || !report.ID.Valid {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskConflict
	}
	if input.RetryKey != "" {
		return s.enqueueReleasePreparationRetry(ctx, input, task, report, snapshotDigest)
	}
	preparationID := annotationDeterministicID(task.ID,
		"release-preparation/"+strconv.FormatInt(input.ExpectedRevision, 10)+"/"+snapshotDigest)
	preparation, err := s.Queries.CreateAnnotationReleasePreparation(ctx, db.CreateAnnotationReleasePreparationParams{
		ID: preparationID, WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
		AnnotationTaskRevision: input.ExpectedRevision, CreatedBy: input.ActorID,
		OriginAgentTaskID: input.Origin.AgentTaskID, OriginCapabilitySnapshotID: input.Origin.CapabilitySnapshotID,
		SourceManifestDigest: task.SourceManifestDigest, AnnotationSnapshotDigest: snapshotDigest,
		ValidationReportID: report.ID,
	})
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	return s.releasePreparationView(ctx, preparation)
}

func (s *AnnotationTaskService) enqueueReleasePreparationRetry(
	ctx context.Context,
	input AnnotationReleasePrepareInput,
	task db.AnnotationTask,
	report db.AnnotationValidationReport,
	snapshotDigest string,
) (AnnotationReleasePreparationView, error) {
	preparationID := annotationDeterministicID(task.ID, "release-preparation/retry/"+
		strconv.FormatInt(input.ExpectedRevision, 10)+"/"+snapshotDigest+"/"+input.RetryKey)
	if existing, err := s.Queries.GetAnnotationReleasePreparation(ctx, db.GetAnnotationReleasePreparationParams{
		WorkspaceID: input.WorkspaceID, ID: preparationID,
	}); err == nil {
		return s.releasePreparationView(ctx, existing)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return AnnotationReleasePreparationView{}, err
	}

	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	lockedTask, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{
		WorkspaceID: input.WorkspaceID, ID: input.TaskID,
	})
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	if lockedTask.Revision != input.ExpectedRevision || lockedTask.Status != "submitted" {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskConflict
	}
	if existing, err := queries.GetAnnotationReleasePreparation(ctx, db.GetAnnotationReleasePreparationParams{
		WorkspaceID: input.WorkspaceID, ID: preparationID,
	}); err == nil {
		if err := tx.Commit(ctx); err != nil {
			return AnnotationReleasePreparationView{}, err
		}
		return s.releasePreparationView(ctx, existing)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return AnnotationReleasePreparationView{}, err
	}
	prior, err := queries.GetLatestAnnotationReleasePreparationForTask(ctx, db.GetLatestAnnotationReleasePreparationForTaskParams{
		WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
	})
	if err != nil || prior.Status != "failed" || prior.AnnotationTaskRevision != input.ExpectedRevision {
		return AnnotationReleasePreparationView{}, ErrAnnotationTaskConflict
	}
	preparation, err := queries.CreateAnnotationReleasePreparation(ctx, db.CreateAnnotationReleasePreparationParams{
		ID: preparationID, WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
		AnnotationTaskRevision: input.ExpectedRevision, CreatedBy: input.ActorID,
		OriginAgentTaskID: input.Origin.AgentTaskID, OriginCapabilitySnapshotID: input.Origin.CapabilitySnapshotID,
		SourceManifestDigest: task.SourceManifestDigest, AnnotationSnapshotDigest: snapshotDigest,
		ValidationReportID: report.ID,
	})
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	return s.releasePreparationView(ctx, preparation)
}

func (s *AnnotationTaskService) ReleasePreparation(ctx context.Context, workspaceID, preparationID pgtype.UUID) (AnnotationReleasePreparationView, error) {
	preparation, err := s.Queries.GetAnnotationReleasePreparation(ctx, db.GetAnnotationReleasePreparationParams{
		WorkspaceID: workspaceID, ID: preparationID,
	})
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	return s.releasePreparationView(ctx, preparation)
}

func (s *AnnotationTaskService) ReleasePreparationForTask(ctx context.Context, workspaceID, taskID pgtype.UUID) (AnnotationReleasePreparationView, error) {
	preparation, err := s.Queries.GetLatestAnnotationReleasePreparationForTask(ctx, db.GetLatestAnnotationReleasePreparationForTaskParams{
		WorkspaceID: workspaceID, AnnotationTaskID: taskID,
	})
	if err != nil {
		return AnnotationReleasePreparationView{}, err
	}
	return s.releasePreparationView(ctx, preparation)
}

func (s *AnnotationTaskService) releasePreparationView(ctx context.Context, preparation db.AnnotationReleasePreparation) (AnnotationReleasePreparationView, error) {
	view := AnnotationReleasePreparationView{
		ID: preparation.ID.String(), TaskID: preparation.AnnotationTaskID.String(),
		TaskRevision: preparation.AnnotationTaskRevision, Status: preparation.Status,
		Progress: json.RawMessage(preparation.Progress), ErrorCode: preparation.ErrorCode,
	}
	if preparation.Status == "succeeded" && preparation.CandidateID.Valid {
		row, err := s.Queries.GetDatasetReleaseCandidate(ctx, db.GetDatasetReleaseCandidateParams{
			WorkspaceID: preparation.WorkspaceID, ID: preparation.CandidateID,
		})
		if err != nil {
			return AnnotationReleasePreparationView{}, err
		}
		version, err := s.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
			WorkspaceID: preparation.WorkspaceID, AssetID: row.AssetID, ID: row.AssetVersionID,
		})
		if err != nil {
			return AnnotationReleasePreparationView{}, err
		}
		candidate := AnnotationReleaseCandidate{Candidate: row, Version: version}
		view.Candidate = &candidate
	}
	return view, nil
}

func (s *AnnotationTaskService) TickReleasePreparation(ctx context.Context) (int, error) {
	if s.Transfers == nil {
		return 0, ErrAssetStorageDisabled
	}
	capacity := s.WorkerCapacity
	if capacity == nil {
		capacity = &DatasetWorkerCapacity{TxStarter: s.TxStarter, Queries: s.Queries}
	}
	tx, queries, available, err := capacity.BeginClaim(ctx)
	if err != nil {
		return 0, err
	}
	if !available {
		return 0, nil
	}
	preparation, err := queries.ClaimAnnotationReleasePreparation(ctx, db.ClaimAnnotationReleasePreparationParams{
		LeaseToken: dbid.NewV7(), LeaseUntil: transferTime(time.Now().Add(annotationReleasePreparationLease)),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		return 0, nil
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, annotationReleasePreparationTimeout)
	defer timeoutCancel()
	workerCtx, cancelWorker := context.WithCancel(timeoutCtx)
	defer cancelWorker()
	stopHeartbeat, heartbeatDone := s.renewReleasePreparationLease(workerCtx, preparation, cancelWorker)
	defer func() {
		close(stopHeartbeat)
		<-heartbeatDone
	}()
	progressCtx := withAnnotationReleaseProgress(workerCtx, func(progress annotationReleaseProgress) error {
		raw, marshalErr := json.Marshal(progress)
		if marshalErr != nil {
			return marshalErr
		}
		rows, saveErr := s.Queries.SaveAnnotationReleasePreparationProgress(workerCtx, db.SaveAnnotationReleasePreparationProgressParams{
			WorkspaceID: preparation.WorkspaceID, ID: preparation.ID,
			LeaseToken: preparation.LeaseToken, Progress: raw,
		})
		if saveErr != nil {
			return saveErr
		}
		if rows != 1 {
			return ErrAnnotationTaskConflict
		}
		return nil
	})
	input := AnnotationReleasePrepareInput{
		WorkspaceID: preparation.WorkspaceID, TaskID: preparation.AnnotationTaskID,
		ActorID: preparation.CreatedBy, ExpectedRevision: preparation.AnnotationTaskRevision,
		Origin:      DatasetToolOrigin{AgentTaskID: preparation.OriginAgentTaskID, CapabilitySnapshotID: preparation.OriginCapabilitySnapshotID},
		Preparation: &preparation,
	}
	candidate, err := s.prepareReleaseWithProgress(progressCtx, preparation, input)
	if err != nil {
		if isRetryableReleasePreparationError(err) && preparation.Attempts < annotationReleasePreparationMaxAttempts {
			slog.Warn("annotation release preparation will retry", "preparation_id", preparation.ID.String(), "error", err)
			rows, retryErr := s.Queries.RetryAnnotationReleasePreparation(ctx, db.RetryAnnotationReleasePreparationParams{
				WorkspaceID: preparation.WorkspaceID, ID: preparation.ID, LeaseToken: preparation.LeaseToken,
				ErrorCode: "preparation_retryable", MaxAttempts: annotationReleasePreparationMaxAttempts,
			})
			if retryErr != nil {
				return 1, retryErr
			}
			if rows != 1 {
				return 1, ErrAnnotationTaskConflict
			}
			return 1, nil
		}
		code := "preparation_failed"
		if errors.Is(err, ErrAnnotationTaskConflict) || errors.Is(err, ErrAnnotationTaskSourceChanged) || errors.Is(err, ErrAssetQuota) {
			code = "snapshot_or_quota_rejected"
		}
		slog.Error("annotation release preparation failed", "preparation_id", preparation.ID.String(), "error", err)
		_, finishErr := s.Queries.FinishAnnotationReleasePreparation(ctx, db.FinishAnnotationReleasePreparationParams{
			WorkspaceID: preparation.WorkspaceID, ID: preparation.ID, LeaseToken: preparation.LeaseToken,
			Status: "failed", ErrorCode: code,
		})
		return 1, finishErr
	}
	_, err = s.Queries.FinishAnnotationReleasePreparation(ctx, db.FinishAnnotationReleasePreparationParams{
		WorkspaceID: preparation.WorkspaceID, ID: preparation.ID, LeaseToken: preparation.LeaseToken,
		Status: "succeeded", CandidateID: candidate.Candidate.ID,
	})
	return 1, err
}

func (s *AnnotationTaskService) prepareReleaseWithProgress(ctx context.Context, preparation db.AnnotationReleasePreparation, input AnnotationReleasePrepareInput) (AnnotationReleaseCandidate, error) {
	// The progress callback is carried in the worker context and consumed while
	// the archive streams its verified source images.
	transfers := *s.Transfers
	transfers.workerAnnotationRelease = &annotationReleaseWorkerScope{Preparation: preparation}
	worker := *s
	worker.Transfers = &transfers
	return worker.PrepareRelease(ctx, input)
}

func (s *AnnotationTaskService) renewReleasePreparationLease(ctx context.Context, preparation db.AnnotationReleasePreparation, cancelWorker context.CancelFunc) (chan struct{}, chan struct{}) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				rows, err := s.Queries.RenewAnnotationReleasePreparationLease(renewCtx, db.RenewAnnotationReleasePreparationLeaseParams{
					WorkspaceID: preparation.WorkspaceID, ID: preparation.ID, LeaseToken: preparation.LeaseToken,
					LeaseUntil: transferTime(time.Now().Add(annotationReleasePreparationLease)),
				})
				cancel()
				if err != nil || rows != 1 {
					cancelWorker()
					return
				}
			}
		}
	}()
	return stop, done
}

func isRetryableReleasePreparationError(err error) bool {
	return !errors.Is(err, ErrAnnotationTaskInvalid) && !errors.Is(err, ErrAnnotationTaskConflict) &&
		!errors.Is(err, ErrAnnotationTaskForbidden) && !errors.Is(err, ErrAnnotationTaskSourceChanged) &&
		!errors.Is(err, ErrAssetQuota) && !errors.Is(err, ErrAssetInvalid) && err != nil
}
