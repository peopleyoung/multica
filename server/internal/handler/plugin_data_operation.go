package handler

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

type managedAssetInput struct {
	AssetID        pgtype.UUID
	VersionID      pgtype.UUID
	FileIDs        []pgtype.UUID
	IdempotencyKey string
}

func parseManagedAssetInput(raw json.RawMessage, tool plugincontract.ManagedAssetTool) (managedAssetInput, bool) {
	var values map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil || values == nil {
		return managedAssetInput{}, false
	}
	readString := func(name string) (string, bool) {
		var value string
		item, ok := values[name]
		if !ok || json.Unmarshal(item, &value) != nil || strings.TrimSpace(value) != value || value == "" {
			return "", false
		}
		return value, true
	}
	assetID, ok := readString(tool.Arguments.AssetID)
	if !ok {
		return managedAssetInput{}, false
	}
	versionID, ok := readString(tool.Arguments.VersionID)
	if !ok {
		return managedAssetInput{}, false
	}
	idempotencyKey, ok := readString(tool.Arguments.IdempotencyKey)
	if !ok || len(idempotencyKey) > 200 {
		return managedAssetInput{}, false
	}
	asset, err := util.ParseUUID(assetID)
	if err != nil {
		return managedAssetInput{}, false
	}
	version, err := util.ParseUUID(versionID)
	if err != nil {
		return managedAssetInput{}, false
	}
	result := managedAssetInput{AssetID: asset, VersionID: version, IdempotencyKey: idempotencyKey}
	if tool.Arguments.FileIDs == "" {
		return result, true
	}
	var fileIDs []string
	if item, exists := values[tool.Arguments.FileIDs]; !exists || json.Unmarshal(item, &fileIDs) != nil {
		return managedAssetInput{}, false
	}
	result.FileIDs = make([]pgtype.UUID, 0, len(fileIDs))
	for _, fileID := range fileIDs {
		parsed, err := util.ParseUUID(fileID)
		if err != nil {
			return managedAssetInput{}, false
		}
		result.FileIDs = append(result.FileIDs, parsed)
	}
	return result, true
}

func (h *Handler) authorizePluginDataOperation(ctx context.Context, q *db.Queries, run db.DataOperationRun) error {
	execution, err := service.DecodePluginDataOperationExecution(run)
	if err != nil {
		return service.ErrDataOperationDenied
	}
	task, err := q.GetAgentTask(ctx, run.OriginAgentTaskID)
	if err != nil || task.AgentID.String() != execution.AgentID || !task.OriginatorUserID.Valid || task.OriginatorUserID != run.CreatedBy {
		return service.ErrDataOperationDenied
	}
	snapshotID, err := util.ParseUUID(execution.CapabilitySnapshotID)
	if err != nil || !run.OriginCapabilitySnapshotID.Valid || run.OriginCapabilitySnapshotID != snapshotID {
		return service.ErrDataOperationDenied
	}
	snapshot, err := q.GetAgentCapabilityExecutionSnapshot(ctx, run.OriginAgentTaskID)
	if err != nil || snapshot.ID != run.OriginCapabilitySnapshotID || snapshot.WorkspaceID != run.WorkspaceID || snapshot.AgentID != task.AgentID {
		return service.ErrDataOperationDenied
	}
	payload, digest, err := decodeAgentCapabilityExecutionPayload(snapshot.Entries)
	if err != nil || digest != snapshot.Digest {
		return service.ErrDataOperationDenied
	}
	bindingID, err := util.ParseUUID(execution.BindingID)
	if err != nil {
		return service.ErrDataOperationDenied
	}
	binding, err := q.GetAgentCapabilityBinding(ctx, db.GetAgentCapabilityBindingParams{
		WorkspaceID: run.WorkspaceID, AgentID: task.AgentID, ID: bindingID,
	})
	if err != nil || !binding.Enabled || binding.RemovedAt.Valid ||
		binding.Revision != execution.BindingRevision || binding.RevocationGeneration != execution.BindingRevocationGeneration ||
		binding.Provider != execution.Provider || binding.ProviderID != execution.ProviderID || binding.CapabilityKey != execution.CapabilityKey {
		return service.ErrDataOperationDenied
	}
	var snapshotEntry *agentCapabilityExecutionEntry
	for index := range payload.Entries {
		entry := &payload.Entries[index]
		if entry.BindingID == execution.BindingID && entry.ToolName == execution.ToolName && entry.Provider == execution.Provider && entry.CapabilityKey == execution.CapabilityKey {
			snapshotEntry = entry
			break
		}
	}
	if snapshotEntry == nil || snapshotEntry.SchemaDigest != execution.SchemaDigest || snapshotEntry.InstallationID != execution.InstallationID ||
		snapshotEntry.AuthorizationGeneration != execution.AuthorizationGeneration {
		return service.ErrDataOperationDenied
	}
	installationID, err := util.ParseUUID(execution.InstallationID)
	if err != nil {
		return service.ErrDataOperationDenied
	}
	installation, err := q.GetWorkspacePluginInstallation(ctx, db.GetWorkspacePluginInstallationParams{WorkspaceID: run.WorkspaceID, ID: installationID})
	if err != nil || !installation.Enabled || installation.Version != execution.InstallationVersion ||
		service.PluginManifestDigest(installation.Manifest) != execution.ManifestDigest || installation.AuthorizationGeneration != snapshotEntry.AuthorizationGeneration {
		return service.ErrDataOperationDenied
	}
	if !scopeSetContainsAll(installation.GrantedScopes, execution.RequiredScopes) {
		return service.ErrDataOperationDenied
	}
	manifest, err := service.ParseInstallationManifest(installation)
	if err != nil {
		return service.ErrDataOperationDenied
	}
	hook, err := service.FindHook(installation, execution.CapabilityKey)
	if err != nil || !service.HookAllowsTrigger(hook, plugincontract.TriggerAgent) {
		return service.ErrDataOperationDenied
	}
	switch execution.Provider {
	case "plugin_hook":
		if hook.Transport.Type != plugincontract.TransportHTTP || service.PluginSchemaDigest(hook.InputSchema) != execution.SchemaDigest ||
			service.PluginToolName(manifest.Key, hook.Key) != execution.ToolName {
			return service.ErrDataOperationDenied
		}
	case "plugin_mcp":
		if hook.Transport.Type != plugincontract.TransportMCP {
			return service.ErrDataOperationDenied
		}
		approved := false
		for _, connection := range service.MCPConnectionsForInstallation(installation) {
			if connection.ContributionID != remotemcp.PluginContributionPrefix+execution.InstallationID+":"+hook.Key {
				continue
			}
			for _, tool := range connection.ApprovedTools {
				if tool.Name == execution.ToolName && tool.SchemaDigest == execution.SchemaDigest && len(tool.ManagedAssets) > 0 {
					approved = true
				}
			}
		}
		if !approved {
			return service.ErrDataOperationDenied
		}
	default:
		return service.ErrDataOperationDenied
	}
	return nil
}

func scopeSetContainsAll(raw []byte, required []string) bool {
	var granted []string
	if json.Unmarshal(raw, &granted) != nil {
		return false
	}
	set := make(map[string]bool, len(granted))
	for _, scope := range granted {
		set[scope] = true
	}
	for _, scope := range required {
		if !set[scope] {
			return false
		}
	}
	return true
}
