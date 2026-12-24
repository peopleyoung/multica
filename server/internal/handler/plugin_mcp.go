package handler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

// Admin approval for an mcp-transport hook.
//
// Discovery is read-only and adopts nothing. Approval is the grant, and it pins
// the tools by schema digest — because an MCP server, unlike an http endpoint,
// decides its own tool list at runtime and can change it after the
// administrator read the manifest.

type pluginMCPToolResponse struct {
	Name                string          `json:"name"`
	Description         string          `json:"description"`
	SchemaDigest        string          `json:"schema_digest"`
	ManagedAssets       json.RawMessage `json:"managed_assets,omitempty"`
	ManagedAssetsDigest string          `json:"managed_assets_digest,omitempty"`
	RequiresTools       []string        `json:"requires_tools,omitempty"`
	RequiredScopes      []string        `json:"required_scopes,omitempty"`
	Approved            bool            `json:"approved"`
	// Drifted marks a tool that IS approved but whose schema no longer matches.
	// Surfaced rather than silently re-approved: the administrator approved a
	// specific shape, and a changed one is a new decision.
	Drifted bool `json:"drifted,omitempty"`
}

type pluginMCPToolListResponse struct {
	Tools                   []pluginMCPToolResponse `json:"tools"`
	InstallationVersion     string                  `json:"installation_version"`
	ManifestDigest          string                  `json:"manifest_digest"`
	AuthorizationGeneration int64                   `json:"authorization_generation"`
}

// ListPluginMCPTools — GET /api/workspaces/{id}/plugins/{installationId}/mcp/{hookKey}/tools
func (h *Handler) ListPluginMCPTools(w http.ResponseWriter, r *http.Request) {
	installation, ok := h.pluginInstallationFromURL(w, r)
	if !ok {
		return
	}
	hookKey := chi.URLParam(r, "hookKey")

	discovered, err := h.PluginService.DiscoverMCPHookTools(r.Context(), installation, hookKey)
	if err != nil {
		writePluginError(w, err, "failed to reach the Plugin's MCP server")
		return
	}
	approved := h.PluginService.ApprovedMCPTools(installation, hookKey)

	items := make([]pluginMCPToolResponse, 0, len(discovered))
	for _, tool := range discovered {
		pinned, isApproved := approved[tool.Name]
		items = append(items, pluginMCPToolResponse{
			Name:                tool.Name,
			Description:         tool.Description,
			SchemaDigest:        tool.SchemaDigest,
			ManagedAssets:       tool.ManagedAssets,
			ManagedAssetsDigest: managedAssetsDigest(tool.ManagedAssets),
			RequiresTools:       managedAssetToolDependenciesFromRemote(tool),
			RequiredScopes:      managedAssetScopesFromRemote(tool),
			Approved:            isApproved,
			Drifted:             isApproved && (pinned.SchemaDigest != tool.SchemaDigest || !bytes.Equal(pinned.ManagedAssets, tool.ManagedAssets)),
		})
	}
	writeJSON(w, http.StatusOK, pluginMCPToolListResponse{
		Tools: items, InstallationVersion: installation.Version,
		ManifestDigest:          service.PluginManifestDigest(installation.Manifest),
		AuthorizationGeneration: installation.AuthorizationGeneration,
	})
}

type approvePluginMCPToolsRequest struct {
	// Tools is the complete approved set, not a delta. An administrator
	// removing one is the same request shape as adding one, so there is no way
	// to think you revoked something and have it stay.
	Tools                           []string          `json:"tools"`
	SchemaDigests                   map[string]string `json:"schema_digests"`
	ManagedAssetsDigests            map[string]string `json:"managed_assets_digests"`
	ExpectedInstallationVersion     string            `json:"expected_installation_version"`
	ExpectedManifestDigest          string            `json:"expected_manifest_digest"`
	ExpectedAuthorizationGeneration *int64            `json:"expected_authorization_generation"`
}

// ApprovePluginMCPTools — PUT /api/workspaces/{id}/plugins/{installationId}/mcp/{hookKey}/tools
func (h *Handler) ApprovePluginMCPTools(w http.ResponseWriter, r *http.Request) {
	installation, ok := h.pluginInstallationFromURL(w, r)
	if !ok {
		return
	}
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	parsedUserID, ok := parseUUIDOrBadRequest(w, userID, "user_id")
	if !ok {
		return
	}

	var req approvePluginMCPToolsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ExpectedInstallationVersion != installation.Version ||
		req.ExpectedManifestDigest != service.PluginManifestDigest(installation.Manifest) ||
		req.ExpectedAuthorizationGeneration == nil ||
		*req.ExpectedAuthorizationGeneration != installation.AuthorizationGeneration {
		writeError(w, http.StatusConflict, "the Plugin changed while its MCP tools were being reviewed; rediscover the tools before saving")
		return
	}

	updated, err := h.PluginService.ApproveMCPHookTools(
		r.Context(), installation, chi.URLParam(r, "hookKey"), req.Tools, parsedUserID,
		req.SchemaDigests, req.ManagedAssetsDigests, *req.ExpectedAuthorizationGeneration)
	if err != nil {
		writePluginError(w, err, "failed to approve the MCP tools")
		return
	}
	payload, err := h.pluginInstallationPayload(r.Context(), updated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load the Plugin")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func managedAssetsDigest(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	return remotemcp.DigestBytes(raw)
}

// splitPluginContributionID reads back the
// "plugin:<installation uuid>:<hook key>" id AgentMCPConnections built.
//
// The prefix is required, not tolerated: it is what distinguishes a Plugin
// contribution from a workspace's own Remote MCP connection, and those resolve
// their credentials from entirely different places. Both halves after it must
// be present too — a bare installation id would otherwise resolve to an empty
// hook key, and an empty installation id to whatever the workspace lookup makes
// of "", so a daemon holding one contribution's id could name another by
// trimming the string.
func splitPluginContributionID(contribution string) (string, string, bool) {
	trimmed, hasPrefix := strings.CutPrefix(contribution, remotemcp.PluginContributionPrefix)
	if !hasPrefix {
		return "", "", false
	}
	installationID, hookKey, found := strings.Cut(trimmed, ":")
	if !found || installationID == "" || hookKey == "" {
		return "", "", false
	}
	return installationID, hookKey, true
}

// ResolvePluginMCPCredential — GET /api/daemon/tasks/{id}/plugin-mcp/{contributionId}/credential
//
// The daemon's broker asks for the credential at connection time rather than
// receiving it in the claim payload, so a secret never sits in a task record.
// Authenticated as the daemon and scoped to a claimed task, like every other
// /api/daemon route.
func (h *Handler) ResolvePluginMCPCredential(w http.ResponseWriter, r *http.Request) {
	if !h.requirePluginsV1(w, r) {
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}

	installationID, hookKey, ok := splitPluginContributionID(chi.URLParam(r, "contributionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "malformed contribution id")
		return
	}
	entry, err := h.agentCapabilityExecutionEntry(r.Context(), task.ID, parseUUID(workspaceID), task.AgentID,
		installationID+":"+hookKey, hookKey, "")
	if err != nil || entry.Provider != "plugin_mcp" {
		writeError(w, http.StatusForbidden, "the Plugin MCP capability is not enabled for this agent")
		return
	}
	installation, err := h.PluginService.InstallationForWorkspace(r.Context(), parseUUID(workspaceID), installationID)
	if err != nil {
		writePluginError(w, err, "failed to load the Plugin")
		return
	}

	installation.Manifest = entry.ProviderManifest
	header, credential, err := h.PluginService.MCPHookCredential(r.Context(), installation, hookKey)
	if err != nil {
		writePluginError(w, err, "failed to resolve the credential")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"credential_header": header,
		"credential":        credential,
	})
}

func (h *Handler) AuthorizePluginMCPTool(w http.ResponseWriter, r *http.Request) {
	if !h.requirePluginsV1(w, r) {
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	installationID, hookKey, ok := splitPluginContributionID(chi.URLParam(r, "contributionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "malformed contribution id")
		return
	}
	var req struct {
		ToolName  string          `json:"tool_name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || strings.TrimSpace(req.ToolName) == "" {
		writeError(w, http.StatusBadRequest, "tool_name is required")
		return
	}
	workspaceUUID := parseUUID(workspaceID)
	providerID := installationID + ":" + hookKey
	entry, err := h.agentCapabilityExecutionEntry(r.Context(), task.ID, workspaceUUID, task.AgentID, providerID, hookKey, req.ToolName)
	if err != nil || entry.Provider != "plugin_mcp" {
		writeError(w, http.StatusForbidden, "Remote MCP tool is no longer enabled for this agent")
		return
	}
	connections, err := h.PluginService.AgentMCPConnections(r.Context(), workspaceUUID)
	if err != nil {
		writePluginError(w, err, "failed to load the MCP tool contract")
		return
	}
	var approved *remotemcp.Tool
	for _, connection := range connections {
		if connection.ContributionID != remotemcp.PluginContributionPrefix+providerID {
			continue
		}
		for index := range connection.ApprovedTools {
			if connection.ApprovedTools[index].Name == req.ToolName && connection.ApprovedTools[index].SchemaDigest == entry.SchemaDigest {
				approved = &connection.ApprovedTools[index]
				break
			}
		}
	}
	if approved == nil {
		writeError(w, http.StatusForbidden, "Remote MCP tool contract is no longer approved")
		return
	}
	var declarations []plugincontract.ManagedAssetTool
	if len(approved.ManagedAssets) == 0 || json.Unmarshal(approved.ManagedAssets, &declarations) != nil || len(declarations) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if h.DataOperations == nil {
		writeError(w, http.StatusServiceUnavailable, "managed asset tools are unavailable")
		return
	}
	declaration := declarations[0]
	declaration.Tool = approved.Name
	assetInput, ok := parseManagedAssetInput(req.Arguments, declaration)
	if !ok {
		writeError(w, http.StatusBadRequest, "managed asset arguments are invalid")
		return
	}
	member, err := h.datasetTaskMember(r.Context(), workspaceUUID, task)
	if err != nil {
		writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
		return
	}
	execution := service.PluginDataOperationExecution{
		CapabilitySnapshotID: entry.snapshotID.String(), BindingID: entry.BindingID,
		BindingRevision: entry.BindingRevision, BindingRevocationGeneration: entry.BindingRevocationGeneration,
		RequiredScopes: entry.RequiredScopes, AuthorizationGeneration: entry.AuthorizationGeneration,
		AgentID: task.AgentID.String(), Provider: entry.Provider, ProviderID: entry.ProviderID,
		InstallationID: entry.InstallationID, InstallationVersion: entry.ProviderVersion,
		ManifestDigest: entry.ProviderDigest, SchemaDigest: entry.SchemaDigest,
		CapabilityKey: entry.CapabilityKey, ToolName: entry.ToolName,
		Mode: declaration.Mode, Result: declaration.Result,
	}
	invocation, err := h.DataOperations.BeginPluginDataOperation(r.Context(), service.PluginDataOperationInput{
		DataOperationInput: service.DataOperationInput{
			WorkspaceID: workspaceUUID, ActorID: member.UserID, AssetID: assetInput.AssetID,
			VersionID: assetInput.VersionID, FileIDs: assetInput.FileIDs, Options: req.Arguments,
			IdempotencyKey: assetInput.IdempotencyKey,
			Origin:         service.DatasetToolOrigin{AgentTaskID: task.ID, CapabilitySnapshotID: entry.snapshotID},
		},
		Execution: execution, APIBase: h.PluginService.CallbackBaseURL,
	}, h.authorizePluginDataOperation)
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"managed_asset": invocation})
}

func (h *Handler) RecordPluginMCPToolInvocation(w http.ResponseWriter, r *http.Request) {
	if !h.requirePluginsV1(w, r) {
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	installationID, hookKey, ok := splitPluginContributionID(chi.URLParam(r, "contributionId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "malformed contribution id")
		return
	}
	var request struct {
		ToolName     string          `json:"tool_name"`
		Arguments    json.RawMessage `json:"arguments"`
		Outcome      string          `json:"outcome"`
		ErrorCode    string          `json:"error_code"`
		ResultDigest string          `json:"result_digest"`
		DurationMS   int64           `json:"duration_ms"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil ||
		(request.Outcome != "succeeded" && request.Outcome != "failed" && request.Outcome != "denied" && request.Outcome != "interrupted") ||
		request.DurationMS < 0 || request.DurationMS > int64((24*time.Hour)/time.Millisecond) {
		writeError(w, http.StatusBadRequest, "invalid tool invocation audit")
		return
	}
	workspaceUUID := parseUUID(workspaceID)
	providerID := installationID + ":" + hookKey
	entry, err := h.auditSnapshotEntry(r.Context(), task, workspaceUUID, providerID, hookKey, request.ToolName)
	if err != nil || entry.Provider != "plugin_mcp" {
		writeError(w, http.StatusForbidden, "Remote MCP tool is no longer enabled for this agent")
		return
	}
	member, err := h.datasetTaskMember(r.Context(), workspaceUUID, task)
	if err != nil {
		writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
		return
	}
	bindingID, err := util.ParseUUID(entry.BindingID)
	if err != nil {
		writeError(w, http.StatusForbidden, "Remote MCP binding is invalid")
		return
	}
	resultDigest := strings.TrimPrefix(request.ResultDigest, "sha256:")
	if request.ResultDigest != "" && !validAuditDigest(resultDigest) {
		writeError(w, http.StatusBadRequest, "result digest is invalid")
		return
	}
	inputDigest := service.DigestToolInvocationPayload(request.Arguments)
	err = service.RecordAgentToolInvocationAudit(r.Context(), h.Queries, service.AgentToolInvocationAuditInput{
		WorkspaceID: workspaceUUID, TaskID: task.ID, AgentID: task.AgentID, RuntimeID: task.RuntimeID,
		OriginatorUserID: member.UserID, CapabilitySnapshotID: entry.snapshotID, BindingID: bindingID,
		Provider: entry.Provider, ProviderID: entry.ProviderID, ProviderVersion: entry.ProviderVersion,
		ProviderDigest: entry.ProviderDigest, InstallationID: parseOptionalUUID(entry.InstallationID),
		CapabilityKey: entry.CapabilityKey, ToolName: entry.ToolName, SchemaDigest: entry.SchemaDigest,
		InputDigest: inputDigest, ResultDigest: resultDigest, Outcome: request.Outcome,
		ErrorCode: request.ErrorCode, DurationMS: request.DurationMS, StartedAt: time.Now(),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record tool invocation audit")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) auditSnapshotEntry(ctx context.Context, task db.AgentTaskQueue, workspaceID pgtype.UUID, providerID, capabilityKey, toolName string) (agentCapabilityExecutionEntry, error) {
	snapshot, err := h.Queries.GetAgentCapabilityExecutionSnapshot(ctx, task.ID)
	if err != nil || snapshot.WorkspaceID != workspaceID || snapshot.AgentID != task.AgentID {
		return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
	}
	payload, digest, err := decodeAgentCapabilityExecutionPayload(snapshot.Entries)
	if err != nil || digest != snapshot.Digest {
		return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
	}
	for _, entry := range payload.Entries {
		if entry.Provider == "plugin_mcp" && entry.ProviderID == providerID &&
			entry.CapabilityKey == capabilityKey && entry.ToolName == toolName {
			entry.snapshotID = snapshot.ID
			return entry, nil
		}
	}
	return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
}

func validAuditDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (h *Handler) FinishPluginMCPManagedAssetDispatch(w http.ResponseWriter, r *http.Request) {
	if !h.requirePluginsV1(w, r) {
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req struct {
		RunID     string `json:"run_id"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "run_id and confirmed are required")
		return
	}
	runID, ok := parseUUIDOrBadRequest(w, req.RunID, "run_id")
	if !ok || h.DataOperations == nil {
		return
	}
	run, err := h.Queries.GetDataOperation(r.Context(), db.GetDataOperationParams{WorkspaceID: parseUUID(workspaceID), ID: runID})
	if err != nil || run.OriginAgentTaskID != task.ID {
		writeError(w, http.StatusForbidden, "managed asset run is not owned by this task")
		return
	}
	execution, err := service.DecodePluginDataOperationExecution(run)
	if err != nil {
		writeError(w, http.StatusForbidden, "managed asset run is invalid")
		return
	}
	result, err := h.DataOperations.PluginDataOperationDispatchResult(r.Context(), parseUUID(workspaceID), runID, task.ID, execution, req.Confirmed)
	if err != nil {
		dataOperationAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
