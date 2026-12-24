package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type agentToolInvocationAuditResponse struct {
	ID               string `json:"id"`
	TaskID           string `json:"task_id"`
	OriginatorUserID string `json:"originator_user_id"`
	Provider         string `json:"provider"`
	ProviderID       string `json:"provider_id"`
	ProviderVersion  string `json:"provider_version"`
	CapabilityKey    string `json:"capability_key"`
	ToolName         string `json:"tool_name"`
	InputDigest      string `json:"input_digest"`
	ResultDigest     string `json:"result_digest"`
	Outcome          string `json:"outcome"`
	ErrorCode        string `json:"error_code"`
	DurationMS       int64  `json:"duration_ms"`
	CreatedAt        string `json:"created_at"`
}

func (h *Handler) ListAgentToolInvocationAudit(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	if _, ok := h.workspaceMember(w, r, util.UUIDToString(agent.WorkspaceID)); !ok {
		return
	}

	limit := int32(50)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = int32(parsed)
	}
	var cursor pgtype.UUID
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		parsed, ok := parseUUIDOrBadRequest(w, raw, "cursor")
		if !ok {
			return
		}
		cursor = parsed
	}
	rows, err := h.Queries.ListAgentToolInvocationAuditForAgent(r.Context(), db.ListAgentToolInvocationAuditForAgentParams{
		WorkspaceID: agent.WorkspaceID, AgentID: agent.ID, CursorID: cursor, PageLimit: limit + 1,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load agent tool invocation audit")
		return
	}
	var nextCursor string
	if len(rows) > int(limit) {
		nextCursor = util.UUIDToString(rows[limit-1].ID)
		rows = rows[:limit]
	}
	items := make([]agentToolInvocationAuditResponse, 0, len(rows))
	for _, row := range rows {
		items = append(items, agentToolInvocationAuditResponse{
			ID: util.UUIDToString(row.ID), TaskID: util.UUIDToString(row.TaskID),
			OriginatorUserID: util.UUIDToString(row.OriginatorUserID), Provider: row.Provider,
			ProviderID: row.ProviderID, ProviderVersion: row.ProviderVersion, CapabilityKey: row.CapabilityKey,
			ToolName: row.ToolName, Outcome: row.Outcome, ErrorCode: row.ErrorCode,
			InputDigest: row.InputDigest,
			DurationMS:  row.DurationMs, CreatedAt: row.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		})
		if row.ResultDigest.Valid {
			items[len(items)-1].ResultDigest = row.ResultDigest.String
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nextCursor})
}
