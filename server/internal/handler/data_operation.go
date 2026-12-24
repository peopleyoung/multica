package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

type createDataOperationRequest struct {
	AssetID        string          `json:"asset_id"`
	AssetVersionID string          `json:"asset_version_id"`
	FileIDs        []string        `json:"file_ids"`
	Operation      string          `json:"operation"`
	Options        json.RawMessage `json:"options"`
	IdempotencyKey string          `json:"idempotency_key"`
}

func dataOperationAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrDataOperationInvalid):
		writeError(w, http.StatusBadRequest, "invalid data operation input")
	case errors.Is(err, service.ErrDataOperationConflict), errors.Is(err, service.ErrAssetConflict):
		writeError(w, http.StatusConflict, "data operation or source asset changed; reload before retrying")
	case errors.Is(err, service.ErrDataOperationDenied):
		writeError(w, http.StatusForbidden, "data operation access denied")
	case errors.Is(err, service.ErrAssetQuota):
		writeError(w, http.StatusConflict, "data operation exceeds the configured input or storage limit")
	case errors.Is(err, service.ErrAssetStorageDisabled):
		writeError(w, http.StatusServiceUnavailable, "asset storage is unavailable")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, "data operation or asset not found")
	default:
		writeError(w, http.StatusInternalServerError, "data operation failed")
	}
}

func (h *Handler) dataOperations() *service.DataOperationService {
	return h.DataOperations
}

func (h *Handler) CreateDataOperation(w http.ResponseWriter, r *http.Request) {
	if h.dataOperations() == nil {
		dataOperationAPIError(w, service.ErrAssetStorageDisabled)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request createDataOperationRequest
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	toolName := "multica_start_data_operation"
	if request.Operation == "inspect" {
		toolName = "multica_inspect_dataset"
	}
	actor, ok := h.datasetOperationActor(w, r, toolName)
	if !ok {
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
	operation, err := h.dataOperations().Create(r.Context(), service.DataOperationInput{
		WorkspaceID: actor.workspaceID, ActorID: actor.memberID, AssetID: assetID, VersionID: versionID, Origin: actor.origin,
		FileIDs: fileIDs, Operation: request.Operation, Options: request.Options,
		IdempotencyKey: request.IdempotencyKey,
	})
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, operation)
}

func (h *Handler) PreviewDataOperation(w http.ResponseWriter, r *http.Request) {
	if h.dataOperations() == nil {
		dataOperationAPIError(w, service.ErrAssetStorageDisabled)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request struct {
		AssetID        string          `json:"asset_id"`
		AssetVersionID string          `json:"asset_version_id"`
		FileIDs        []string        `json:"file_ids"`
		Operation      string          `json:"operation"`
		Options        json.RawMessage `json:"options"`
	}
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	actor, ok := h.datasetOperationActor(w, r, "multica_preview_data_operation")
	if !ok {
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
	preview, err := h.dataOperations().Preview(r.Context(), service.DataOperationPreviewInput{
		WorkspaceID: actor.workspaceID, ActorID: actor.memberID, AssetID: assetID, VersionID: versionID,
		FileIDs: fileIDs, Operation: request.Operation, Options: request.Options,
	})
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (h *Handler) GetDataOperation(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.datasetOperationActor(w, r, "multica_get_data_operation")
	if !ok {
		return
	}
	operationID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "runId"), "run_id")
	if !ok {
		return
	}
	if h.dataOperations() == nil {
		dataOperationAPIError(w, service.ErrAssetStorageDisabled)
		return
	}
	operation, err := h.dataOperations().Get(r.Context(), actor.workspaceID, operationID, actor.memberID, actor.role)
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, operation)
}

func (h *Handler) PauseDataOperation(w http.ResponseWriter, r *http.Request) {
	h.controlDataOperation(w, r, "pause")
}

func (h *Handler) ResumeDataOperation(w http.ResponseWriter, r *http.Request) {
	h.controlDataOperation(w, r, "resume")
}

func (h *Handler) CancelDataOperation(w http.ResponseWriter, r *http.Request) {
	h.controlDataOperation(w, r, "cancel")
}

func (h *Handler) controlDataOperation(w http.ResponseWriter, r *http.Request, action string) {
	actor, ok := h.datasetOperationActor(w, r, "multica_control_data_operation")
	if !ok {
		return
	}
	operationID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "runId"), "run_id")
	if !ok {
		return
	}
	if h.dataOperations() == nil {
		dataOperationAPIError(w, service.ErrAssetStorageDisabled)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if err := decoder.Decode(&request); err != nil || request.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	var operation service.DataOperationResponse
	var err error
	switch action {
	case "pause":
		operation, err = h.dataOperations().Pause(r.Context(), actor.workspaceID, operationID, actor.memberID, actor.role, request.ExpectedRevision)
	case "resume":
		operation, err = h.dataOperations().Resume(r.Context(), actor.workspaceID, operationID, actor.memberID, actor.role, request.ExpectedRevision)
	case "cancel":
		operation, err = h.dataOperations().Cancel(r.Context(), actor.workspaceID, operationID, actor.memberID, actor.role, request.ExpectedRevision)
	default:
		writeError(w, http.StatusBadRequest, "unknown data operation action")
		return
	}
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, operation)
}
