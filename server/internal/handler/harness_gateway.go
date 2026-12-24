package handler

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/harness"
	"github.com/multica-ai/multica/server/pkg/llm"
)

type nativeAuthorizationDisposition uint8

const (
	nativeAuthorizationDenied nativeAuthorizationDisposition = iota + 1
	nativeAuthorizationUnavailable
)

type nativeAuthorizationError struct {
	disposition nativeAuthorizationDisposition
	stage       string
	err         error
}

func (e *nativeAuthorizationError) Error() string { return e.err.Error() }
func (e *nativeAuthorizationError) Unwrap() error { return e.err }

func nativeAuthorizationQueryError(stage string, err error, deniedMessage string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return &nativeAuthorizationError{disposition: nativeAuthorizationDenied, stage: stage, err: errors.New(deniedMessage)}
	}
	return &nativeAuthorizationError{disposition: nativeAuthorizationUnavailable, stage: stage, err: err}
}

func nativeAuthorizationDeniedError(stage, message string) error {
	return &nativeAuthorizationError{disposition: nativeAuthorizationDenied, stage: stage, err: errors.New(message)}
}

func (h *Handler) validateNativeAgentModel(w http.ResponseWriter, r *http.Request, workspace pgtype.UUID, provider, model string) bool {
	if provider != "native" || model == "" {
		return true
	}
	if _, err := h.workspaceModelClient(r.Context(), workspace, model); err != nil {
		writeError(w, http.StatusBadRequest, "select an enabled model from this workspace")
		return false
	}
	return true
}

// NativeModelConfig exposes capabilities only, never endpoint or credentials.
func (h *Handler) NativeModelConfig(w http.ResponseWriter, r *http.Request) {
	if middleware.DaemonWorkspaceIDFromContext(r.Context()) == "" && r.Header.Get("X-User-ID") == "" {
		writeError(w, http.StatusUnauthorized, "daemon authentication required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	client := h.LLM
	workspace := middleware.DaemonWorkspaceIDFromContext(r.Context())
	if taskID := r.URL.Query().Get("task_id"); taskID != "" {
		id, ok := parseUUIDOrBadRequest(w, taskID, "task_id")
		if !ok {
			return
		}
		task, err := h.Queries.GetAgentTask(r.Context(), id)
		if err != nil {
			writeError(w, 403, "native run authorization failed")
			return
		}
		claim := harness.Claim{Attempt: task.Attempt, DispatchedAt: task.DispatchedAt.Time.Format(time.RFC3339Nano)}
		if _, err = h.loadHarnessRun(r, taskID, claim); err != nil {
			writeError(w, 403, "native run authorization failed")
			return
		}
		client, err = h.nativeTaskModel(r.Context(), task)
		if err != nil {
			writeError(w, 503, "selected model is unavailable")
			return
		}
	} else if workspace != "" {
		var err error
		client, err = h.workspaceModelClient(r.Context(), parseUUID(workspace), "")
		if err != nil {
			writeError(w, 503, "default model is unavailable")
			return
		}
	}
	caps, err := client.NativeCapabilities()
	writeJSON(w, 200, llm.Deployment{Configured: err == nil, Model: client.DefaultModel(), Capabilities: caps, ContextKey: client.ContextKey()})
}

// loadHarnessRun deliberately avoids membership/runtime/auth caches:
// a paid model step must still belong to this daemon and claim generation now.
func (h *Handler) loadHarnessRun(r *http.Request, taskID string, req harness.Claim) (db.AgentTaskQueue, error) {
	ctx := r.Context()
	workspace := middleware.DaemonWorkspaceIDFromContext(ctx)
	daemonID := middleware.DaemonIDFromContext(ctx)
	if workspace == "" || daemonID == "" {
		return db.AgentTaskQueue{}, errors.New("daemon token required")
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(token, "mdt_") {
		return db.AgentTaskQueue{}, errors.New("daemon token required")
	}
	credential, err := h.Queries.GetDaemonTokenByHash(ctx, auth.HashToken(token))
	if err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationQueryError("credential", err, "daemon credential no longer valid")
	}
	if uuidToString(credential.WorkspaceID) != workspace || credential.DaemonID != daemonID {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("credential", "daemon credential no longer valid")
	}
	taskUUID, err := util.ParseUUID(taskID)
	if err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("task_claim", "run is unavailable")
	}
	task, err := h.Queries.GetAgentTask(ctx, taskUUID)
	if err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationQueryError("task_claim", err, "run is unavailable")
	}
	dispatched, err := time.Parse(time.RFC3339Nano, req.DispatchedAt)
	if err != nil || task.Status != "running" || task.Attempt != req.Attempt || !task.DispatchedAt.Valid || !task.DispatchedAt.Time.Equal(dispatched) || !task.RuntimeID.Valid {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("task_claim", "run is not an active claim")
	}
	runtime, err := h.Queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: task.RuntimeID, WorkspaceID: credential.WorkspaceID})
	if err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationQueryError("runtime", err, "run is not owned by this native runtime")
	}
	if runtime.Provider != "native" || !runtime.DaemonID.Valid || runtime.DaemonID.String != daemonID || runtime.Status != "online" || !runtimeHasCapability(runtime.Metadata, "deepseek-harness-v1") {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("runtime", "run is not owned by this native runtime")
	}
	if _, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: runtime.OwnerID, WorkspaceID: credential.WorkspaceID}); err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationQueryError("membership", err, "runtime owner is no longer a member")
	}
	agent, err := h.Queries.GetAgent(ctx, task.AgentID)
	if err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationQueryError("agent", err, "agent is unavailable")
	}
	if agent.WorkspaceID != credential.WorkspaceID || agent.ArchivedAt.Valid || agent.RuntimeID != task.RuntimeID {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("agent", "agent is unavailable")
	}
	resolved, err := h.TaskService.ResolveTaskWorkspaceIDChecked(ctx, task)
	if err != nil {
		return db.AgentTaskQueue{}, &nativeAuthorizationError{disposition: nativeAuthorizationUnavailable, stage: "scope", err: err}
	}
	if resolved == "" || resolved != workspace {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("scope", "run workspace is unavailable")
	}
	if err := h.authorizePreannotationTask(r, task); err != nil {
		return db.AgentTaskQueue{}, nativeAuthorizationDeniedError("preannotation", err.Error())
	}
	return task, nil
}

func (h *Handler) HarnessModelProxy(w http.ResponseWriter, r *http.Request) {
	attempt, err := strconv.ParseInt(chi.URLParam(r, "attempt"), 10, 32)
	if err != nil {
		writeError(w, 400, "invalid attempt")
		return
	}
	task, err := h.loadHarnessRun(r, chi.URLParam(r, "taskId"), harness.Claim{Attempt: int32(attempt), DispatchedAt: chi.URLParam(r, "dispatch")})
	if err != nil {
		var failure *nativeAuthorizationError
		status := http.StatusForbidden
		if errors.As(err, &failure) && failure.disposition == nativeAuthorizationUnavailable {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, "Harness run authorization unavailable")
		return
	}
	client, err := h.nativeTaskModel(r.Context(), task)
	if err != nil {
		writeError(w, 503, "run model unavailable")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, llm.MaxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHarnessRequestTooLarge(w)
			return
		}
		writeError(w, 400, "invalid model request")
		return
	}
	ctx := llm.WithCallScope(r.Context(), llm.CallScope{TaskID: uuidToString(task.ID), WorkspaceID: middleware.DaemonWorkspaceIDFromContext(r.Context()), Purpose: "execution"})
	response, err := client.Forward(ctx, chi.URLParam(r, "*"), raw)
	if err != nil {
		if errors.Is(err, llm.ErrRequestTooLarge) {
			writeHarnessRequestTooLarge(w)
			return
		}
		if errors.Is(err, llm.ErrUploadTimeout) {
			slog.Warn("model request upload timed out", "task_id", uuidToString(task.ID), "request_bytes", len(raw))
			writeHarnessUploadTimeout(w)
			return
		}
		if errors.Is(err, llm.ErrTransport) {
			kind := llm.TransportFailureKind(err)
			slog.Warn("model request transport failed", "task_id", uuidToString(task.ID), "request_id", chimw.GetReqID(ctx), "request_bytes", len(raw), "stage", "upstream_request", "kind", kind)
			if r.Context().Err() != nil {
				return
			}
			if kind == "timeout" {
				writeHarnessRequestTimeout(w)
			} else {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{
					"type": "server_error", "code": "model_transport_error",
					"message": "model service connection failed before a response was received",
				}})
			}
			return
		}
		status := http.StatusBadRequest
		if errors.Is(err, llm.ErrQuotaExceeded) {
			status = 429
		} else if errors.Is(err, llm.ErrAdmissionUnavailable) {
			status = 503
		}
		writeError(w, status, "model request could not be forwarded")
		return
	}
	if response.StatusCode == http.StatusRequestTimeout {
		// Some gateways label HTTP 408 as invalid_request_error. Forwarding that
		// body makes the official adapter classify a transport timeout as invalid.
		response.Body.Close()
		slog.Warn("model service request timed out", "task_id", uuidToString(task.ID), "request_id", chimw.GetReqID(ctx), "request_bytes", len(raw), "stage", "upstream_response", "upstream_status", response.StatusCode)
		writeHarnessRequestTimeout(w)
		return
	}
	if err := llm.CopyProxyResponse(w, response); err != nil {
		slog.Warn("model response forwarding failed", "task_id", uuidToString(task.ID), "request_id", chimw.GetReqID(ctx), "stage", "response_stream", "kind", llm.TransportFailureKind(err))
	}
}

func writeHarnessRequestTimeout(w http.ResponseWriter) {
	writeJSON(w, http.StatusRequestTimeout, map[string]any{"error": map[string]string{
		"type": "request_timeout", "code": "model_request_timeout",
		"message": "model service request timed out before a response was received",
	}})
}

func writeHarnessUploadTimeout(w http.ResponseWriter) {
	w.Header().Set("X-Should-Retry", "false")
	writeJSON(w, http.StatusRequestTimeout, map[string]any{"error": map[string]string{
		"type": "request_timeout", "code": "model_upload_timeout",
		"message": "model upload timed out before transmission completed; check the upload link to the model service",
	}})
}

func writeHarnessRequestTooLarge(w http.ResponseWriter) {
	w.Header().Set("X-Should-Retry", "false")
	writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("model request exceeds the %d MiB limit; reduce the conversation payload before retrying", llm.MaxRequestBytes>>20))
}
