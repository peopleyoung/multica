package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

func (h *Handler) RecordAgentToolInvocationAudit(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace_id")
	if !ok || r.Header.Get("X-Actor-Source") != "task_token" {
		if ok {
			writeError(w, http.StatusForbidden, "agent tool audit requires a task credential")
		}
		return
	}
	task, ok := h.datasetRequestTask(w, r, workspaceID)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var request struct {
		ToolName   string          `json:"tool_name"`
		Input      json.RawMessage `json:"input"`
		Result     json.RawMessage `json:"result"`
		Outcome    string          `json:"outcome"`
		ErrorCode  string          `json:"error_code"`
		DurationMS int64           `json:"duration_ms"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil ||
		(request.Outcome != "succeeded" && request.Outcome != "failed" && request.Outcome != "denied" && request.Outcome != "interrupted") ||
		request.DurationMS < 0 || request.DurationMS > int64((24*time.Hour)/time.Millisecond) {
		writeError(w, http.StatusBadRequest, "invalid tool invocation audit")
		return
	}
	snapshot, err := h.Queries.GetAgentCapabilityExecutionSnapshot(r.Context(), task.ID)
	if err != nil || snapshot.WorkspaceID != workspaceID || snapshot.AgentID != task.AgentID {
		writeError(w, http.StatusForbidden, "tool is not enabled for this agent task")
		return
	}
	payload, digest, err := decodeAgentCapabilityExecutionPayload(snapshot.Entries)
	if err != nil || digest != snapshot.Digest {
		writeError(w, http.StatusForbidden, "tool capability snapshot is invalid")
		return
	}
	var entry *agentCapabilityExecutionEntry
	for index := range payload.Entries {
		candidate := &payload.Entries[index]
		if candidate.Provider == "multica" && candidate.ToolName == request.ToolName {
			candidate.snapshotID = snapshot.ID
			entry = candidate
			break
		}
	}
	if entry == nil {
		writeError(w, http.StatusForbidden, "tool is not enabled for this agent task")
		return
	}
	member, err := h.datasetTaskMember(r.Context(), workspaceID, task)
	if err != nil {
		writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
		return
	}
	bindingID, err := util.ParseUUID(entry.BindingID)
	if err != nil {
		writeError(w, http.StatusForbidden, "tool capability binding is invalid")
		return
	}
	resultDigest := ""
	if len(request.Result) > 0 && string(request.Result) != "null" {
		resultDigest = service.DigestToolInvocationPayload(request.Result)
	}
	err = service.RecordAgentToolInvocationAudit(r.Context(), h.Queries, service.AgentToolInvocationAuditInput{
		WorkspaceID: workspaceID, TaskID: task.ID, AgentID: task.AgentID, RuntimeID: task.RuntimeID,
		OriginatorUserID: member.UserID, CapabilitySnapshotID: entry.snapshotID, BindingID: bindingID,
		Provider: entry.Provider, ProviderID: entry.ProviderID, ProviderVersion: entry.ProviderVersion,
		ProviderDigest: entry.ProviderDigest, CapabilityKey: entry.CapabilityKey,
		ToolName: entry.ToolName, SchemaDigest: entry.SchemaDigest,
		InputDigest: service.DigestToolInvocationPayload(request.Input), ResultDigest: resultDigest,
		Outcome: request.Outcome, ErrorCode: request.ErrorCode, DurationMS: request.DurationMS,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record agent tool audit")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
