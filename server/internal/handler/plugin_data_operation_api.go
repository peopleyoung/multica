package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
	publicapiv1 "github.com/multica-ai/multica/server/pkg/publicapi/v1"
)

func pluginDataOperationError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := http.StatusInternalServerError, "internal_error", "managed asset operation failed"
	switch {
	case errors.Is(err, service.ErrDataOperationInvalid):
		status, code, message = http.StatusBadRequest, "invalid_request", "managed asset request is invalid"
	case errors.Is(err, service.ErrDataOperationConflict) || errors.Is(err, service.ErrAssetConflict):
		status, code, message = http.StatusConflict, "conflict", "managed asset operation changed"
	case errors.Is(err, service.ErrDataOperationDenied):
		status, code, message = http.StatusForbidden, "forbidden", "managed asset operation is not authorized"
	case errors.Is(err, service.ErrAssetQuota):
		status, code, message = http.StatusInsufficientStorage, "quota_exceeded", "managed asset operation exceeds its quota"
	case errors.Is(err, service.ErrAssetStorageDisabled):
		status, code, message = http.StatusServiceUnavailable, "storage_unavailable", "asset storage is unavailable"
	case errors.Is(err, pgx.ErrNoRows):
		status, code, message = http.StatusNotFound, "not_found", "managed asset operation was not found"
	}
	publicapiv1.WriteProblem(w, r, status, code, message)
}

func (h *Handler) pluginDataOperationAccess(w http.ResponseWriter, r *http.Request) (*service.PluginDataOperationAccess, bool) {
	if !h.requirePluginActionV1(w, r) || h.DataOperations == nil {
		if h.DataOperations == nil {
			pluginDataOperationError(w, r, service.ErrAssetStorageDisabled)
		}
		return nil, false
	}
	token := middleware.BearerToken(r)
	if !strings.HasPrefix(token, plugincontract.ManagedAssetTokenPrefix) {
		publicapiv1.WriteProblem(w, r, http.StatusUnauthorized, "managed_asset_bearer_required", "managed asset bearer token required")
		return nil, false
	}
	workspaceID, err := util.ParseUUID(chi.URLParam(r, "workspaceId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return nil, false
	}
	runID, err := util.ParseUUID(chi.URLParam(r, "runId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return nil, false
	}
	access, err := h.DataOperations.OpenPluginDataOperation(r.Context(), workspaceID, runID, token, h.authorizePluginDataOperation)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return nil, false
	}
	return access, true
}

func (h *Handler) GetPluginDataOperation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	result, err := access.State(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) GetPluginDataOperationSource(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	source, err := access.Source(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, source)
}

func (h *Handler) GetPluginDataOperationSourceFile(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	fileID, err := util.ParseUUID(chi.URLParam(r, "fileId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	grant, err := access.SourceFile(r.Context(), fileID)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	span, partial, valid := pluginByteRange(r, grant.Size)
	if !valid {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(grant.Size, 10))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	reader, err := h.DataOperations.Transfers.OpenFile(r.Context(), grant, span)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", grant.File.ContentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(spanLength(grant.Size, span), 10))
	w.Header().Set("X-Asset-SHA256", grant.SHA256)
	if partial {
		start := span.Offset
		end := start + span.Length - 1
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(grant.Size, 10))
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = io.Copy(w, reader)
}

func (h *Handler) RenewPluginDataOperation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	expires, err := access.Renew(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"expires_at": expires})
}

func (h *Handler) DeclarePluginDataOperationOutput(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var request struct {
		Files []service.AssetFileInput `json:"files"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	output, err := access.DeclareOutput(r.Context(), request.Files)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, output)
}

func (h *Handler) ReservePluginDataOperationOutputUpload(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	fileID, err := util.ParseUUID(chi.URLParam(r, "fileId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	transfers, run, err := access.OutputTransfers(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	var request service.AssetUploadInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || request.FileID != fileID.String() {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	state, err := transfers.Reserve(r.Context(), run.WorkspaceID, run.AssetID, run.OutputVersionID, run.CreatedBy, request)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, state)
}

func (h *Handler) StartPluginDataOperationUpload(w http.ResponseWriter, r *http.Request) {
	h.withPluginDataOperationUpload(w, r, func(transfers *service.AssetTransferService, run pluginDataOperationRun, upload pgtype.UUID) (any, error) {
		return transfers.Initialize(r.Context(), run.WorkspaceID, upload, run.CreatedBy)
	})
}

func (h *Handler) CompletePluginDataOperationUpload(w http.ResponseWriter, r *http.Request) {
	h.withPluginDataOperationUpload(w, r, func(transfers *service.AssetTransferService, run pluginDataOperationRun, upload pgtype.UUID) (any, error) {
		return transfers.Complete(r.Context(), run.WorkspaceID, upload, run.CreatedBy)
	})
}

func (h *Handler) CancelPluginDataOperationUpload(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	transfers, run, err := access.OutputTransfers(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	upload, err := util.ParseUUID(chi.URLParam(r, "uploadId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	if err := transfers.Cancel(r.Context(), run.WorkspaceID, upload, run.CreatedBy); err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) PutPluginDataOperationUploadPart(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	transfers, run, err := access.OutputTransfers(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	upload, err := util.ParseUUID(chi.URLParam(r, "uploadId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	part, err := strconv.ParseInt(chi.URLParam(r, "partNumber"), 10, 32)
	if err != nil || part < 1 {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	err = transfers.PutPart(r.Context(), run.WorkspaceID, upload, run.CreatedBy, int32(part), assetstore.ObjectSpec{Size: r.ContentLength, SHA256: r.Header.Get("X-Asset-Part-SHA256")}, r.Body)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) FinishPluginDataOperation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, service.MaxPluginDataOperationReport)
	var report json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	result, err := access.Finish(r.Context(), report)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) CancelPluginDataOperation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	var request struct {
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&request) != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	result, err := access.Cancel(r.Context(), request.ExpectedRevision)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type pluginDataOperationRun struct {
	WorkspaceID pgtype.UUID
	CreatedBy   pgtype.UUID
}

func (h *Handler) withPluginDataOperationUpload(w http.ResponseWriter, r *http.Request, fn func(*service.AssetTransferService, pluginDataOperationRun, pgtype.UUID) (any, error)) {
	access, ok := h.pluginDataOperationAccess(w, r)
	if !ok {
		return
	}
	transfers, rawRun, err := access.OutputTransfers(r.Context())
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	upload, err := util.ParseUUID(chi.URLParam(r, "uploadId"))
	if err != nil {
		pluginDataOperationError(w, r, service.ErrDataOperationInvalid)
		return
	}
	value, err := fn(transfers, pluginDataOperationRun{WorkspaceID: rawRun.WorkspaceID, CreatedBy: rawRun.CreatedBy}, upload)
	if err != nil {
		pluginDataOperationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func pluginByteRange(r *http.Request, size int64) (*assetstore.ByteRange, bool, bool) {
	raw := strings.TrimSpace(r.Header.Get("Range"))
	if raw == "" {
		return &assetstore.ByteRange{Offset: 0, Length: size}, false, true
	}
	if !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw[6:], ",") {
		return nil, false, false
	}
	parts := strings.SplitN(raw[6:], "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return nil, false, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return nil, false, false
	}
	end := size - 1
	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return nil, false, false
		}
		if end >= size {
			end = size - 1
		}
	}
	return &assetstore.ByteRange{Offset: start, Length: end - start + 1}, true, true
}

func spanLength(size int64, span *assetstore.ByteRange) int64 {
	if span == nil {
		return size
	}
	return span.Length
}
