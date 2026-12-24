package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
)

// The daemon's end of the agent trigger.
//
// An agent calls a tool; the daemon's local MCP server turns that into this
// request; the server performs the signed hook call. The daemon never holds the
// signing secret and never talks to the plugin's endpoint, which is what keeps
// the rate limit, the circuit breaker, the `net:` destination check and the
// invocation record on one code path instead of two.
//
// Authenticated as the daemon and scoped to a claimed task, exactly like the
// rest of /api/daemon: the workspace comes from the task row, so a daemon
// cannot reach an installation in a workspace it is not running a task for.

type invokeAgentHookRequest struct {
	InstallationID string          `json:"installation_id"`
	HookKey        string          `json:"hook_key"`
	Input          json.RawMessage `json:"input,omitempty"`
}

// InvokeAgentPluginHook — POST /api/daemon/tasks/{id}/plugin-hooks
func (h *Handler) InvokeAgentPluginHook(w http.ResponseWriter, r *http.Request) {
	if !h.requirePluginsV1(w, r) {
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}

	var req invokeAgentHookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.InstallationID == "" || req.HookKey == "" {
		writeError(w, http.StatusBadRequest, "installation_id and hook_key are required")
		return
	}
	entry, err := h.agentCapabilityExecutionEntry(r.Context(), task.ID, parseUUID(workspaceID), task.AgentID, req.InstallationID, req.HookKey, "")
	if err != nil || entry.Provider != "plugin_hook" {
		writeError(w, http.StatusForbidden, "this tool is not enabled for the agent")
		return
	}
	manifest, err := service.ParseInstallationManifest(db.PluginInstallation{Manifest: entry.ProviderManifest})
	if err != nil {
		writeError(w, http.StatusConflict, "the claimed Plugin manifest is invalid")
		return
	}
	var hook plugincontract.Hook
	var hookSchemaDigest string
	for _, candidate := range manifest.Contributes.Hooks {
		if candidate.Key == req.HookKey && service.HookAllowsTrigger(candidate, "agent") {
			hook = candidate
			hookSchemaDigest = service.PluginSchemaDigest(candidate.InputSchema)
			break
		}
	}
	if hookSchemaDigest == "" || hookSchemaDigest != entry.SchemaDigest || service.PluginToolName(manifest.Key, req.HookKey) != entry.ToolName {
		writeError(w, http.StatusForbidden, "the claimed tool schema is unavailable")
		return
	}
	started := time.Now()
	auditActor := datasetToolActor{workspaceID: parseUUID(workspaceID), task: task, entry: entry}

	var managedAsset *plugincontract.ManagedAssetInvocation
	var managedExecution service.PluginDataOperationExecution
	if len(hook.ManagedAssets) > 0 {
		managedTool, ok := hook.ManagedAssetTool("")
		if !ok || h.DataOperations == nil || h.PluginService == nil {
			writeError(w, http.StatusForbidden, "managed asset tools are unavailable")
			return
		}
		assetInput, ok := parseManagedAssetInput(req.Input, managedTool)
		if !ok {
			writeError(w, http.StatusBadRequest, "managed asset arguments are invalid")
			return
		}
		member, memberErr := h.datasetTaskMember(r.Context(), parseUUID(workspaceID), task)
		if memberErr != nil {
			writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
			return
		}
		managedExecution = service.PluginDataOperationExecution{
			CapabilitySnapshotID:        entry.snapshotID.String(),
			BindingID:                   entry.BindingID,
			BindingRevision:             entry.BindingRevision,
			BindingRevocationGeneration: entry.BindingRevocationGeneration,
			RequiredScopes:              entry.RequiredScopes,
			AuthorizationGeneration:     entry.AuthorizationGeneration,
			AgentID:                     task.AgentID.String(),
			Provider:                    entry.Provider,
			ProviderID:                  entry.ProviderID,
			InstallationID:              entry.InstallationID,
			InstallationVersion:         entry.ProviderVersion,
			ManifestDigest:              entry.ProviderDigest,
			SchemaDigest:                entry.SchemaDigest,
			CapabilityKey:               entry.CapabilityKey,
			ToolName:                    entry.ToolName,
			Mode:                        managedTool.Mode,
			Result:                      managedTool.Result,
		}
		invocation, beginErr := h.DataOperations.BeginPluginDataOperation(r.Context(), service.PluginDataOperationInput{
			DataOperationInput: service.DataOperationInput{
				WorkspaceID: parseUUID(workspaceID), ActorID: member.UserID, AssetID: assetInput.AssetID,
				VersionID: assetInput.VersionID, FileIDs: assetInput.FileIDs, Options: req.Input,
				IdempotencyKey: assetInput.IdempotencyKey,
				Origin:         service.DatasetToolOrigin{AgentTaskID: task.ID, CapabilitySnapshotID: entry.snapshotID},
			},
			Execution: managedExecution,
			APIBase:   h.PluginService.CallbackBaseURL,
		}, h.authorizePluginDataOperation)
		if beginErr != nil {
			dataOperationAPIError(w, beginErr)
			return
		}
		managedAsset = &invocation
	}
	if managedAsset != nil && managedAsset.Grant == nil {
		result := service.HookResult{Status: "ok", HookKey: req.HookKey, Trigger: "agent", Attempts: 1}
		result.Output, _ = json.Marshal(managedAsset.Run)
		h.recordDatasetToolAudit(r.Context(), auditActor, entry.ToolName, req.Input, result.Output, nil, started)
		writeJSON(w, http.StatusOK, result)
		return
	}

	result, err := h.PluginService.InvokeAgentHookWithManagedAsset(
		r.Context(), req.InstallationID, req.HookKey, task.AgentID, req.Input, entry.ProviderManifest, managedAsset)
	if managedAsset != nil {
		confirmed := err == nil
		if managedAsset.Run != nil {
			if runID, parseErr := util.ParseUUID(managedAsset.Run.ID); parseErr == nil {
				run, dispatchErr := h.DataOperations.PluginDataOperationDispatchResult(r.Context(), parseUUID(workspaceID), runID, task.ID, managedExecution, confirmed)
				if dispatchErr == nil {
					result.Output, _ = json.Marshal(run)
				} else if err == nil {
					err = dispatchErr
				}
			}
		}
	}
	if err != nil {
		h.recordDatasetToolAudit(r.Context(), auditActor, entry.ToolName, req.Input, result.Output, err, started)
		// 200 with an error body, deliberately.
		//
		// The daemon turns this into a tool ERROR, and a tool error is
		// something the agent reads and works around. A transport-level failure
		// would instead look to the daemon like the broker itself is broken,
		// which is how one unreachable plugin endpoint ends up failing the
		// whole task — the outcome acceptance criterion 3 forbids.
		writeJSON(w, http.StatusOK, map[string]any{
			"status": result.Status,
			"error":  result.Error,
		})
		return
	}
	h.recordDatasetToolAudit(r.Context(), auditActor, entry.ToolName, req.Input, result.Output, nil, started)
	writeJSON(w, http.StatusOK, result)
}
