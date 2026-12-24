package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/datasettools"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

type agentCapabilityTool struct {
	Name           string                            `json:"name"`
	Description    string                            `json:"description"`
	SchemaDigest   string                            `json:"schema_digest"`
	RequiresTools  []string                          `json:"requires_tools,omitempty"`
	ManagedAssets  []plugincontract.ManagedAssetTool `json:"managed_assets,omitempty"`
	RequiredScopes []string                          `json:"required_scopes,omitempty"`
}

type agentCapabilityCandidate struct {
	Provider        string                `json:"provider"`
	ProviderID      string                `json:"provider_id"`
	ProviderVersion string                `json:"provider_version"`
	ProviderDigest  string                `json:"provider_digest"`
	CapabilityKey   string                `json:"capability_key"`
	Name            string                `json:"name"`
	Description     string                `json:"description"`
	Tools           []agentCapabilityTool `json:"tools"`
}

type agentCapabilityBindingResponse struct {
	ID              string            `json:"id"`
	Provider        string            `json:"provider"`
	ProviderID      string            `json:"provider_id"`
	ProviderVersion string            `json:"provider_version"`
	ProviderDigest  string            `json:"provider_digest"`
	CapabilityKey   string            `json:"capability_key"`
	Tools           []string          `json:"tools"`
	SchemaDigests   map[string]string `json:"schema_digests"`
	Enabled         bool              `json:"enabled"`
	Revision        int64             `json:"revision"`
}

type saveAgentCapabilityBindingRequest struct {
	Provider         string            `json:"provider"`
	ProviderID       string            `json:"provider_id"`
	ProviderVersion  string            `json:"provider_version"`
	ProviderDigest   string            `json:"provider_digest"`
	CapabilityKey    string            `json:"capability_key"`
	Tools            []string          `json:"tools"`
	SchemaDigests    map[string]string `json:"schema_digests"`
	Enabled          *bool             `json:"enabled"`
	ExpectedRevision *int64            `json:"expected_revision"`
}

type pluginMCPApprovalDocument map[string]struct {
	Tools []remotemcp.Tool `json:"tools"`
}

const (
	multicaDatasetCapabilityID  = "dataset_annotation"
	multicaDatasetCapabilityKey = "dataset_tools"
	multicaDatasetProviderVer   = "2"
)

func multicaDatasetProviderDigest() string {
	return datasettools.ProviderDigest()
}

func multicaDatasetToolNames() []string {
	definitions := datasettools.All()
	names := make([]string, 0, len(definitions))
	for _, tool := range definitions {
		names = append(names, tool.Name)
	}
	return names
}

func managedAssetToolDependencies(hook plugincontract.Hook) []string {
	for _, tool := range hook.ManagedAssets {
		if tool.Mode == plugincontract.ManagedAssetAsync {
			return []string{"multica_get_data_operation"}
		}
	}
	return nil
}

func managedAssetToolContract(tools []plugincontract.ManagedAssetTool) ([]plugincontract.ManagedAssetTool, []string) {
	if len(tools) == 0 {
		return nil, nil
	}
	return tools, tools[0].Scopes()
}

func remoteManagedAssetToolContract(tool remotemcp.Tool) ([]plugincontract.ManagedAssetTool, []string) {
	var declarations []plugincontract.ManagedAssetTool
	if json.Unmarshal(tool.ManagedAssets, &declarations) != nil || len(declarations) == 0 {
		return nil, nil
	}
	declarations[0].Tool = tool.Name
	return declarations, declarations[0].Scopes()
}

type agentCapabilitySelection struct {
	ID            pgtype.UUID
	Provider      string
	ProviderID    string
	CapabilityKey string
	Tools         []string
	Enabled       bool
}

func (h *Handler) validateAgentCapabilityDependencies(
	ctx context.Context,
	queries *db.Queries,
	agent db.Agent,
	replacement *agentCapabilitySelection,
	removeID pgtype.UUID,
) error {
	bindings, err := queries.ListAgentCapabilityBindings(ctx, db.ListAgentCapabilityBindingsParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
	})
	if err != nil {
		return err
	}
	selections := make([]agentCapabilitySelection, 0, len(bindings)+1)
	replaced := false
	for _, binding := range bindings {
		if removeID.Valid && binding.ID == removeID {
			continue
		}
		selection := agentCapabilitySelection{
			ID: binding.ID, Provider: binding.Provider, ProviderID: binding.ProviderID,
			CapabilityKey: binding.CapabilityKey, Enabled: binding.Enabled,
		}
		if err := json.Unmarshal(binding.ToolAllowlist, &selection.Tools); err != nil {
			return err
		}
		if replacement != nil && selection.Provider == replacement.Provider &&
			selection.ProviderID == replacement.ProviderID && selection.CapabilityKey == replacement.CapabilityKey {
			selection = *replacement
			replaced = true
		}
		selections = append(selections, selection)
	}
	if replacement != nil && !replaced {
		selections = append(selections, *replacement)
	}

	pollingToolEnabled := false
	needsPolling := false
	for _, selection := range selections {
		if !selection.Enabled {
			continue
		}
		if selection.Provider == "multica" && selection.ProviderID == multicaDatasetCapabilityID {
			for _, tool := range selection.Tools {
				if tool == "multica_get_data_operation" {
					pollingToolEnabled = true
				}
			}
		}
		if selection.Provider == "plugin_hook" || selection.Provider == "plugin_mcp" {
			usesAsync, err := h.selectionUsesAsyncManagedAssets(ctx, agent.WorkspaceID, selection)
			if err != nil {
				return err
			}
			needsPolling = needsPolling || usesAsync
		}
	}
	if needsPolling && !pollingToolEnabled {
		return errors.New("async managed-asset tools require multica_get_data_operation")
	}
	return nil
}

func (h *Handler) selectionUsesAsyncManagedAssets(ctx context.Context, workspaceID pgtype.UUID, selection agentCapabilitySelection) (bool, error) {
	installationID := selection.ProviderID
	if selection.Provider == "plugin_mcp" {
		installationID, _, _ = strings.Cut(selection.ProviderID, ":")
	}
	installation, err := h.PluginService.InstallationForWorkspace(ctx, workspaceID, installationID)
	if err != nil {
		return false, err
	}
	manifest, err := service.ParseInstallationManifest(installation)
	if err != nil {
		return false, err
	}
	if selection.Provider == "plugin_mcp" {
		var approvals pluginMCPApprovalDocument
		if json.Unmarshal(installation.McpApprovals, &approvals) != nil {
			return false, errors.New("MCP approval cannot be read")
		}
		approval, ok := approvals[selection.CapabilityKey]
		if !ok {
			return false, nil
		}
		selectedTools := make(map[string]bool, len(selection.Tools))
		for _, name := range selection.Tools {
			selectedTools[name] = true
		}
		for _, tool := range approval.Tools {
			if selectedTools[tool.Name] && len(managedAssetToolDependenciesFromRemote(tool)) > 0 {
				return true, nil
			}
		}
		return false, nil
	}
	for _, hook := range manifest.Contributes.Hooks {
		if hook.Key != selection.CapabilityKey || hook.Transport.Type != plugincontract.TransportHTTP {
			continue
		}
		toolName := service.PluginToolName(manifest.Key, hook.Key)
		for _, selected := range selection.Tools {
			if selected == toolName && len(managedAssetToolDependencies(hook)) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

type datasetToolActor struct {
	workspaceID pgtype.UUID
	memberID    pgtype.UUID
	role        string
	origin      service.DatasetToolOrigin
	task        db.AgentTaskQueue
	entry       agentCapabilityExecutionEntry
}

func (h *Handler) recordDatasetToolAudit(ctx context.Context, actor datasetToolActor, toolName string, input, result []byte, callErr error, started time.Time) {
	if !actor.task.ID.Valid || !actor.entry.snapshotID.Valid {
		return
	}
	bindingID, err := util.ParseUUID(actor.entry.BindingID)
	if err != nil {
		return
	}
	outcome := "succeeded"
	errorCode := ""
	if callErr != nil {
		outcome = "failed"
		if errors.Is(callErr, service.ErrDataOperationDenied) || errors.Is(callErr, service.ErrAnnotationTaskForbidden) {
			outcome = "denied"
		}
		errorCode = "tool_error"
	}
	if err := service.RecordAgentToolInvocationAudit(ctx, h.Queries, service.AgentToolInvocationAuditInput{
		WorkspaceID: actor.workspaceID, TaskID: actor.task.ID, AgentID: actor.task.AgentID,
		RuntimeID: actor.task.RuntimeID, OriginatorUserID: actor.task.OriginatorUserID,
		CapabilitySnapshotID: actor.entry.snapshotID, BindingID: bindingID,
		Provider: actor.entry.Provider, ProviderID: actor.entry.ProviderID,
		ProviderVersion: actor.entry.ProviderVersion, ProviderDigest: actor.entry.ProviderDigest,
		InstallationID: parseOptionalUUID(actor.entry.InstallationID), CapabilityKey: actor.entry.CapabilityKey,
		ToolName: toolName, SchemaDigest: actor.entry.SchemaDigest, Input: input, Result: result,
		Outcome: outcome, ErrorCode: errorCode, StartedAt: started,
	}); err != nil {
		slog.Error("agent dataset tool audit failed", "task_id", actor.task.ID.String(), "tool", toolName, "error", err)
	}
}

func parseOptionalUUID(raw string) pgtype.UUID {
	if raw == "" {
		return pgtype.UUID{}
	}
	id, err := util.ParseUUID(raw)
	if err != nil {
		return pgtype.UUID{}
	}
	return id
}

func (h *Handler) datasetTaskMember(ctx context.Context, workspaceID pgtype.UUID, task db.AgentTaskQueue) (db.Member, error) {
	if !task.OriginatorUserID.Valid || auth.IsTemporarilyDisabledUserID(uuidToString(task.OriginatorUserID)) {
		return db.Member{}, service.ErrDataOperationDenied
	}
	return h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		WorkspaceID: workspaceID, UserID: task.OriginatorUserID,
	})
}

func (h *Handler) datasetRequestTask(w http.ResponseWriter, r *http.Request, workspaceID pgtype.UUID) (db.AgentTaskQueue, bool) {
	workspace := uuidToString(workspaceID)
	if r.Header.Get("X-Workspace-ID") != workspace {
		writeError(w, http.StatusForbidden, "task is bound to another workspace")
		return db.AgentTaskQueue{}, false
	}
	taskID, ok := parseUUIDOrBadRequest(w, r.Header.Get("X-Task-ID"), "task_id")
	if !ok {
		return db.AgentTaskQueue{}, false
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if err != nil || r.Header.Get("X-Agent-ID") != uuidToString(task.AgentID) ||
		(task.Status != "dispatched" && task.Status != "running") {
		writeError(w, http.StatusForbidden, "dataset capability requires an active task")
		return db.AgentTaskQueue{}, false
	}
	resolvedWorkspace, err := h.TaskService.ResolveTaskWorkspaceIDChecked(r.Context(), task)
	if err != nil || resolvedWorkspace != workspace {
		writeError(w, http.StatusForbidden, "task workspace does not match request")
		return db.AgentTaskQueue{}, false
	}
	return task, true
}

func (h *Handler) datasetOperationActor(w http.ResponseWriter, r *http.Request, toolName string) (datasetToolActor, bool) {
	workspace := workspaceIDFromURL(r, "id")
	workspaceID, ok := parseUUIDOrBadRequest(w, workspace, "workspace_id")
	if !ok {
		return datasetToolActor{}, false
	}
	if r.Header.Get("X-Actor-Source") != "task_token" {
		actorType, _ := h.resolveActor(r, requestUserID(r), workspace)
		if isMachineCredentialActor(r) || actorType == "agent" {
			writeError(w, http.StatusForbidden, "dataset tools require a member or an authorized run")
			return datasetToolActor{}, false
		}
		member, ok := h.workspaceMember(w, r, workspace)
		if !ok {
			return datasetToolActor{}, false
		}
		w.Header().Set("Cache-Control", "no-store")
		return datasetToolActor{workspaceID: workspaceID, memberID: member.UserID, role: member.Role}, true
	}
	task, ok := h.datasetRequestTask(w, r, workspaceID)
	if !ok {
		return datasetToolActor{}, false
	}
	agent, err := h.Queries.GetAgent(r.Context(), task.AgentID)
	if err != nil {
		writeError(w, http.StatusForbidden, "task agent is unavailable")
		return datasetToolActor{}, false
	}
	runtime, err := h.Queries.GetAgentRuntime(r.Context(), agent.RuntimeID)
	if err != nil || runtime.Provider != "native" || runtime.ID != task.RuntimeID || agent.WorkspaceID != workspaceID {
		writeError(w, http.StatusForbidden, "dataset tools require a Native Harness agent")
		return datasetToolActor{}, false
	}
	entry, err := h.agentCapabilityExecutionEntry(r.Context(), task.ID, workspaceID, agent.ID, "", "", toolName)
	if err != nil {
		writeError(w, http.StatusForbidden, "dataset tool is not enabled for this agent")
		return datasetToolActor{}, false
	}
	member, err := h.datasetTaskMember(r.Context(), workspaceID, task)
	if err != nil {
		writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
		return datasetToolActor{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return datasetToolActor{
		workspaceID: workspaceID, memberID: member.UserID, role: member.Role,
		origin: service.DatasetToolOrigin{AgentTaskID: task.ID, CapabilitySnapshotID: entry.snapshotID},
		task:   task, entry: entry,
	}, true
}

func (h *Handler) AgentCapabilityCatalog(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace_id")
	if !ok {
		return
	}
	if _, ok := h.workspaceMember(w, r, workspaceIDFromURL(r, "id")); !ok {
		return
	}
	definitions := datasettools.All()
	tools := make([]agentCapabilityTool, 0, len(definitions))
	for _, definition := range definitions {
		tools = append(tools, agentCapabilityTool{
			Name: definition.Name, Description: definition.Description,
			SchemaDigest: datasettools.SchemaDigest(definition.InputSchema),
		})
	}
	catalog := []agentCapabilityCandidate{{
		Provider: "multica", ProviderID: multicaDatasetCapabilityID,
		ProviderVersion: multicaDatasetProviderVer, ProviderDigest: multicaDatasetProviderDigest(),
		CapabilityKey: multicaDatasetCapabilityKey, Name: "Dataset processing and annotation",
		Description: "Inspect and transform workspace dataset assets, then create and track in-platform image annotation tasks.",
		Tools:       tools,
	}}
	if !h.pluginsV1Enabled(r.Context()) {
		writeJSON(w, http.StatusOK, catalog)
		return
	}
	installations, err := h.Queries.ListWorkspacePluginInstallations(r.Context(), workspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list Plugin capabilities")
		return
	}
	for _, installation := range installations {
		if !installation.Enabled {
			continue
		}
		manifest, err := service.ParseInstallationManifest(installation)
		if err != nil {
			continue
		}
		for _, hook := range manifest.Contributes.Hooks {
			if !service.HookAllowsTrigger(hook, plugincontract.TriggerAgent) {
				continue
			}
			managedAssets, requiredScopes := managedAssetToolContract(hook.ManagedAssets)
			candidate := agentCapabilityCandidate{
				Provider:        "plugin_hook",
				ProviderID:      uuidToString(installation.ID),
				ProviderVersion: installation.Version,
				ProviderDigest:  service.PluginManifestDigest(installation.Manifest),
				CapabilityKey:   hook.Key,
				Name:            manifest.Name + " · " + hook.Name,
				Description:     hook.Description,
				Tools: []agentCapabilityTool{{
					Name:           service.PluginToolName(manifest.Key, hook.Key),
					Description:    hook.Description,
					SchemaDigest:   service.PluginSchemaDigest(hook.InputSchema),
					RequiresTools:  managedAssetToolDependencies(hook),
					ManagedAssets:  managedAssets,
					RequiredScopes: requiredScopes,
				}},
			}
			if hook.Transport.Type == plugincontract.TransportHTTP {
				catalog = append(catalog, candidate)
			}
		}
		var approvals pluginMCPApprovalDocument
		if json.Unmarshal(installation.McpApprovals, &approvals) != nil {
			continue
		}
		for _, hook := range manifest.Contributes.Hooks {
			if hook.Transport.Type != plugincontract.TransportMCP || !service.HookAllowsTrigger(hook, plugincontract.TriggerAgent) {
				continue
			}
			approval, approved := approvals[hook.Key]
			if !approved {
				continue
			}
			tools := make([]agentCapabilityTool, 0, len(approval.Tools))
			for _, tool := range approval.Tools {
				managedAssets, requiredScopes := remoteManagedAssetToolContract(tool)
				tools = append(tools, agentCapabilityTool{
					Name: tool.Name, Description: tool.Description, SchemaDigest: tool.SchemaDigest,
					RequiresTools: managedAssetToolDependenciesFromRemote(tool), ManagedAssets: managedAssets,
					RequiredScopes: requiredScopes,
				})
			}
			if len(tools) > 0 {
				catalog = append(catalog, agentCapabilityCandidate{
					Provider:        "plugin_mcp",
					ProviderID:      uuidToString(installation.ID) + ":" + hook.Key,
					ProviderVersion: installation.Version,
					ProviderDigest:  service.PluginManifestDigest(installation.Manifest),
					CapabilityKey:   hook.Key,
					Name:            manifest.Name + " · " + hook.Name,
					Description:     hook.Description,
					Tools:           tools,
				})
			}
		}
	}
	sort.Slice(catalog, func(i, j int) bool {
		if catalog[i].Name == catalog[j].Name {
			return catalog[i].ProviderID < catalog[j].ProviderID
		}
		return catalog[i].Name < catalog[j].Name
	})
	writeJSON(w, http.StatusOK, catalog)
}

func managedAssetToolDependenciesFromRemote(tool remotemcp.Tool) []string {
	var declarations []plugincontract.ManagedAssetTool
	if json.Unmarshal(tool.ManagedAssets, &declarations) != nil {
		return nil
	}
	for _, declaration := range declarations {
		if declaration.Mode == plugincontract.ManagedAssetAsync {
			return []string{"multica_get_data_operation"}
		}
	}
	return nil
}

func managedAssetScopesFromRemote(tool remotemcp.Tool) []string {
	var declarations []plugincontract.ManagedAssetTool
	if json.Unmarshal(tool.ManagedAssets, &declarations) != nil || len(declarations) == 0 {
		return nil
	}
	return declarations[0].Scopes()
}

func (h *Handler) ListAgentCapabilities(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	if _, ok := h.workspaceMember(w, r, uuidToString(agent.WorkspaceID)); !ok {
		return
	}
	bindings, err := h.Queries.ListAgentCapabilityBindings(r.Context(), db.ListAgentCapabilityBindingsParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load agent capabilities")
		return
	}
	writeJSON(w, http.StatusOK, capabilityBindingResponses(bindings))
}

func (h *Handler) SaveAgentCapability(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.requireAgentMcpWriter(w, r)
	if !ok {
		return
	}
	var req saveAgentCapabilityBindingRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Provider != "plugin_hook" && req.Provider != "plugin_mcp" && req.Provider != "multica" {
		writeError(w, http.StatusBadRequest, "unsupported capability provider")
		return
	}
	if req.Provider != "multica" && !h.requirePluginsV1(w, r) {
		return
	}
	runtime, err := h.Queries.GetAgentRuntime(r.Context(), agent.RuntimeID)
	if err != nil || runtime.Provider != "native" {
		writeError(w, http.StatusConflict, "Agent capabilities are currently supported on Native Harness agents")
		return
	}
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 0 || len(req.Tools) == 0 || hasDuplicateAgentCapabilityTools(req.Tools) {
		writeError(w, http.StatusBadRequest, "expected_revision and a unique non-empty tool list are required")
		return
	}
	if req.Enabled == nil {
		enabled := true
		req.Enabled = &enabled
	}
	providerID, version, digest, schemaDigests, valid := h.validateAgentCapabilityBinding(r, agent, req)
	if !valid {
		writeError(w, http.StatusBadRequest, "the selected capability is unavailable or its tools are not approved")
		return
	}
	if req.ProviderVersion != version || req.ProviderDigest != digest || !sameReviewedAgentCapabilitySchemas(req, schemaDigests) {
		writeError(w, http.StatusConflict, "the selected capability changed; reload and review it before saving")
		return
	}
	selection := agentCapabilitySelection{
		Provider: req.Provider, ProviderID: providerID, CapabilityKey: req.CapabilityKey,
		Tools: req.Tools, Enabled: *req.Enabled,
	}
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin capability update")
		return
	}
	defer tx.Rollback(r.Context())
	queries := h.Queries.WithTx(tx)
	lockedAgent, err := queries.GetAgentForUpdate(r.Context(), agent.ID)
	if err != nil || lockedAgent.WorkspaceID != agent.WorkspaceID {
		writeError(w, http.StatusConflict, "the agent changed; reload before updating capabilities")
		return
	}
	if err := h.validateAgentCapabilityDependencies(r.Context(), queries, agent, &selection, pgtype.UUID{}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	toolAllowlist, _ := json.Marshal(req.Tools)
	schemaRaw, _ := json.Marshal(schemaDigests)
	boundBy, ok := parseUUIDOrBadRequest(w, requestUserID(r), "user_id")
	if !ok {
		return
	}
	binding, err := queries.UpsertAgentCapabilityBinding(r.Context(), db.UpsertAgentCapabilityBindingParams{
		WorkspaceID:     agent.WorkspaceID,
		AgentID:         agent.ID,
		Provider:        req.Provider,
		ProviderID:      providerID,
		ProviderVersion: version,
		ProviderDigest:  digest,
		CapabilityKey:   req.CapabilityKey,
		ToolAllowlist:   toolAllowlist,
		SchemaDigests:   schemaRaw,
		Enabled:         *req.Enabled,
		BoundBy:         boundBy,
		Revision:        *req.ExpectedRevision,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusConflict, "the capability binding changed; reload and review it before saving")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to bind agent capability")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save agent capability")
		return
	}
	writeJSON(w, http.StatusOK, capabilityBindingResponse(binding))
}

func sameReviewedAgentCapabilitySchemas(req saveAgentCapabilityBindingRequest, current map[string]string) bool {
	if len(req.SchemaDigests) != len(req.Tools) {
		return false
	}
	for _, name := range req.Tools {
		key := name
		if req.Provider == "plugin_hook" {
			key = req.CapabilityKey
		}
		if req.SchemaDigests[key] == "" || req.SchemaDigests[key] != current[key] {
			return false
		}
	}
	return true
}

func (h *Handler) SetAgentCapabilityEnabled(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.requireAgentMcpWriter(w, r)
	if !ok {
		return
	}
	bindingID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "bindingId"), "binding_id")
	if !ok {
		return
	}
	if !h.requireAgentCapabilityProvider(w, r, agent, bindingID) {
		return
	}
	var req struct {
		Enabled          *bool  `json:"enabled"`
		ExpectedRevision *int64 `json:"expected_revision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.Enabled == nil || req.ExpectedRevision == nil || *req.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "enabled and expected_revision are required")
		return
	}
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin capability update")
		return
	}
	defer tx.Rollback(r.Context())
	queries := h.Queries.WithTx(tx)
	lockedAgent, err := queries.GetAgentForUpdate(r.Context(), agent.ID)
	if err != nil || lockedAgent.WorkspaceID != agent.WorkspaceID {
		writeError(w, http.StatusConflict, "the agent changed; reload before updating capabilities")
		return
	}
	selection, err := loadAgentCapabilitySelection(r.Context(), queries, agent, bindingID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load agent capability")
		return
	}
	selection.Enabled = *req.Enabled
	if err := h.validateAgentCapabilityDependencies(r.Context(), queries, agent, &selection, pgtype.UUID{}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	rows, err := queries.SetAgentCapabilityBindingEnabled(r.Context(), db.SetAgentCapabilityBindingEnabledParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
		ID:          bindingID,
		Enabled:     *req.Enabled,
		Revision:    *req.ExpectedRevision,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update agent capability")
		return
	}
	if rows == 0 {
		writeError(w, http.StatusConflict, "the capability binding changed; reload before updating it")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update agent capability")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) DeleteAgentCapability(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.requireAgentMcpWriter(w, r)
	if !ok {
		return
	}
	bindingID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "bindingId"), "binding_id")
	if !ok {
		return
	}
	if !h.requireAgentCapabilityProvider(w, r, agent, bindingID) {
		return
	}
	var req struct {
		ExpectedRevision *int64 `json:"expected_revision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.ExpectedRevision == nil || *req.ExpectedRevision < 1 {
		writeError(w, http.StatusBadRequest, "expected_revision is required")
		return
	}
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin capability update")
		return
	}
	defer tx.Rollback(r.Context())
	queries := h.Queries.WithTx(tx)
	lockedAgent, err := queries.GetAgentForUpdate(r.Context(), agent.ID)
	if err != nil || lockedAgent.WorkspaceID != agent.WorkspaceID {
		writeError(w, http.StatusConflict, "the agent changed; reload before updating capabilities")
		return
	}
	if err := h.validateAgentCapabilityDependencies(r.Context(), queries, agent, nil, bindingID); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	rows, err := queries.DeleteAgentCapabilityBinding(r.Context(), db.DeleteAgentCapabilityBindingParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
		ID:          bindingID,
		Revision:    *req.ExpectedRevision,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to remove agent capability")
		return
	}
	if rows == 0 {
		writeError(w, http.StatusConflict, "the capability binding changed; reload before removing it")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to remove agent capability")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func loadAgentCapabilitySelection(ctx context.Context, queries *db.Queries, agent db.Agent, bindingID pgtype.UUID) (agentCapabilitySelection, error) {
	bindings, err := queries.ListAgentCapabilityBindings(ctx, db.ListAgentCapabilityBindingsParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
	})
	if err != nil {
		return agentCapabilitySelection{}, err
	}
	for _, binding := range bindings {
		if binding.ID != bindingID {
			continue
		}
		selection := agentCapabilitySelection{
			ID: binding.ID, Provider: binding.Provider, ProviderID: binding.ProviderID,
			CapabilityKey: binding.CapabilityKey, Enabled: binding.Enabled,
		}
		if err := json.Unmarshal(binding.ToolAllowlist, &selection.Tools); err != nil {
			return agentCapabilitySelection{}, err
		}
		return selection, nil
	}
	return agentCapabilitySelection{}, pgx.ErrNoRows
}

func (h *Handler) requireAgentCapabilityProvider(w http.ResponseWriter, r *http.Request, agent db.Agent, bindingID pgtype.UUID) bool {
	bindings, err := h.Queries.ListAgentCapabilityBindings(r.Context(), db.ListAgentCapabilityBindingsParams{
		WorkspaceID: agent.WorkspaceID,
		AgentID:     agent.ID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load agent capability")
		return false
	}
	for _, binding := range bindings {
		if binding.ID != bindingID {
			continue
		}
		if binding.Provider != "multica" && !h.requirePluginsV1(w, r) {
			return false
		}
		return true
	}
	writeError(w, http.StatusNotFound, "agent capability not found")
	return false
}

func hasDuplicateAgentCapabilityTools(tools []string) bool {
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if strings.TrimSpace(tool) == "" {
			return true
		}
		if _, exists := seen[tool]; exists {
			return true
		}
		seen[tool] = struct{}{}
	}
	return false
}

func (h *Handler) validateAgentCapabilityBinding(r *http.Request, agent db.Agent, req saveAgentCapabilityBindingRequest) (string, string, string, map[string]string, bool) {
	if req.Provider == "multica" {
		if req.ProviderID != multicaDatasetCapabilityID || req.CapabilityKey != multicaDatasetCapabilityKey ||
			len(req.Tools) == 0 || !isUniqueSubset(req.Tools, multicaDatasetToolNames()) {
			return "", "", "", nil, false
		}
		digests := make(map[string]string, len(req.Tools))
		for _, name := range req.Tools {
			digests[name] = multicaDatasetToolSchemaDigest(name)
		}
		return req.ProviderID, multicaDatasetProviderVer, multicaDatasetProviderDigest(), digests, true
	}
	parts := strings.Split(req.ProviderID, ":")
	installationID := parts[0]
	installation, err := h.PluginService.InstallationForWorkspace(r.Context(), agent.WorkspaceID, installationID)
	if err != nil || !installation.Enabled {
		return "", "", "", nil, false
	}
	manifest, err := service.ParseInstallationManifest(installation)
	if err != nil {
		return "", "", "", nil, false
	}
	providerDigest := service.PluginManifestDigest(installation.Manifest)
	if providerDigest == "" || req.CapabilityKey == "" {
		return "", "", "", nil, false
	}
	schemaDigests := make(map[string]string)
	switch req.Provider {
	case "plugin_hook":
		if req.ProviderID != installationID || len(parts) != 1 || len(req.Tools) != 1 {
			return "", "", "", nil, false
		}
		for _, hook := range manifest.Contributes.Hooks {
			if hook.Key != req.CapabilityKey || hook.Transport.Type != plugincontract.TransportHTTP || !service.HookAllowsTrigger(hook, plugincontract.TriggerAgent) {
				continue
			}
			toolName := service.PluginToolName(manifest.Key, hook.Key)
			if req.Tools[0] != toolName {
				return "", "", "", nil, false
			}
			schemaDigests[hook.Key] = service.PluginSchemaDigest(hook.InputSchema)
			return installationID, installation.Version, providerDigest, schemaDigests, true
		}
	case "plugin_mcp":
		if len(parts) != 2 || parts[1] != req.CapabilityKey || len(req.Tools) == 0 {
			return "", "", "", nil, false
		}
		var approvals pluginMCPApprovalDocument
		if json.Unmarshal(installation.McpApprovals, &approvals) != nil {
			return "", "", "", nil, false
		}
		approved, exists := approvals[req.CapabilityKey]
		if !exists {
			return "", "", "", nil, false
		}
		approvedByName := make(map[string]remotemcp.Tool, len(approved.Tools))
		for _, tool := range approved.Tools {
			approvedByName[tool.Name] = tool
		}
		seen := make(map[string]bool, len(req.Tools))
		for _, name := range req.Tools {
			tool, exists := approvedByName[name]
			if !exists || seen[name] {
				return "", "", "", nil, false
			}
			seen[name] = true
			schemaDigests[name] = tool.SchemaDigest
		}
		return req.ProviderID, installation.Version, providerDigest, schemaDigests, true
	}
	return "", "", "", nil, false
}

func multicaDatasetToolSchemaDigest(name string) string {
	for _, tool := range datasettools.All() {
		if tool.Name == name {
			return datasettools.SchemaDigest(tool.InputSchema)
		}
	}
	return ""
}

func isUniqueSubset(values, allowed []string) bool {
	allow := make(map[string]struct{}, len(allowed))
	for _, value := range allowed {
		allow[value] = struct{}{}
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := allow[value]; !ok {
			return false
		}
		if _, exists := seen[value]; exists {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

func capabilityBindingResponses(bindings []db.AgentCapabilityBinding) []agentCapabilityBindingResponse {
	responses := make([]agentCapabilityBindingResponse, 0, len(bindings))
	for _, binding := range bindings {
		responses = append(responses, capabilityBindingResponse(binding))
	}
	return responses
}

func capabilityBindingResponse(binding db.AgentCapabilityBinding) agentCapabilityBindingResponse {
	var tools []string
	_ = json.Unmarshal(binding.ToolAllowlist, &tools)
	var schemaDigests map[string]string
	_ = json.Unmarshal(binding.SchemaDigests, &schemaDigests)
	if tools == nil {
		tools = []string{}
	}
	if schemaDigests == nil {
		schemaDigests = map[string]string{}
	}
	return agentCapabilityBindingResponse{
		ID: uuidToString(binding.ID), Provider: binding.Provider, ProviderID: binding.ProviderID,
		ProviderVersion: binding.ProviderVersion, ProviderDigest: binding.ProviderDigest,
		CapabilityKey: binding.CapabilityKey, Tools: tools, SchemaDigests: schemaDigests,
		Enabled: binding.Enabled, Revision: binding.Revision,
	}
}

func containsAgentCapabilityTool(tools []string, wanted string) bool {
	for _, tool := range tools {
		if tool == wanted {
			return true
		}
	}
	return false
}
