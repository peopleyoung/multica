package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type createAnnotationTaskRequest struct {
	AssetID        string                        `json:"asset_id"`
	AssetVersionID string                        `json:"asset_version_id"`
	FileIDs        []string                      `json:"file_ids"`
	LabelSchema    service.AnnotationLabelSchema `json:"label_schema"`
	Instructions   string                        `json:"instructions"`
	AssigneeID     string                        `json:"assignee_id"`
	IdempotencyKey string                        `json:"idempotency_key"`
}

type annotationTaskResponse struct {
	ID                   string                                    `json:"id"`
	WorkspaceID          string                                    `json:"workspace_id"`
	AssetID              string                                    `json:"asset_id"`
	AssetVersionID       string                                    `json:"asset_version_id"`
	SourceManifestDigest string                                    `json:"source_manifest_digest"`
	LabelSchema          service.AnnotationLabelSchema             `json:"label_schema"`
	Instructions         string                                    `json:"instructions"`
	CreatedBy            string                                    `json:"created_by"`
	AssigneeID           *string                                   `json:"assignee_id"`
	Status               string                                    `json:"status"`
	Revision             int64                                     `json:"revision"`
	CreatedAt            string                                    `json:"created_at"`
	UpdatedAt            string                                    `json:"updated_at"`
	Counts               service.AnnotationTaskCounts              `json:"counts"`
	PageURL              string                                    `json:"page_url"`
	CanReview            bool                                      `json:"can_review"`
	ReleasePreparation   *service.AnnotationReleasePreparationView `json:"release_preparation,omitempty"`
}

type annotationSubmissionResponse struct {
	ID            string          `json:"id"`
	Revision      int64           `json:"revision"`
	SubmittedBy   string          `json:"submitted_by"`
	Annotations   json.RawMessage `json:"annotations"`
	ContentDigest string          `json:"content_digest"`
	CreatedAt     string          `json:"created_at"`
}

type annotationTaskItemResponse struct {
	ID                 string                        `json:"id"`
	TaskID             string                        `json:"task_id"`
	AssetID            string                        `json:"asset_id"`
	AssetVersionID     string                        `json:"asset_version_id"`
	AssetFileID        string                        `json:"asset_file_id"`
	RelativePath       string                        `json:"relative_path"`
	ContentSha256      string                        `json:"content_sha256"`
	ContentType        string                        `json:"content_type"`
	Ordinal            int64                         `json:"ordinal"`
	ClaimedBy          *string                       `json:"claimed_by"`
	Status             string                        `json:"status"`
	Draft              json.RawMessage               `json:"draft"`
	DraftRevision      int64                         `json:"draft_revision"`
	SubmissionRevision int64                         `json:"submission_revision"`
	Revision           int64                         `json:"revision"`
	Submission         *annotationSubmissionResponse `json:"submission,omitempty"`
}

func (h *Handler) annotationTasks() *service.AnnotationTaskService {
	return &service.AnnotationTaskService{Queries: h.Queries, TxStarter: h.TxStarter, Transfers: h.AssetTransfers}
}

func annotationTaskAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrAnnotationTaskInvalid):
		writeError(w, http.StatusBadRequest, "invalid annotation task input")
	case errors.Is(err, service.ErrAnnotationTaskConflict):
		writeError(w, http.StatusConflict, "annotation task or source data changed; reload before retrying")
	case errors.Is(err, service.ErrAnnotationTaskForbidden):
		writeError(w, http.StatusForbidden, "annotation task access denied")
	case errors.Is(err, service.ErrAssetConflict), errors.Is(err, service.ErrAssetQuota):
		writeError(w, http.StatusConflict, "annotation source or release candidate changed; reload before retrying")
	case errors.Is(err, service.ErrAssetStorageDisabled):
		writeError(w, http.StatusServiceUnavailable, "asset storage is unavailable")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, "annotation task or sample not found")
	default:
		writeError(w, http.StatusInternalServerError, "annotation task operation failed")
	}
}

func (h *Handler) annotationWorkspaceMember(w http.ResponseWriter, r *http.Request) (pgtype.UUID, pgtype.UUID, string, bool) {
	workspaceID, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace_id")
	if !ok {
		return pgtype.UUID{}, pgtype.UUID{}, "", false
	}
	member, ok := h.workspaceMember(w, r, workspaceIDFromURL(r, "id"))
	if !ok {
		return pgtype.UUID{}, pgtype.UUID{}, "", false
	}
	return workspaceID, member.UserID, member.Role, true
}

func (h *Handler) annotationHumanWorkspaceMember(w http.ResponseWriter, r *http.Request) (pgtype.UUID, pgtype.UUID, string, bool) {
	if isMachineCredentialActor(r) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return pgtype.UUID{}, pgtype.UUID{}, "", false
	}
	return h.annotationWorkspaceMember(w, r)
}

func (h *Handler) annotationTaskAccess(w http.ResponseWriter, r *http.Request, workspaceID, actorID pgtype.UUID, role string) (service.AnnotationTaskProgress, bool) {
	taskID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "taskId"), "task_id")
	if !ok {
		return service.AnnotationTaskProgress{}, false
	}
	progress, err := h.annotationTasks().Progress(r.Context(), workspaceID, taskID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return service.AnnotationTaskProgress{}, false
	}
	task := progress.Task
	allowed := task.CreatedBy == actorID || (task.AssigneeID.Valid && task.AssigneeID == actorID) ||
		!task.AssigneeID.Valid || roleAllowed(role, "owner", "admin")
	if !allowed {
		writeError(w, http.StatusForbidden, "annotation task access denied")
		return service.AnnotationTaskProgress{}, false
	}
	return progress, true
}

func annotationTaskDTO(progress service.AnnotationTaskProgress, workspaceSlug string, canReview bool) annotationTaskResponse {
	var schema service.AnnotationLabelSchema
	_ = json.Unmarshal(progress.Task.LabelSchema, &schema)
	var assignee *string
	if progress.Task.AssigneeID.Valid {
		id := uuidToString(progress.Task.AssigneeID)
		assignee = &id
	}
	return annotationTaskResponse{
		ID: uuidToString(progress.Task.ID), WorkspaceID: uuidToString(progress.Task.WorkspaceID),
		AssetID: uuidToString(progress.Task.AssetID), AssetVersionID: uuidToString(progress.Task.AssetVersionID),
		SourceManifestDigest: progress.Task.SourceManifestDigest, LabelSchema: schema,
		Instructions: progress.Task.Instructions, CreatedBy: uuidToString(progress.Task.CreatedBy),
		AssigneeID: assignee, Status: progress.Task.Status, Revision: progress.Task.Revision,
		CreatedAt: progress.Task.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		UpdatedAt: progress.Task.UpdatedAt.Time.UTC().Format(time.RFC3339Nano),
		Counts:    progress.Counts, PageURL: "/" + url.PathEscape(workspaceSlug) + "/annotations?task=" + uuidToString(progress.Task.ID),
		CanReview: canReview,
	}
}

func (h *Handler) writeAnnotationTask(w http.ResponseWriter, r *http.Request, progress service.AnnotationTaskProgress, canReview bool) {
	workspace, err := h.Queries.GetWorkspace(r.Context(), progress.Task.WorkspaceID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	response := annotationTaskDTO(progress, workspace.Slug, canReview && !isMachineCredentialActor(r))
	preparation, prepErr := h.annotationTasks().ReleasePreparationForTask(r.Context(), progress.Task.WorkspaceID, progress.Task.ID)
	if prepErr == nil {
		response.ReleasePreparation = &preparation
	} else if !errors.Is(prepErr, pgx.ErrNoRows) {
		annotationTaskAPIError(w, prepErr)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func annotationItemDTO(item service.AnnotationTaskItemDetail, assetID, versionID string) annotationTaskItemResponse {
	var claimedBy *string
	if item.Item.ClaimedBy.Valid {
		id := uuidToString(item.Item.ClaimedBy)
		claimedBy = &id
	}
	response := annotationTaskItemResponse{
		ID: uuidToString(item.Item.ID), TaskID: uuidToString(item.Item.TaskID),
		AssetID: assetID, AssetVersionID: versionID, AssetFileID: uuidToString(item.Item.AssetFileID),
		RelativePath: item.Item.RelativePath, ContentSha256: item.Item.ContentSha256,
		ContentType: item.Item.ContentType, Ordinal: item.Item.Ordinal, ClaimedBy: claimedBy,
		Status: item.Item.Status, Draft: json.RawMessage(item.Item.Draft),
		DraftRevision: item.Item.DraftRevision, SubmissionRevision: item.Item.SubmissionRevision,
		Revision: item.Item.Revision,
	}
	if item.Submission != nil {
		response.Submission = &annotationSubmissionResponse{
			ID: uuidToString(item.Submission.ID), Revision: item.Submission.Revision,
			SubmittedBy:   uuidToString(item.Submission.SubmittedBy),
			Annotations:   json.RawMessage(item.Submission.Annotations),
			ContentDigest: item.Submission.ContentDigest,
			CreatedAt:     item.Submission.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		}
	}
	return response
}

func (h *Handler) CreateAnnotationTask(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_create_annotation_task")
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var request createAnnotationTaskRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	assetID, ok := parseUUIDOrBadRequest(w, request.AssetID, "asset_id")
	if !ok {
		return
	}
	versionID, ok := parseUUIDOrBadRequest(w, request.AssetVersionID, "asset_version_id")
	if !ok {
		return
	}
	fileIDs := make([]pgtype.UUID, 0, len(request.FileIDs))
	for _, raw := range request.FileIDs {
		id, valid := parseUUIDOrBadRequest(w, raw, "file_id")
		if !valid {
			return
		}
		fileIDs = append(fileIDs, id)
	}
	var assigneeID pgtype.UUID
	if request.AssigneeID != "" {
		assigneeID, ok = parseUUIDOrBadRequest(w, request.AssigneeID, "assignee_id")
		if !ok {
			return
		}
		if _, err := h.getWorkspaceMember(r.Context(), request.AssigneeID, workspaceIDFromURL(r, "id")); err != nil {
			writeError(w, http.StatusBadRequest, "assignee must be a member of this workspace")
			return
		}
	}
	task, err := h.annotationTasks().Create(r.Context(), service.AnnotationTaskCreate{
		WorkspaceID: actor.workspaceID, ActorID: actor.memberID, AssetID: assetID, VersionID: versionID, Origin: actor.origin,
		FileIDs: fileIDs, LabelSchema: request.LabelSchema, Instructions: request.Instructions,
		AssigneeID: assigneeID, IdempotencyKey: request.IdempotencyKey,
	})
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	progress, err := h.annotationTasks().Progress(r.Context(), actor.workspaceID, task.ID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	h.writeAnnotationTask(w, r, progress, true)
}

func (h *Handler) GetAnnotationTask(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_get_annotation_task")
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, actor.workspaceID, actor.memberID, actor.role)
	if !ok {
		return
	}
	canReview := progress.Task.CreatedBy == actor.memberID || roleAllowed(actor.role, "owner", "admin")
	h.writeAnnotationTask(w, r, progress, canReview)
}

func (h *Handler) CancelAnnotationTask(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_cancel_annotation_task")
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, actor.workspaceID, actor.memberID, actor.role)
	if !ok {
		return
	}
	if progress.Task.CreatedBy != actor.memberID && !roleAllowed(actor.role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "annotation task access denied")
		return
	}
	var request struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	task, err := h.annotationTasks().Cancel(r.Context(), actor.workspaceID, progress.Task.ID, actor.memberID, request.ExpectedRevision)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	progress, err = h.annotationTasks().Progress(r.Context(), actor.workspaceID, task.ID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	h.writeAnnotationTask(w, r, progress, true)
}

func (h *Handler) ValidateAnnotationTask(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_validate_annotation_task")
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, actor.workspaceID, actor.memberID, actor.role)
	if !ok {
		return
	}
	report, err := h.annotationTasks().Validate(r.Context(), actor.workspaceID, progress.Task.ID, actor.memberID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, report)
}

func (h *Handler) PrepareAnnotationTaskRelease(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_prepare_dataset_release")
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, actor.workspaceID, actor.memberID, actor.role)
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int64  `json:"expected_revision"`
		RetryKey         string `json:"retry_key"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	preparation, err := h.annotationTasks().EnqueueReleasePreparation(r.Context(), service.AnnotationReleasePrepareInput{
		WorkspaceID: actor.workspaceID, TaskID: progress.Task.ID, ActorID: actor.memberID,
		ExpectedRevision: request.ExpectedRevision, RetryKey: request.RetryKey, Origin: actor.origin,
	})
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, preparation)
}

func (h *Handler) GetAnnotationTaskReleaseCandidate(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	candidate, err := h.annotationTasks().ReleaseCandidateForTask(r.Context(), workspaceID, progress.Task.ID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, candidate)
}

func (h *Handler) ReviewAnnotationTaskReleaseCandidate(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	candidateID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "candidateId"), "candidate_id")
	if !ok {
		return
	}
	candidate, err := h.Queries.GetDatasetReleaseCandidate(r.Context(), db.GetDatasetReleaseCandidateParams{
		WorkspaceID: workspaceID, ID: candidateID,
	})
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	progress, err := h.annotationTasks().Progress(r.Context(), workspaceID, candidate.AnnotationTaskID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	if progress.Task.CreatedBy != actorID && !roleAllowed(role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "only the task creator or a workspace owner/admin can review this candidate")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request struct {
		ExpectedRevision int64  `json:"expected_revision"`
		Decision         string `json:"decision"`
		Reason           string `json:"reason"`
	}
	if err := decoder.Decode(&request); err != nil || request.Decision != "approved" {
		writeError(w, http.StatusBadRequest, "decision must be approved; use request-changes for returned samples")
		return
	}
	result, err := h.annotationTasks().ApproveReleaseCandidate(r.Context(), service.AnnotationReleaseReviewInput{
		WorkspaceID: workspaceID, CandidateID: candidateID, ActorID: actorID,
		ExpectedRevision: request.ExpectedRevision, Reason: request.Reason,
	})
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) ListAnnotationTaskReviewItems(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	limit := int64(100)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	var before *int64
	if raw := r.URL.Query().Get("before_ordinal"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "before_ordinal must be a non-negative integer")
			return
		}
		before = &parsed
	}
	items, err := h.annotationTasks().ReviewItems(r.Context(), workspaceID, progress.Task.ID, before, int32(limit))
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	var nextBefore *int64
	if len(items) == int(limit) {
		lastOrdinal := items[len(items)-1].Ordinal
		nextBefore = &lastOrdinal
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_before_ordinal": nextBefore})
}

func (h *Handler) RequestAnnotationTaskChanges(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	if progress.Task.CreatedBy != actorID && !roleAllowed(role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "only the task creator or a workspace owner/admin can request changes")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request struct {
		ExpectedRevision int64  `json:"expected_revision"`
		Reason           string `json:"reason"`
		Items            []struct {
			ItemID             string `json:"item_id"`
			SubmissionRevision int64  `json:"submission_revision"`
		} `json:"items"`
	}
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid change request body")
		return
	}
	items := make([]service.AnnotationChangeRequestSelection, 0, len(request.Items))
	for _, item := range request.Items {
		itemID, valid := parseUUIDOrBadRequest(w, item.ItemID, "item_id")
		if !valid {
			return
		}
		items = append(items, service.AnnotationChangeRequestSelection{ItemID: itemID, SubmissionRevision: item.SubmissionRevision})
	}
	changeRequest, err := h.annotationTasks().RequestChanges(r.Context(), service.AnnotationChangeRequestInput{
		WorkspaceID: workspaceID, TaskID: progress.Task.ID, ActorID: actorID,
		ExpectedRevision: request.ExpectedRevision, Reason: request.Reason, Items: items,
	})
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, changeRequest)
}

func (h *Handler) ClaimAnnotationTaskItem(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	taskID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "taskId"), "task_id")
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	item, err := h.annotationTasks().ClaimNext(r.Context(), workspaceID, taskID, actorID, request.ExpectedRevision)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	detail, err := h.annotationTasks().GetItem(r.Context(), workspaceID, taskID, item.ID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, annotationItemDTO(detail, uuidToString(progress.Task.AssetID), uuidToString(progress.Task.AssetVersionID)))
}

func (h *Handler) GetAnnotationTaskItem(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	itemID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "itemId"), "item_id")
	if !ok {
		return
	}
	item, err := h.annotationTasks().GetItem(r.Context(), workspaceID, progress.Task.ID, itemID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	if item.Item.ClaimedBy.Valid && item.Item.ClaimedBy != actorID && progress.Task.CreatedBy != actorID && !roleAllowed(role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "sample is claimed by another member")
		return
	}
	writeJSON(w, http.StatusOK, annotationItemDTO(item, uuidToString(progress.Task.AssetID), uuidToString(progress.Task.AssetVersionID)))
}

func (h *Handler) DownloadAnnotationTaskImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	itemID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "itemId"), "item_id")
	if !ok {
		return
	}
	item, err := h.annotationTasks().GetItem(r.Context(), workspaceID, progress.Task.ID, itemID)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	if item.Item.ClaimedBy.Valid && item.Item.ClaimedBy != actorID && progress.Task.CreatedBy != actorID && !roleAllowed(role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "sample is claimed by another member")
		return
	}
	if item.Item.ContentType != "image/png" && item.Item.ContentType != "image/jpeg" && item.Item.ContentType != "image/webp" {
		writeError(w, http.StatusConflict, "annotation sample type changed")
		return
	}
	if h.AssetTransfers == nil {
		assetTransferError(w, service.ErrAssetStorageDisabled)
		return
	}
	grant, err := h.AssetTransfers.AuthorizeFile(r.Context(), workspaceID, progress.Task.AssetID, progress.Task.AssetVersionID, item.Item.AssetFileID, actorID)
	if err != nil {
		assetTransferError(w, err)
		return
	}
	if grant.SHA256 != item.Item.ContentSha256 || grant.File.ContentType != item.Item.ContentType || grant.Size > 20<<20 {
		writeError(w, http.StatusConflict, "annotation sample changed after task creation")
		return
	}
	h.streamAssetFile(w, r, grant)
}

func (h *Handler) SaveAnnotationTaskDraft(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	itemID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "itemId"), "item_id")
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int64           `json:"expected_revision"`
		Annotations      json.RawMessage `json:"annotations"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || len(request.Annotations) == 0 {
		writeError(w, http.StatusBadRequest, "invalid draft body")
		return
	}
	item, err := h.annotationTasks().SaveDraft(r.Context(), workspaceID, progress.Task.ID, itemID, actorID, request.ExpectedRevision, request.Annotations)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	detail := service.AnnotationTaskItemDetail{Item: item}
	writeJSON(w, http.StatusOK, annotationItemDTO(detail, uuidToString(progress.Task.AssetID), uuidToString(progress.Task.AssetVersionID)))
}

func (h *Handler) SubmitAnnotationTaskItem(w http.ResponseWriter, r *http.Request) {
	workspaceID, actorID, role, ok := h.annotationHumanWorkspaceMember(w, r)
	if !ok {
		return
	}
	progress, ok := h.annotationTaskAccess(w, r, workspaceID, actorID, role)
	if !ok {
		return
	}
	itemID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "itemId"), "item_id")
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	item, err := h.annotationTasks().Submit(r.Context(), workspaceID, progress.Task.ID, itemID, actorID, request.ExpectedRevision)
	if err != nil {
		annotationTaskAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, annotationItemDTO(service.AnnotationTaskItemDetail{Item: item}, uuidToString(progress.Task.AssetID), uuidToString(progress.Task.AssetVersionID)))
}
