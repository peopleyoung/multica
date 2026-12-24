package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var (
	ErrAnnotationTaskInvalid       = errors.New("invalid annotation task input")
	ErrAnnotationTaskConflict      = errors.New("annotation task changed; refresh before retrying")
	ErrAnnotationTaskForbidden     = errors.New("annotation task access denied")
	ErrAnnotationTaskSourceChanged = errors.New("annotation task source changed and the task was marked failed")
)

const maxAnnotationTaskItems = 10000

var annotationColorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

type AnnotationLabel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

type AnnotationLabelSchema struct {
	Labels []AnnotationLabel `json:"labels"`
}

type AnnotationTaskCreate struct {
	WorkspaceID    pgtype.UUID
	ActorID        pgtype.UUID
	AssetID        pgtype.UUID
	VersionID      pgtype.UUID
	FileIDs        []pgtype.UUID
	LabelSchema    AnnotationLabelSchema
	Instructions   string
	AssigneeID     pgtype.UUID
	IdempotencyKey string
	Origin         DatasetToolOrigin
}

type AnnotationTaskCounts struct {
	Total     int64 `json:"total"`
	Submitted int64 `json:"submitted"`
	Claimed   int64 `json:"claimed"`
	Failed    int64 `json:"failed"`
}

type AnnotationTaskProgress struct {
	Task   db.AnnotationTask    `json:"task"`
	Counts AnnotationTaskCounts `json:"counts"`
}

type AnnotationTaskItemDetail struct {
	Item       db.AnnotationTaskItem    `json:"item"`
	Submission *db.AnnotationSubmission `json:"submission,omitempty"`
}

type AnnotationValidationIssue struct {
	ItemID string `json:"item_id,omitempty"`
	Code   string `json:"code"`
}

type AnnotationValidationReport struct {
	ID                   string                      `json:"id"`
	TaskID               string                      `json:"task_id"`
	SourceManifestDigest string                      `json:"source_manifest_digest"`
	SnapshotDigest       string                      `json:"snapshot_digest"`
	Passed               bool                        `json:"passed"`
	TotalItems           int                         `json:"total_items"`
	SubmittedItems       int                         `json:"submitted_items"`
	Issues               []AnnotationValidationIssue `json:"issues"`
	CreatedBy            string                      `json:"created_by"`
	CreatedAt            string                      `json:"created_at"`
}

type AnnotationReviewItem struct {
	ItemID             string `json:"item_id"`
	RelativePath       string `json:"relative_path"`
	Ordinal            int64  `json:"ordinal"`
	SubmissionRevision int64  `json:"submission_revision"`
	SubmissionID       string `json:"submission_id"`
	ContentDigest      string `json:"content_digest"`
}

type AnnotationChangeRequestItem struct {
	ItemID             string `json:"item_id"`
	SubmissionID       string `json:"submission_id"`
	SubmissionRevision int64  `json:"submission_revision"`
	ContentDigest      string `json:"content_digest"`
}

type AnnotationTaskChangeRequest struct {
	ID             string                        `json:"id"`
	TaskID         string                        `json:"task_id"`
	Revision       int64                         `json:"revision"`
	SnapshotDigest string                        `json:"snapshot_digest"`
	Reason         string                        `json:"reason"`
	Items          []AnnotationChangeRequestItem `json:"items"`
	RequestedBy    string                        `json:"requested_by"`
	CreatedAt      string                        `json:"created_at"`
}

type AnnotationChangeRequestInput struct {
	WorkspaceID      pgtype.UUID
	TaskID           pgtype.UUID
	ActorID          pgtype.UUID
	ExpectedRevision int64
	Reason           string
	Items            []AnnotationChangeRequestSelection
}

type AnnotationChangeRequestSelection struct {
	ItemID             pgtype.UUID
	SubmissionRevision int64
}

type annotationValidationSnapshotItem struct {
	ItemID                   string          `json:"item_id"`
	AssetFileID              string          `json:"asset_file_id"`
	RelativePath             string          `json:"relative_path"`
	ContentSHA256            string          `json:"content_sha256"`
	ContentType              string          `json:"content_type"`
	Ordinal                  int64           `json:"ordinal"`
	ItemStatus               string          `json:"item_status"`
	SubmissionRevision       int64           `json:"submission_revision"`
	SubmissionID             *string         `json:"submission_id"`
	SubmissionRevisionActual *int64          `json:"submission_revision_actual"`
	SubmittedBy              *string         `json:"submitted_by"`
	Annotations              json.RawMessage `json:"annotations"`
	ContentDigest            *string         `json:"content_digest"`
}

type annotationValidationSnapshotDigest struct {
	SourceManifestDigest string                           `json:"source_manifest_digest"`
	LabelSchemaDigest    string                           `json:"label_schema_digest"`
	Items                []annotationValidationDigestItem `json:"items"`
}

type annotationValidationDigestItem struct {
	ItemID                 string `json:"item_id"`
	AssetFileID            string `json:"asset_file_id"`
	RelativePath           string `json:"relative_path"`
	ContentSHA256          string `json:"content_sha256"`
	Ordinal                int64  `json:"ordinal"`
	ItemStatus             string `json:"item_status"`
	ItemSubmissionRevision int64  `json:"item_submission_revision"`
	SubmissionID           string `json:"submission_id"`
	SubmissionRevision     int64  `json:"submission_revision"`
	ContentDigest          string `json:"content_digest"`
}

type AnnotationPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type AnnotationShape struct {
	ID      string            `json:"id"`
	LabelID string            `json:"labelId"`
	Type    string            `json:"type"`
	Points  []AnnotationPoint `json:"points"`
}

type annotationTaskDigestInput struct {
	AssetID      string            `json:"asset_id"`
	VersionID    string            `json:"version_id"`
	FileIDs      []string          `json:"file_ids"`
	Labels       []AnnotationLabel `json:"labels"`
	Instructions string            `json:"instructions"`
	AssigneeID   string            `json:"assignee_id"`
}

type AnnotationTaskService struct {
	Queries        *db.Queries
	TxStarter      TxStarter
	Transfers      *AssetTransferService
	WorkerCapacity *DatasetWorkerCapacity
}

func normalizeAnnotationLabels(schema AnnotationLabelSchema) (AnnotationLabelSchema, []byte, error) {
	if len(schema.Labels) == 0 || len(schema.Labels) > 1000 {
		return AnnotationLabelSchema{}, nil, ErrAnnotationTaskInvalid
	}
	seenIDs := make(map[string]struct{}, len(schema.Labels))
	seenNames := make(map[string]struct{}, len(schema.Labels))
	for index := range schema.Labels {
		label := &schema.Labels[index]
		label.ID = strings.TrimSpace(label.ID)
		label.Name = strings.TrimSpace(label.Name)
		label.Color = strings.ToLower(strings.TrimSpace(label.Color))
		if label.ID == "" || len(label.ID) > 128 || label.Name == "" || len(label.Name) > 80 || !annotationColorPattern.MatchString(label.Color) {
			return AnnotationLabelSchema{}, nil, ErrAnnotationTaskInvalid
		}
		if _, exists := seenIDs[label.ID]; exists {
			return AnnotationLabelSchema{}, nil, ErrAnnotationTaskInvalid
		}
		nameKey := strings.ToLower(label.Name)
		if _, exists := seenNames[nameKey]; exists {
			return AnnotationLabelSchema{}, nil, ErrAnnotationTaskInvalid
		}
		seenIDs[label.ID] = struct{}{}
		seenNames[nameKey] = struct{}{}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return AnnotationLabelSchema{}, nil, ErrAnnotationTaskInvalid
	}
	return schema, raw, nil
}

func annotationTaskRequestDigest(input AnnotationTaskCreate, labels AnnotationLabelSchema) (string, error) {
	fileIDs := make([]string, 0, len(input.FileIDs))
	for _, id := range input.FileIDs {
		fileIDs = append(fileIDs, util.UUIDToString(id))
	}
	sort.Strings(fileIDs)
	data, err := json.Marshal(annotationTaskDigestInput{
		AssetID:      util.UUIDToString(input.AssetID),
		VersionID:    util.UUIDToString(input.VersionID),
		FileIDs:      fileIDs,
		Labels:       labels.Labels,
		Instructions: input.Instructions,
		AssigneeID:   util.UUIDToString(input.AssigneeID),
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func (s *AnnotationTaskService) Create(ctx context.Context, input AnnotationTaskCreate) (db.AnnotationTask, error) {
	if !input.WorkspaceID.Valid || !input.ActorID.Valid || !input.AssetID.Valid || !input.VersionID.Valid ||
		len(input.FileIDs) == 0 || len(input.FileIDs) > maxAnnotationTaskItems ||
		len(input.IdempotencyKey) == 0 || len(input.IdempotencyKey) > 200 || len(input.Instructions) > 64*1024 ||
		!input.Origin.valid() {
		return db.AnnotationTask{}, ErrAnnotationTaskInvalid
	}
	input.Instructions = strings.TrimSpace(input.Instructions)
	labels, labelRaw, err := normalizeAnnotationLabels(input.LabelSchema)
	if err != nil {
		return db.AnnotationTask{}, err
	}
	seenFiles := make(map[string]struct{}, len(input.FileIDs))
	for _, id := range input.FileIDs {
		if !id.Valid {
			return db.AnnotationTask{}, ErrAnnotationTaskInvalid
		}
		key := util.UUIDToString(id)
		if _, exists := seenFiles[key]; exists {
			return db.AnnotationTask{}, ErrAnnotationTaskInvalid
		}
		seenFiles[key] = struct{}{}
	}
	requestDigest, err := annotationTaskRequestDigest(input, labels)
	if err != nil {
		return db.AnnotationTask{}, err
	}
	existing, err := s.Queries.GetAnnotationTaskByIdempotencyKey(ctx, db.GetAnnotationTaskByIdempotencyKeyParams{
		WorkspaceID:    input.WorkspaceID,
		CreatedBy:      input.ActorID,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err == nil {
		if existing.RequestDigest != requestDigest {
			return db.AnnotationTask{}, ErrAnnotationTaskConflict
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return db.AnnotationTask{}, err
	}

	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTask{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: input.WorkspaceID, ID: input.AssetID})
	if err != nil {
		return db.AnnotationTask{}, err
	}
	if asset.ArchivedAt.Valid {
		return db.AnnotationTask{}, ErrAnnotationTaskConflict
	}
	if asset.Kind != "dataset" {
		return db.AnnotationTask{}, ErrAnnotationTaskInvalid
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: input.WorkspaceID,
		AssetID:     input.AssetID,
		ID:          input.VersionID,
	})
	if err != nil {
		return db.AnnotationTask{}, err
	}
	if version.VerificationStatus != "verified" || !version.ManifestDigest.Valid || len(version.ManifestDigest.String) != 64 {
		return db.AnnotationTask{}, ErrAnnotationTaskConflict
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return db.AnnotationTask{}, err
	}
	files, err := queries.ListVerifiedAnnotationFiles(ctx, db.ListVerifiedAnnotationFilesParams{
		WorkspaceID: input.WorkspaceID,
		AssetID:     input.AssetID,
		VersionID:   input.VersionID,
		FileIds:     input.FileIDs,
	})
	if err != nil {
		return db.AnnotationTask{}, err
	}
	if len(files) != len(input.FileIDs) {
		return db.AnnotationTask{}, ErrAnnotationTaskInvalid
	}

	task, err := queries.CreateAnnotationTask(ctx, db.CreateAnnotationTaskParams{
		ID:                         dbid.NewV7(),
		WorkspaceID:                input.WorkspaceID,
		AssetID:                    input.AssetID,
		AssetVersionID:             input.VersionID,
		SourceManifestDigest:       version.ManifestDigest.String,
		LabelSchema:                labelRaw,
		Instructions:               input.Instructions,
		CreatedBy:                  input.ActorID,
		AssigneeID:                 input.AssigneeID,
		IdempotencyKey:             input.IdempotencyKey,
		RequestDigest:              requestDigest,
		OriginAgentTaskID:          input.Origin.AgentTaskID,
		OriginCapabilitySnapshotID: input.Origin.CapabilitySnapshotID,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_ = tx.Rollback(ctx)
			return s.annotationTaskAfterIdempotencyRace(ctx, input, requestDigest)
		}
		return db.AnnotationTask{}, err
	}
	for ordinal, file := range files {
		if !file.Sha256.Valid || len(file.Sha256.String) != 64 {
			return db.AnnotationTask{}, ErrAnnotationTaskConflict
		}
		if err := queries.CreateAnnotationTaskItem(ctx, db.CreateAnnotationTaskItemParams{
			ID:            dbid.NewV7(),
			WorkspaceID:   input.WorkspaceID,
			TaskID:        task.ID,
			AssetFileID:   file.ID,
			RelativePath:  file.RelativePath,
			ContentSha256: file.Sha256.String,
			ContentType:   file.ContentType,
			Ordinal:       int64(ordinal),
		}); err != nil {
			return db.AnnotationTask{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTask{}, err
	}
	return task, nil
}

func (s *AnnotationTaskService) Cancel(ctx context.Context, workspaceID, taskID, actorID pgtype.UUID, expectedRevision int64) (db.AnnotationTask, error) {
	if !workspaceID.Valid || !taskID.Valid || !actorID.Valid || expectedRevision < 1 {
		return db.AnnotationTask{}, ErrAnnotationTaskInvalid
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTask{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return db.AnnotationTask{}, err
	}
	if task.Revision != expectedRevision || task.Status == "accepted" || task.Status == "cancelled" || task.Status == "failed" {
		return db.AnnotationTask{}, ErrAnnotationTaskConflict
	}
	candidate, err := queries.GetLatestDatasetReleaseCandidateForTask(ctx, db.GetLatestDatasetReleaseCandidateForTaskParams{
		WorkspaceID: workspaceID, AnnotationTaskID: taskID,
	})
	if err == nil && (candidate.Status == "preparing" || candidate.Status == "pending_review") {
		invalidated, invalidateErr := queries.InvalidateDatasetReleaseCandidate(ctx, db.InvalidateDatasetReleaseCandidateParams{
			WorkspaceID: workspaceID, ID: candidate.ID, ReviewedBy: actorID,
			DecisionReason: "Annotation task cancelled",
		})
		if invalidateErr != nil {
			return db.AnnotationTask{}, ErrAnnotationTaskConflict
		}
		if rows, statusErr := queries.SetAssetVersionReviewStatus(ctx, db.SetAssetVersionReviewStatusParams{
			WorkspaceID: workspaceID, AssetID: task.AssetID, ID: candidate.AssetVersionID, ReviewStatus: "rejected",
		}); statusErr != nil || rows != 1 {
			return db.AnnotationTask{}, ErrAnnotationTaskConflict
		}
		if eventErr := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
			ID: dbid.NewV7(), WorkspaceID: workspaceID, CandidateID: candidate.ID,
			Revision: invalidated.Revision, Action: "invalidated", ActorID: actorID,
			Details: []byte(`{"reason":"annotation_task_cancelled"}`),
		}); eventErr != nil {
			return db.AnnotationTask{}, eventErr
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return db.AnnotationTask{}, err
	}
	cancelled, err := queries.CancelAnnotationTask(ctx, db.CancelAnnotationTaskParams{
		WorkspaceID: workspaceID, ID: taskID, Revision: expectedRevision,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.AnnotationTask{}, ErrAnnotationTaskConflict
		}
		return db.AnnotationTask{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTask{}, err
	}
	return cancelled, nil
}

func (s *AnnotationTaskService) annotationTaskAfterIdempotencyRace(ctx context.Context, input AnnotationTaskCreate, requestDigest string) (db.AnnotationTask, error) {
	existing, err := s.Queries.GetAnnotationTaskByIdempotencyKey(ctx, db.GetAnnotationTaskByIdempotencyKeyParams{
		WorkspaceID:    input.WorkspaceID,
		CreatedBy:      input.ActorID,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err != nil {
		return db.AnnotationTask{}, err
	}
	if existing.RequestDigest != requestDigest {
		return db.AnnotationTask{}, ErrAnnotationTaskConflict
	}
	return existing, nil
}

func (s *AnnotationTaskService) Progress(ctx context.Context, workspaceID, taskID pgtype.UUID) (AnnotationTaskProgress, error) {
	task, err := s.Queries.GetAnnotationTask(ctx, db.GetAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return AnnotationTaskProgress{}, err
	}
	counts, err := s.Queries.CountAnnotationTaskItems(ctx, db.CountAnnotationTaskItemsParams{WorkspaceID: workspaceID, TaskID: taskID})
	if err != nil {
		return AnnotationTaskProgress{}, err
	}
	return AnnotationTaskProgress{
		Task: task,
		Counts: AnnotationTaskCounts{
			Total:     counts.Total,
			Submitted: counts.Submitted,
			Claimed:   counts.Claimed,
			Failed:    counts.Failed,
		},
	}, nil
}

func (s *AnnotationTaskService) failForSourceChange(ctx context.Context, workspaceID, taskID, actorID pgtype.UUID) error {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return err
	}
	if err := failAnnotationTaskForSourceChange(ctx, queries, task, actorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func failAnnotationTaskForSourceChange(ctx context.Context, queries *db.Queries, task db.AnnotationTask, actorID pgtype.UUID) error {
	if !actorID.Valid {
		actorID = task.CreatedBy
	}
	candidate, err := queries.GetLatestDatasetReleaseCandidateForTask(ctx, db.GetLatestDatasetReleaseCandidateForTaskParams{
		WorkspaceID: task.WorkspaceID, AnnotationTaskID: task.ID,
	})
	if err == nil && (candidate.Status == "preparing" || candidate.Status == "pending_review") {
		invalidated, invalidateErr := queries.InvalidateDatasetReleaseCandidate(ctx, db.InvalidateDatasetReleaseCandidateParams{
			WorkspaceID: task.WorkspaceID, ID: candidate.ID, ReviewedBy: actorID,
			DecisionReason: "Annotation source manifest or file changed",
		})
		if invalidateErr != nil {
			return ErrAnnotationTaskConflict
		}
		if rows, statusErr := queries.SetAssetVersionReviewStatus(ctx, db.SetAssetVersionReviewStatusParams{
			WorkspaceID: task.WorkspaceID, AssetID: task.AssetID, ID: candidate.AssetVersionID, ReviewStatus: "rejected",
		}); statusErr != nil || rows != 1 {
			return ErrAnnotationTaskConflict
		}
		details, _ := json.Marshal(map[string]string{"reason": "annotation_source_changed"})
		if eventErr := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
			ID: dbid.NewV7(), WorkspaceID: task.WorkspaceID, CandidateID: candidate.ID,
			Revision: invalidated.Revision, Action: "invalidated", ActorID: actorID, Details: details,
		}); eventErr != nil {
			return eventErr
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	rows, err := queries.FailAnnotationTask(ctx, db.FailAnnotationTaskParams{WorkspaceID: task.WorkspaceID, ID: task.ID})
	if err != nil {
		return err
	}
	if rows == 0 && task.Status != "failed" {
		return ErrAnnotationTaskConflict
	}
	return nil
}

func (s *AnnotationTaskService) ReviewItems(ctx context.Context, workspaceID, taskID pgtype.UUID, beforeOrdinal *int64, limit int32) ([]AnnotationReviewItem, error) {
	if limit < 1 || limit > 100 {
		return nil, ErrAnnotationTaskInvalid
	}
	var before pgtype.Int8
	if beforeOrdinal != nil {
		before = pgtype.Int8{Int64: *beforeOrdinal, Valid: true}
	}
	rows, err := s.Queries.ListAnnotationTaskReviewItems(ctx, db.ListAnnotationTaskReviewItemsParams{
		WorkspaceID: workspaceID, TaskID: taskID, BeforeOrdinal: before, PageLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	items := make([]AnnotationReviewItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, AnnotationReviewItem{
			ItemID: util.UUIDToString(row.ItemID), RelativePath: row.RelativePath,
			Ordinal: row.Ordinal, SubmissionRevision: row.SubmissionRevision,
			SubmissionID: util.UUIDToString(row.SubmissionID), ContentDigest: row.ContentDigest,
		})
	}
	return items, nil
}

func (s *AnnotationTaskService) RequestChanges(ctx context.Context, input AnnotationChangeRequestInput) (AnnotationTaskChangeRequest, error) {
	input.Reason = strings.TrimSpace(input.Reason)
	if !input.WorkspaceID.Valid || !input.TaskID.Valid || !input.ActorID.Valid || input.ExpectedRevision < 1 ||
		len(input.Reason) == 0 || len(input.Reason) > 4000 || len(input.Items) == 0 || len(input.Items) > 100 {
		return AnnotationTaskChangeRequest{}, ErrAnnotationTaskInvalid
	}
	seen := make(map[string]struct{}, len(input.Items))
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: input.WorkspaceID, ID: input.TaskID})
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	if (task.Status != "submitted" && task.Status != "in_review") || task.Revision != input.ExpectedRevision {
		return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
	}
	var pendingCandidate db.DatasetReleaseCandidate
	if task.Status == "in_review" {
		candidate, err := queries.GetPendingDatasetReleaseCandidateForTask(ctx, db.GetPendingDatasetReleaseCandidateForTaskParams{
			WorkspaceID: input.WorkspaceID, AnnotationTaskID: input.TaskID,
		})
		if err != nil {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: input.WorkspaceID, ID: task.AssetID})
		if err != nil || asset.ArchivedAt.Valid {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		pendingCandidate, err = queries.LockDatasetReleaseCandidate(ctx, db.LockDatasetReleaseCandidateParams{
			WorkspaceID: input.WorkspaceID, ID: candidate.ID,
		})
		if err != nil || pendingCandidate.Status != "pending_review" ||
			pendingCandidate.AnnotationSnapshotDigest == "" || pendingCandidate.CandidateManifestDigest.String == "" {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
			WorkspaceID: input.WorkspaceID, AssetID: task.AssetID, ID: pendingCandidate.AssetVersionID,
		})
		if err != nil || version.Revision != pendingCandidate.FrozenRevision || !version.ManifestDigest.Valid ||
			version.ManifestDigest.String != pendingCandidate.CandidateManifestDigest.String || version.ReviewStatus != "pending" {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
	}
	returned := make([]AnnotationChangeRequestItem, 0, len(input.Items))
	drafts := make([][]byte, 0, len(input.Items))
	for _, selection := range input.Items {
		if !selection.ItemID.Valid || selection.SubmissionRevision < 1 {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskInvalid
		}
		itemKey := util.UUIDToString(selection.ItemID)
		if _, exists := seen[itemKey]; exists {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskInvalid
		}
		seen[itemKey] = struct{}{}
		item, err := queries.LockAnnotationTaskItem(ctx, db.LockAnnotationTaskItemParams{
			WorkspaceID: input.WorkspaceID, TaskID: input.TaskID, ID: selection.ItemID,
		})
		if err != nil {
			return AnnotationTaskChangeRequest{}, err
		}
		if item.Status != "submitted" || item.SubmissionRevision != selection.SubmissionRevision {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		submission, err := queries.GetLatestAnnotationSubmission(ctx, db.GetLatestAnnotationSubmissionParams{
			WorkspaceID: input.WorkspaceID, TaskID: input.TaskID, ItemID: selection.ItemID,
		})
		if err != nil {
			return AnnotationTaskChangeRequest{}, err
		}
		if submission.Revision != selection.SubmissionRevision {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		returned = append(returned, AnnotationChangeRequestItem{
			ItemID: itemKey, SubmissionID: util.UUIDToString(submission.ID),
			SubmissionRevision: submission.Revision, ContentDigest: submission.ContentDigest,
		})
		drafts = append(drafts, submission.Annotations)
	}
	canonical, err := json.Marshal(struct {
		SourceManifestDigest string                        `json:"source_manifest_digest"`
		Items                []AnnotationChangeRequestItem `json:"items"`
	}{SourceManifestDigest: task.SourceManifestDigest, Items: returned})
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	snapshotDigest := sha256.Sum256(canonical)
	digest := hex.EncodeToString(snapshotDigest[:])
	returnedRaw, err := json.Marshal(returned)
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	requestID := dbid.NewV7()
	nextRevision := task.Revision + 1
	changeRequest, err := queries.CreateAnnotationTaskChangeRequest(ctx, db.CreateAnnotationTaskChangeRequestParams{
		ID: requestID, WorkspaceID: input.WorkspaceID, TaskID: input.TaskID,
		Revision: nextRevision, SnapshotDigest: digest, Reason: input.Reason,
		ReturnedItems: returnedRaw, RequestedBy: input.ActorID,
	})
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	for index, selection := range input.Items {
		if _, err := queries.ReopenAnnotationTaskItem(ctx, db.ReopenAnnotationTaskItemParams{
			WorkspaceID: input.WorkspaceID, TaskID: input.TaskID, ID: selection.ItemID,
			SubmissionRevision: selection.SubmissionRevision, Draft: drafts[index],
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
			}
			return AnnotationTaskChangeRequest{}, err
		}
	}
	updated, err := queries.SetAnnotationTaskChangesRequested(ctx, db.SetAnnotationTaskChangesRequestedParams{
		WorkspaceID: input.WorkspaceID, ID: input.TaskID, Revision: input.ExpectedRevision,
	})
	if err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	if updated != 1 {
		return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
	}
	if pendingCandidate.ID.Valid {
		candidate, err := queries.ChangeDatasetReleaseCandidateStatus(ctx, db.ChangeDatasetReleaseCandidateStatusParams{
			WorkspaceID: input.WorkspaceID, ID: pendingCandidate.ID, Revision: pendingCandidate.Revision,
			Status: "changes_requested", ReviewedBy: input.ActorID, DecisionReason: input.Reason,
		})
		if err != nil {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		if rows, err := queries.SetAssetVersionReviewStatus(ctx, db.SetAssetVersionReviewStatusParams{
			WorkspaceID: input.WorkspaceID, AssetID: task.AssetID, ID: pendingCandidate.AssetVersionID, ReviewStatus: "rejected",
		}); err != nil || rows != 1 {
			return AnnotationTaskChangeRequest{}, ErrAnnotationTaskConflict
		}
		eventDetails, _ := json.Marshal(map[string]string{
			"reason": input.Reason, "snapshot_digest": pendingCandidate.AnnotationSnapshotDigest,
		})
		if err := queries.CreateDatasetReleaseCandidateEvent(ctx, db.CreateDatasetReleaseCandidateEventParams{
			ID: dbid.NewV7(), WorkspaceID: input.WorkspaceID, CandidateID: pendingCandidate.ID,
			Revision: candidate.Revision, Action: "changes_requested", ActorID: input.ActorID, Details: eventDetails,
		}); err != nil {
			return AnnotationTaskChangeRequest{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return AnnotationTaskChangeRequest{}, err
	}
	return AnnotationTaskChangeRequest{
		ID: util.UUIDToString(requestID), TaskID: util.UUIDToString(task.ID), Revision: nextRevision,
		SnapshotDigest: digest, Reason: input.Reason, Items: returned,
		RequestedBy: util.UUIDToString(changeRequest.RequestedBy), CreatedAt: changeRequest.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
	}, nil
}

func (s *AnnotationTaskService) GetItem(ctx context.Context, workspaceID, taskID, itemID pgtype.UUID) (AnnotationTaskItemDetail, error) {
	task, err := s.Queries.GetAnnotationTask(ctx, db.GetAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return AnnotationTaskItemDetail{}, err
	}
	item, err := s.Queries.GetAnnotationTaskItem(ctx, db.GetAnnotationTaskItemParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
		ID:          itemID,
	})
	if err != nil {
		return AnnotationTaskItemDetail{}, err
	}
	if err := verifyAnnotationTaskSource(ctx, s.Queries, task, item); err != nil {
		if errors.Is(err, ErrAnnotationTaskSourceChanged) {
			if failErr := s.failForSourceChange(ctx, workspaceID, taskID, task.CreatedBy); failErr != nil {
				return AnnotationTaskItemDetail{}, failErr
			}
		}
		return AnnotationTaskItemDetail{}, err
	}
	submission, err := s.Queries.GetLatestAnnotationSubmission(ctx, db.GetLatestAnnotationSubmissionParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
		ItemID:      itemID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AnnotationTaskItemDetail{Item: item}, nil
	}
	if err != nil {
		return AnnotationTaskItemDetail{}, err
	}
	return AnnotationTaskItemDetail{Item: item, Submission: &submission}, nil
}

func (s *AnnotationTaskService) ClaimNext(ctx context.Context, workspaceID, taskID, actorID pgtype.UUID, expectedRevision int64) (db.AnnotationTaskItem, error) {
	if expectedRevision < 1 {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskInvalid
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if task.Status != "open" && task.Status != "in_progress" && task.Status != "changes_requested" {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if task.AssigneeID.Valid && task.AssigneeID != actorID {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskForbidden
	}
	existing, err := queries.GetClaimedAnnotationTaskItemByActor(ctx, db.GetClaimedAnnotationTaskItemByActorParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
		ClaimedBy:   actorID,
	})
	if err == nil {
		if err := verifyAnnotationTaskSource(ctx, queries, task, existing); err != nil {
			if errors.Is(err, ErrAnnotationTaskSourceChanged) {
				if failErr := failAnnotationTaskForSourceChange(ctx, queries, task, task.CreatedBy); failErr != nil {
					return db.AnnotationTaskItem{}, failErr
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return db.AnnotationTaskItem{}, commitErr
				}
			}
			return db.AnnotationTaskItem{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return db.AnnotationTaskItem{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return db.AnnotationTaskItem{}, err
	}
	if task.Revision != expectedRevision {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	item, err := queries.ClaimNextAnnotationTaskItem(ctx, db.ClaimNextAnnotationTaskItemParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
		ClaimedBy:   actorID,
	})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	claimedItem := db.AnnotationTaskItem{
		ID:                 item.ID,
		WorkspaceID:        item.WorkspaceID,
		TaskID:             item.TaskID,
		AssetFileID:        item.AssetFileID,
		RelativePath:       item.RelativePath,
		ContentSha256:      item.ContentSha256,
		ContentType:        item.ContentType,
		Ordinal:            item.Ordinal,
		ClaimedBy:          item.ClaimedBy,
		Status:             item.Status,
		Draft:              item.Draft,
		DraftRevision:      item.DraftRevision,
		SubmissionRevision: item.SubmissionRevision,
		Revision:           item.Revision,
		CreatedAt:          item.CreatedAt,
		UpdatedAt:          item.UpdatedAt,
	}
	if err := verifyAnnotationTaskSource(ctx, queries, task, claimedItem); err != nil {
		if errors.Is(err, ErrAnnotationTaskSourceChanged) {
			if failErr := failAnnotationTaskForSourceChange(ctx, queries, task, task.CreatedBy); failErr != nil {
				return db.AnnotationTaskItem{}, failErr
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return db.AnnotationTaskItem{}, commitErr
			}
		}
		return db.AnnotationTaskItem{}, err
	}
	updated, err := queries.AdvanceAnnotationTaskRevisionOnClaim(ctx, db.AdvanceAnnotationTaskRevisionOnClaimParams{
		WorkspaceID: workspaceID,
		ID:          taskID,
		Revision:    expectedRevision,
	})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if updated != 1 {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	return claimedItem, nil
}

func (s *AnnotationTaskService) SaveDraft(ctx context.Context, workspaceID, taskID, itemID, actorID pgtype.UUID, expectedRevision int64, annotations json.RawMessage) (db.AnnotationTaskItem, error) {
	if expectedRevision < 1 {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskInvalid
	}
	if _, err := decodeAnnotationShapes(annotations); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	item, err := queries.LockAnnotationTaskItem(ctx, db.LockAnnotationTaskItemParams{WorkspaceID: workspaceID, TaskID: taskID, ID: itemID})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if !item.ClaimedBy.Valid || item.ClaimedBy != actorID || item.Status != "claimed" || item.DraftRevision != expectedRevision ||
		(task.Status != "in_progress" && task.Status != "changes_requested") {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err := verifyAnnotationTaskSource(ctx, queries, task, item); err != nil {
		if errors.Is(err, ErrAnnotationTaskSourceChanged) {
			if failErr := failAnnotationTaskForSourceChange(ctx, queries, task, task.CreatedBy); failErr != nil {
				return db.AnnotationTaskItem{}, failErr
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return db.AnnotationTaskItem{}, commitErr
			}
		}
		return db.AnnotationTaskItem{}, err
	}
	item, err = queries.SaveAnnotationTaskDraft(ctx, db.SaveAnnotationTaskDraftParams{
		WorkspaceID:   workspaceID,
		TaskID:        taskID,
		ID:            itemID,
		ClaimedBy:     actorID,
		Draft:         annotations,
		DraftRevision: expectedRevision,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	return item, nil
}

func (s *AnnotationTaskService) Submit(ctx context.Context, workspaceID, taskID, itemID, actorID pgtype.UUID, expectedRevision int64) (db.AnnotationTaskItem, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if task.Status != "in_progress" {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	item, err := queries.LockAnnotationTaskItem(ctx, db.LockAnnotationTaskItemParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
		ID:          itemID,
	})
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if !item.ClaimedBy.Valid || item.ClaimedBy != actorID || item.Status != "claimed" || item.DraftRevision != expectedRevision {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err := verifyAnnotationTaskSource(ctx, queries, task, item); err != nil {
		if errors.Is(err, ErrAnnotationTaskSourceChanged) {
			if failErr := failAnnotationTaskForSourceChange(ctx, queries, task, task.CreatedBy); failErr != nil {
				return db.AnnotationTaskItem{}, failErr
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return db.AnnotationTaskItem{}, commitErr
			}
		}
		return db.AnnotationTaskItem{}, err
	}
	shapes, err := decodeAnnotationShapes(item.Draft)
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	var schema AnnotationLabelSchema
	if err := json.Unmarshal(task.LabelSchema, &schema); err != nil {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err := validateAnnotationLabels(shapes, schema); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	annotations, err := json.Marshal(shapes)
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	digest := sha256.Sum256(annotations)
	newRevision := item.SubmissionRevision + 1
	if err := queries.CreateAnnotationSubmission(ctx, db.CreateAnnotationSubmissionParams{
		ID:            dbid.NewV7(),
		WorkspaceID:   workspaceID,
		TaskID:        taskID,
		ItemID:        itemID,
		Revision:      newRevision,
		SubmittedBy:   actorID,
		Annotations:   annotations,
		ContentDigest: hex.EncodeToString(digest[:]),
	}); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	item, err = queries.MarkAnnotationTaskItemSubmitted(ctx, db.MarkAnnotationTaskItemSubmittedParams{
		WorkspaceID:   workspaceID,
		TaskID:        taskID,
		ID:            itemID,
		ClaimedBy:     actorID,
		DraftRevision: expectedRevision,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.AnnotationTaskItem{}, ErrAnnotationTaskConflict
	}
	if err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if _, err := queries.MarkAnnotationTaskSubmittedWhenComplete(ctx, db.MarkAnnotationTaskSubmittedWhenCompleteParams{
		WorkspaceID: workspaceID,
		ID:          taskID,
	}); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AnnotationTaskItem{}, err
	}
	return item, nil
}

func decodeAnnotationShapes(raw []byte) ([]AnnotationShape, error) {
	if len(raw) > 8<<20 {
		return nil, ErrAnnotationTaskInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var shapes []AnnotationShape
	if err := decoder.Decode(&shapes); err != nil || len(shapes) > 10000 {
		return nil, ErrAnnotationTaskInvalid
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, ErrAnnotationTaskInvalid
	}
	seen := make(map[string]struct{}, len(shapes))
	for _, shape := range shapes {
		if shape.ID == "" || len(shape.ID) > 128 || shape.LabelID == "" || len(shape.LabelID) > 128 || len(shape.Points) > 10000 {
			return nil, ErrAnnotationTaskInvalid
		}
		if _, exists := seen[shape.ID]; exists {
			return nil, ErrAnnotationTaskInvalid
		}
		seen[shape.ID] = struct{}{}
		for _, point := range shape.Points {
			if math.IsNaN(point.X) || math.IsInf(point.X, 0) || math.IsNaN(point.Y) || math.IsInf(point.Y, 0) ||
				point.X < 0 || point.Y < 0 || point.X > 50000 || point.Y > 50000 {
				return nil, ErrAnnotationTaskInvalid
			}
		}
		switch shape.Type {
		case "rectangle":
			if len(shape.Points) != 2 || shape.Points[1].X-shape.Points[0].X < 1 || shape.Points[1].Y-shape.Points[0].Y < 1 {
				return nil, ErrAnnotationTaskInvalid
			}
		case "polygon":
			if len(shape.Points) < 3 || polygonArea(shape.Points) < 1 {
				return nil, ErrAnnotationTaskInvalid
			}
		default:
			return nil, ErrAnnotationTaskInvalid
		}
	}
	return shapes, nil
}

func polygonArea(points []AnnotationPoint) float64 {
	area := 0.0
	for index, point := range points {
		next := points[(index+1)%len(points)]
		area += point.X*next.Y - next.X*point.Y
	}
	return math.Abs(area) / 2
}

func validateAnnotationLabels(shapes []AnnotationShape, schema AnnotationLabelSchema) error {
	labels := make(map[string]struct{}, len(schema.Labels))
	for _, label := range schema.Labels {
		labels[label.ID] = struct{}{}
	}
	for _, shape := range shapes {
		if _, exists := labels[shape.LabelID]; !exists {
			return ErrAnnotationTaskInvalid
		}
	}
	return nil
}

func (s *AnnotationTaskService) Validate(ctx context.Context, workspaceID, taskID, actorID pgtype.UUID) (AnnotationValidationReport, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	task, err := queries.LockAnnotationTask(ctx, db.LockAnnotationTaskParams{WorkspaceID: workspaceID, ID: taskID})
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: workspaceID, ID: task.AssetID})
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: task.AssetID, ID: task.AssetVersionID,
	})
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	report := AnnotationValidationReport{
		TaskID: util.UUIDToString(task.ID), SourceManifestDigest: task.SourceManifestDigest,
		Issues: []AnnotationValidationIssue{},
	}
	sourceChanged := false
	if asset.Kind != "dataset" || asset.ArchivedAt.Valid || version.VerificationStatus != "verified" || !version.ManifestDigest.Valid ||
		version.ManifestDigest.String != task.SourceManifestDigest {
		report.Issues = append(report.Issues, AnnotationValidationIssue{Code: "source_manifest_changed"})
		sourceChanged = true
	} else if err := verifyAnnotationSourceManifest(ctx, queries, task); err != nil {
		if errors.Is(err, ErrAnnotationTaskSourceChanged) {
			report.Issues = append(report.Issues, AnnotationValidationIssue{Code: "source_manifest_changed"})
			sourceChanged = true
		} else {
			return AnnotationValidationReport{}, err
		}
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		if !errors.Is(err, ErrAssetConflict) {
			return AnnotationValidationReport{}, err
		}
		report.Issues = append(report.Issues, AnnotationValidationIssue{Code: "source_operation_incomplete"})
	}
	var labelSchema AnnotationLabelSchema
	if err := json.Unmarshal(task.LabelSchema, &labelSchema); err != nil {
		report.Issues = append(report.Issues, AnnotationValidationIssue{Code: "label_schema_invalid"})
	}
	labelDigest := sha256.Sum256(task.LabelSchema)
	snapshotRaw, err := queries.GetAnnotationTaskValidationSnapshot(ctx, db.GetAnnotationTaskValidationSnapshotParams{
		WorkspaceID: workspaceID, TaskID: taskID,
	})
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	var items []annotationValidationSnapshotItem
	if err := json.Unmarshal(snapshotRaw, &items); err != nil {
		return AnnotationValidationReport{}, err
	}
	report.TotalItems = len(items)
	if len(items) == 0 {
		report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{Code: "task_has_no_items"})
	}
	seenFiles := make(map[string]struct{}, len(items))
	digestSnapshot := annotationValidationSnapshotDigest{
		SourceManifestDigest: task.SourceManifestDigest,
		LabelSchemaDigest:    hex.EncodeToString(labelDigest[:]),
		Items:                make([]annotationValidationDigestItem, 0, len(items)),
	}
	for _, item := range items {
		itemID := item.ItemID
		digestItem := annotationValidationDigestItem{
			ItemID: itemID, AssetFileID: item.AssetFileID, RelativePath: item.RelativePath,
			ContentSHA256: item.ContentSHA256, Ordinal: item.Ordinal, ItemStatus: item.ItemStatus,
			ItemSubmissionRevision: item.SubmissionRevision,
		}
		if _, exists := seenFiles[item.AssetFileID]; exists {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "duplicate_source_file"})
		}
		seenFiles[item.AssetFileID] = struct{}{}
		fileID, parseErr := util.ParseUUID(item.AssetFileID)
		if parseErr != nil {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "source_file_invalid"})
		} else {
			file, fileErr := queries.GetAnnotationTaskAssetFile(ctx, db.GetAnnotationTaskAssetFileParams{
				WorkspaceID: workspaceID, AssetID: task.AssetID, VersionID: task.AssetVersionID,
				ID: fileID,
			})
			if fileErr != nil && !errors.Is(fileErr, pgx.ErrNoRows) {
				return AnnotationValidationReport{}, fileErr
			}
			if errors.Is(fileErr, pgx.ErrNoRows) || file.VerificationStatus != "verified" || !file.Sha256.Valid ||
				file.Sha256.String != item.ContentSHA256 || file.RelativePath != item.RelativePath ||
				file.ContentType != item.ContentType {
				report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "source_file_changed"})
				sourceChanged = true
			}
		}
		if item.ItemStatus != "submitted" || item.SubmissionID == nil || item.SubmissionRevisionActual == nil ||
			item.SubmissionRevisionActual != nil && *item.SubmissionRevisionActual != item.SubmissionRevision ||
			item.ContentDigest == nil || item.SubmittedBy == nil || len(item.Annotations) == 0 || string(item.Annotations) == "null" {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "submission_missing"})
			digestSnapshot.Items = append(digestSnapshot.Items, digestItem)
			continue
		}
		report.SubmittedItems++
		digestItem.SubmissionID = *item.SubmissionID
		digestItem.SubmissionRevision = *item.SubmissionRevisionActual
		digestItem.ContentDigest = *item.ContentDigest
		shapes, shapeErr := decodeAnnotationShapes(item.Annotations)
		if shapeErr != nil {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "annotation_geometry_invalid"})
			digestSnapshot.Items = append(digestSnapshot.Items, digestItem)
			continue
		}
		if err := validateAnnotationLabels(shapes, labelSchema); err != nil {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "annotation_label_invalid"})
		}
		canonicalAnnotations, err := json.Marshal(shapes)
		if err != nil {
			return AnnotationValidationReport{}, err
		}
		digest := sha256.Sum256(canonicalAnnotations)
		if hex.EncodeToString(digest[:]) != *item.ContentDigest {
			report.Issues = appendValidationIssue(report.Issues, AnnotationValidationIssue{ItemID: itemID, Code: "submission_digest_mismatch"})
		}
		digestSnapshot.Items = append(digestSnapshot.Items, digestItem)
	}
	digestRaw, err := json.Marshal(digestSnapshot)
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	snapshotDigest := sha256.Sum256(digestRaw)
	report.SnapshotDigest = hex.EncodeToString(snapshotDigest[:])
	report.Passed = len(report.Issues) == 0 && report.SubmittedItems == report.TotalItems
	storedReport := struct {
		TotalItems     int                         `json:"total_items"`
		SubmittedItems int                         `json:"submitted_items"`
		Issues         []AnnotationValidationIssue `json:"issues"`
	}{
		TotalItems: report.TotalItems, SubmittedItems: report.SubmittedItems, Issues: report.Issues,
	}
	issuesRaw, err := json.Marshal(storedReport)
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	if sourceChanged {
		if err := failAnnotationTaskForSourceChange(ctx, queries, task, actorID); err != nil {
			return AnnotationValidationReport{}, err
		}
	}
	row, err := queries.CreateAnnotationValidationReport(ctx, db.CreateAnnotationValidationReportParams{
		ID: dbid.NewV7(), WorkspaceID: workspaceID, TaskID: taskID,
		SourceManifestDigest: task.SourceManifestDigest, SnapshotDigest: report.SnapshotDigest,
		Passed: report.Passed, Report: issuesRaw, CreatedBy: actorID,
	})
	if err != nil {
		return AnnotationValidationReport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AnnotationValidationReport{}, err
	}
	report.ID = util.UUIDToString(row.ID)
	report.CreatedBy = util.UUIDToString(row.CreatedBy)
	report.CreatedAt = row.CreatedAt.Time.UTC().Format(time.RFC3339Nano)
	return report, nil
}

func appendValidationIssue(issues []AnnotationValidationIssue, issue AnnotationValidationIssue) []AnnotationValidationIssue {
	if len(issues) >= 1000 {
		return issues
	}
	return append(issues, issue)
}

func verifyAnnotationTaskSource(ctx context.Context, queries *db.Queries, task db.AnnotationTask, item db.AnnotationTaskItem) error {
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: task.WorkspaceID,
		AssetID:     task.AssetID,
		ID:          task.AssetVersionID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAnnotationTaskSourceChanged
		}
		return err
	}
	if version.VerificationStatus != "verified" || !version.ManifestDigest.Valid || version.ManifestDigest.String != task.SourceManifestDigest {
		return ErrAnnotationTaskSourceChanged
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return err
	}
	file, err := queries.GetAnnotationTaskAssetFile(ctx, db.GetAnnotationTaskAssetFileParams{
		WorkspaceID: task.WorkspaceID,
		AssetID:     task.AssetID,
		VersionID:   task.AssetVersionID,
		ID:          item.AssetFileID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAnnotationTaskSourceChanged
		}
		return err
	}
	if file.VerificationStatus != "verified" || !file.Sha256.Valid || file.Sha256.String != item.ContentSha256 ||
		file.RelativePath != item.RelativePath || file.ContentType != item.ContentType {
		return ErrAnnotationTaskSourceChanged
	}
	return nil
}
