package handler

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/harness"
	pa "github.com/multica-ai/multica/server/pkg/preannotation"
)

// HarnessReadAttachment authorizes each input or download against the current
// claim. Only inline inputs travel in JSON. Downloads never expose storage URLs.
func (h *Handler) HarnessReadAttachment(w http.ResponseWriter, r *http.Request) {
	var req harness.AttachmentRequest
	if !decodeNativeSessionRequest(w, r, &req) {
		return
	}
	if req.Mode != "" && req.Mode != harness.AttachmentInput && req.Mode != harness.AttachmentDownload {
		writeError(w, 400, "invalid attachment mode")
		return
	}
	task, err := h.loadHarnessRun(r, chi.URLParam(r, "taskId"), req.Claim)
	if err != nil {
		writeError(w, 403, "run attachment authorization failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	batch, err := pa.TaskBatch(task.Context)
	if err != nil || (batch != nil && req.Mode == harness.AttachmentDownload) {
		writeError(w, 403, "run attachment unavailable")
		return
	}
	if batch != nil {
		att, data, err := h.nativePreannotationAttachment(r, task, req.ID)
		if err != nil {
			writeError(w, 403, "run attachment unavailable")
			return
		}
		writeJSON(w, 200, harness.Attachment{ID: req.ID, Filename: att.Filename, ContentType: att.ContentType, Data: data})
		return
	}
	att, err := h.nativeAttachmentRecord(r, task, req.ID)
	if err != nil {
		writeError(w, 403, "run attachment unavailable")
		return
	}
	h.serveHarnessAttachment(w, r, att, req)
}

func (h *Handler) serveHarnessAttachment(w http.ResponseWriter, r *http.Request, att db.Attachment, req harness.AttachmentRequest) {
	if att.SizeBytes < 0 || att.SizeBytes > maxUploadSize {
		writeError(w, 413, "attachment exceeds upload limit")
		return
	}
	out := harness.Attachment{ID: req.ID, Filename: att.Filename, ContentType: att.ContentType}
	if req.Mode == harness.AttachmentInput && !strings.HasPrefix(strings.ToLower(att.ContentType), "image/") &&
		(!harness.InlineTextType(att.ContentType) || att.SizeBytes > harness.MaxInlineTextBytes) {
		out.DownloadOnly = true
		writeJSON(w, 200, out)
		return
	}
	limit := nativeAttachmentByteLimit(att.ContentType)
	if req.Mode != harness.AttachmentDownload && att.SizeBytes > limit {
		writeError(w, 413, "attachment exceeds inline read limit")
		return
	}
	reader, err := h.Storage.GetReader(r.Context(), h.Storage.KeyFromURL(att.Url))
	if err != nil {
		writeError(w, 404, "run attachment unavailable")
		return
	}
	defer reader.Close()
	if req.Mode == harness.AttachmentDownload {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("X-Multica-Attachment-Content-Type", att.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(att.SizeBytes, 10))
		w.WriteHeader(200)
		if _, err := io.CopyN(w, reader, att.SizeBytes); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	out.Data, err = readNativeAttachmentData(reader, limit)
	if errors.Is(err, errNativeAttachmentTooLarge) {
		writeError(w, 413, "attachment exceeds inline read limit")
		return
	}
	if err != nil {
		writeError(w, 500, "run attachment read failed")
		return
	}
	writeJSON(w, 200, out)
}
