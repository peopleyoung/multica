package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

var errAgentCapabilityRevoked = errors.New("agent capability was revoked or changed")

type agentCapabilityExecutionEntry struct {
	snapshotID                  pgtype.UUID
	BindingID                   string          `json:"binding_id"`
	BindingRevision             int64           `json:"binding_revision"`
	BindingRevocationGeneration int64           `json:"binding_revocation_generation"`
	Provider                    string          `json:"provider"`
	ProviderID                  string          `json:"provider_id"`
	ProviderVersion             string          `json:"provider_version"`
	ProviderDigest              string          `json:"provider_digest"`
	CapabilityKey               string          `json:"capability_key"`
	ToolName                    string          `json:"tool_name"`
	SchemaDigest                string          `json:"schema_digest"`
	InstallationID              string          `json:"installation_id,omitempty"`
	AuthorizationGeneration     int64           `json:"authorization_generation,omitempty"`
	RequiredScopes              []string        `json:"required_scopes,omitempty"`
	ProviderManifest            json.RawMessage `json:"provider_manifest,omitempty"`
}

type agentCapabilityExecutionPayload struct {
	Entries              []agentCapabilityExecutionEntry `json:"entries"`
	PluginHookTools      []service.PluginHookTool        `json:"plugin_hook_tools"`
	RemoteMCPConnections []remotemcp.Connection          `json:"remote_mcp_connections"`
	MulticaPlatformTools []string                        `json:"multica_platform_tools"`
}

func (h *Handler) snapshotClaimedAgentCapabilities(ctx context.Context, task db.AgentTaskQueue, workspaceID string, response *AgentTaskResponse) error {
	workspace, err := util.ParseUUID(workspaceID)
	if err != nil {
		return err
	}
	snapshot, err := h.Queries.GetAgentCapabilityExecutionSnapshot(ctx, task.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		payload, payloadErr := h.newAgentCapabilityExecutionPayload(ctx, workspace, task.AgentID)
		if payloadErr != nil {
			return payloadErr
		}
		raw, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return marshalErr
		}
		// JSONB normalizes nested manifests and input schemas. Hash the payload
		// after that normalization so the broker can verify it when it reloads it.
		raw, err = h.Queries.NormalizeAgentCapabilityExecutionPayload(ctx, raw)
		if err != nil {
			return err
		}
		_, digest, digestErr := decodeAgentCapabilityExecutionPayload(raw)
		if digestErr != nil {
			return digestErr
		}
		snapshot, err = h.Queries.CreateAgentCapabilityExecutionSnapshot(ctx, db.CreateAgentCapabilityExecutionSnapshotParams{
			ID: dbid.NewV7(), WorkspaceID: workspace, AgentID: task.AgentID, RuntimeID: task.RuntimeID,
			TaskID: task.ID, Revision: 1, Digest: digest, Entries: raw,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			snapshot, err = h.Queries.GetAgentCapabilityExecutionSnapshot(ctx, task.ID)
		}
	}
	if err != nil {
		return err
	}
	if snapshot.WorkspaceID != workspace || snapshot.AgentID != task.AgentID || snapshot.RuntimeID != task.RuntimeID {
		return errAgentCapabilityRevoked
	}
	payload, digest, err := decodeAgentCapabilityExecutionPayload(snapshot.Entries)
	if err != nil || digest != snapshot.Digest {
		return errAgentCapabilityRevoked
	}
	payload, err = h.activeAgentCapabilityExecutionPayload(ctx, workspace, snapshot.AgentID, payload)
	if err != nil {
		return err
	}
	response.PluginHookTools = payload.PluginHookTools
	response.RemoteMCPConnections = payload.RemoteMCPConnections
	response.MulticaPlatformTools = payload.MulticaPlatformTools
	response.AgentCapabilitySnapshotID = uuidToString(snapshot.ID)
	response.AgentCapabilitySnapshotDigest = snapshot.Digest
	return nil
}

func decodeAgentCapabilityExecutionPayload(raw []byte) (agentCapabilityExecutionPayload, string, error) {
	var payload agentCapabilityExecutionPayload
	if json.Unmarshal(raw, &payload) != nil || len(payload.Entries) > 1000 {
		return agentCapabilityExecutionPayload{}, "", errAgentCapabilityRevoked
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return agentCapabilityExecutionPayload{}, "", err
	}
	digest := sha256.Sum256(canonical)
	return payload, hex.EncodeToString(digest[:]), nil
}

func (h *Handler) newAgentCapabilityExecutionPayload(ctx context.Context, workspaceID, agentID pgtype.UUID) (agentCapabilityExecutionPayload, error) {
	bindings, err := h.Queries.ListEnabledAgentCapabilityBindings(ctx, db.ListEnabledAgentCapabilityBindingsParams{
		WorkspaceID: workspaceID, AgentID: agentID,
	})
	if err != nil {
		return agentCapabilityExecutionPayload{}, err
	}
	payload := agentCapabilityExecutionPayload{
		Entries: []agentCapabilityExecutionEntry{}, PluginHookTools: []service.PluginHookTool{},
		RemoteMCPConnections: []remotemcp.Connection{}, MulticaPlatformTools: []string{},
	}
	installationByID := make(map[string]db.PluginInstallation)
	if len(bindings) > 0 && h.PluginService != nil && h.pluginsV1Enabled(ctx) {
		installations, err := h.Queries.ListWorkspacePluginInstallations(ctx, workspaceID)
		if err != nil {
			return agentCapabilityExecutionPayload{}, err
		}
		for _, installation := range installations {
			installationByID[uuidToString(installation.ID)] = installation
		}
	}
	for _, binding := range bindings {
		var allowed []string
		var schemaDigests map[string]string
		if json.Unmarshal(binding.ToolAllowlist, &allowed) != nil || json.Unmarshal(binding.SchemaDigests, &schemaDigests) != nil {
			continue
		}
		entryBase := agentCapabilityExecutionEntry{
			BindingID: uuidToString(binding.ID), BindingRevision: binding.Revision,
			BindingRevocationGeneration: binding.RevocationGeneration,
			Provider:                    binding.Provider, ProviderID: binding.ProviderID, ProviderVersion: binding.ProviderVersion,
			ProviderDigest: binding.ProviderDigest, CapabilityKey: binding.CapabilityKey,
		}
		var hooks []service.PluginHookTool
		var connections []remotemcp.Connection
		switch binding.Provider {
		case "multica":
			if binding.ProviderID != multicaDatasetCapabilityID || binding.CapabilityKey != multicaDatasetCapabilityKey ||
				binding.ProviderVersion != multicaDatasetProviderVer || binding.ProviderDigest != multicaDatasetProviderDigest() {
				continue
			}
		case "plugin_hook", "plugin_mcp":
			installation, ok := bindingInstallation(binding, installationByID)
			if !ok || json.Unmarshal(installation.GrantedScopes, &entryBase.RequiredScopes) != nil {
				continue
			}
			// Derive the tool definitions from the same installation row as
			// the manifest and authorization generation we pin.
			entryBase.InstallationID = uuidToString(installation.ID)
			entryBase.AuthorizationGeneration = installation.AuthorizationGeneration
			entryBase.ProviderManifest = json.RawMessage(installation.Manifest)
			if binding.Provider == "plugin_hook" {
				hooks = service.AgentHookToolsForInstallation(installation)
			} else {
				connections = service.MCPConnectionsForInstallation(installation)
			}
		default:
			continue
		}
		for _, toolName := range allowed {
			digestKey := toolName
			if binding.Provider == "plugin_hook" {
				digestKey = binding.CapabilityKey
			}
			schemaDigest := schemaDigests[digestKey]
			if toolName == "" || schemaDigest == "" {
				continue
			}
			entry := entryBase
			entry.ToolName = toolName
			entry.SchemaDigest = schemaDigest
			switch binding.Provider {
			case "multica":
				if schemaDigest != multicaDatasetToolSchemaDigest(toolName) {
					continue
				}
				payload.MulticaPlatformTools = append(payload.MulticaPlatformTools, toolName)
			case "plugin_hook":
				for _, tool := range hooks {
					if tool.Name == toolName && tool.HookKey == binding.CapabilityKey &&
						service.PluginSchemaDigest(tool.InputSchema) == entry.SchemaDigest {
						payload.PluginHookTools = append(payload.PluginHookTools, tool)
						payload.Entries = append(payload.Entries, entry)
					}
				}
				continue
			case "plugin_mcp":
				for _, connection := range connections {
					if remoteMCPBindingProviderID(connection) != binding.ProviderID {
						continue
					}
					copyConnection := connection
					copyConnection.ApprovedTools = nil
					for _, tool := range connection.ApprovedTools {
						if tool.Name == toolName && tool.SchemaDigest == entry.SchemaDigest {
							copyConnection.ApprovedTools = append(copyConnection.ApprovedTools, tool)
							payload.Entries = append(payload.Entries, entry)
						}
					}
					if len(copyConnection.ApprovedTools) > 0 {
						copyConnection.ToolSchemaDigest = service.ToolSetDigest(copyConnection.ApprovedTools)
						payload.RemoteMCPConnections = append(payload.RemoteMCPConnections, copyConnection)
					}
				}
				continue
			}
			payload.Entries = append(payload.Entries, entry)
		}
	}
	payload.RemoteMCPConnections = mergeSnapshotMCPConnections(payload.RemoteMCPConnections)
	return payload, nil
}

func mergeSnapshotMCPConnections(connections []remotemcp.Connection) []remotemcp.Connection {
	merged := make([]remotemcp.Connection, 0, len(connections))
	indexes := make(map[string]int, len(connections))
	for _, connection := range connections {
		index, exists := indexes[connection.ContributionID]
		if !exists {
			indexes[connection.ContributionID] = len(merged)
			merged = append(merged, connection)
			continue
		}
		current := &merged[index]
		current.ApprovedTools = append(current.ApprovedTools, connection.ApprovedTools...)
	}
	for index := range merged {
		tools := merged[index].ApprovedTools
		merged[index].ToolSchemaDigest = service.ToolSetDigest(tools)
	}
	return merged
}

func bindingInstallation(binding db.AgentCapabilityBinding, installations map[string]db.PluginInstallation) (db.PluginInstallation, bool) {
	id := binding.ProviderID
	if binding.Provider == "plugin_mcp" {
		var found bool
		id, _, found = strings.Cut(id, ":")
		if !found {
			return db.PluginInstallation{}, false
		}
	}
	installation, ok := installations[id]
	if !ok || !installation.Enabled || installation.Version != binding.ProviderVersion ||
		service.PluginManifestDigest(installation.Manifest) != binding.ProviderDigest {
		return db.PluginInstallation{}, false
	}
	return installation, true
}

func remoteMCPBindingProviderID(connection remotemcp.Connection) string {
	contribution := strings.TrimPrefix(connection.ContributionID, remotemcp.PluginContributionPrefix)
	parts := strings.SplitN(contribution, ":", 2)
	if len(parts) != 2 {
		return ""
	}
	return connection.InstallationID + ":" + parts[1]
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

func (h *Handler) validateAgentCapabilityExecutionEntry(ctx context.Context, workspaceID, agentID pgtype.UUID, entry agentCapabilityExecutionEntry) error {
	bindingID, err := util.ParseUUID(entry.BindingID)
	if err != nil {
		return errAgentCapabilityRevoked
	}
	binding, err := h.Queries.GetAgentCapabilityBinding(ctx, db.GetAgentCapabilityBindingParams{
		WorkspaceID: workspaceID, AgentID: agentID, ID: bindingID,
	})
	if err != nil || !binding.Enabled || binding.RemovedAt.Valid || binding.RevocationGeneration != entry.BindingRevocationGeneration {
		return errAgentCapabilityRevoked
	}
	if entry.Provider == "multica" {
		if entry.ProviderDigest != multicaDatasetProviderDigest() || entry.SchemaDigest != multicaDatasetToolSchemaDigest(entry.ToolName) {
			return errAgentCapabilityRevoked
		}
		return nil
	}
	installationID, err := util.ParseUUID(entry.InstallationID)
	if err != nil {
		return errAgentCapabilityRevoked
	}
	installation, err := h.Queries.GetPluginInstallationAuthorizationState(ctx, db.GetPluginInstallationAuthorizationStateParams{
		WorkspaceID: workspaceID, ID: installationID,
	})
	if err != nil || !installation.Enabled || installation.AuthorizationGeneration != entry.AuthorizationGeneration {
		return errAgentCapabilityRevoked
	}
	var currentScopes []string
	if json.Unmarshal(installation.GrantedScopes, &currentScopes) != nil || !stringSliceContainsAll(currentScopes, entry.RequiredScopes) {
		return errAgentCapabilityRevoked
	}
	return nil
}

func (h *Handler) activeAgentCapabilityExecutionPayload(ctx context.Context, workspaceID, agentID pgtype.UUID, payload agentCapabilityExecutionPayload) (agentCapabilityExecutionPayload, error) {
	active := agentCapabilityExecutionPayload{
		Entries: []agentCapabilityExecutionEntry{}, PluginHookTools: []service.PluginHookTool{},
		RemoteMCPConnections: []remotemcp.Connection{}, MulticaPlatformTools: []string{},
	}
	for _, entry := range payload.Entries {
		if h.validateAgentCapabilityExecutionEntry(ctx, workspaceID, agentID, entry) != nil {
			continue
		}
		active.Entries = append(active.Entries, entry)
		switch entry.Provider {
		case "multica":
			active.MulticaPlatformTools = append(active.MulticaPlatformTools, entry.ToolName)
		case "plugin_hook":
			for _, tool := range payload.PluginHookTools {
				if tool.InstallationID == entry.InstallationID && tool.Name == entry.ToolName && tool.HookKey == entry.CapabilityKey {
					active.PluginHookTools = append(active.PluginHookTools, tool)
				}
			}
		case "plugin_mcp":
			for _, connection := range payload.RemoteMCPConnections {
				if remoteMCPBindingProviderID(connection) != entry.ProviderID {
					continue
				}
				filtered := connection
				filtered.ApprovedTools = nil
				for _, tool := range connection.ApprovedTools {
					if tool.Name == entry.ToolName && tool.SchemaDigest == entry.SchemaDigest {
						filtered.ApprovedTools = append(filtered.ApprovedTools, tool)
					}
				}
				if len(filtered.ApprovedTools) > 0 {
					filtered.ToolSchemaDigest = service.ToolSetDigest(filtered.ApprovedTools)
					active.RemoteMCPConnections = append(active.RemoteMCPConnections, filtered)
				}
			}
		}
	}
	active.RemoteMCPConnections = mergeSnapshotMCPConnections(active.RemoteMCPConnections)
	return active, nil
}

func stringSliceContainsAll(values, required []string) bool {
	set := stringSet(values)
	for _, value := range required {
		if !set[value] {
			return false
		}
	}
	return true
}

func (h *Handler) authorizeAgentCapabilityTaskTool(ctx context.Context, taskID pgtype.UUID, workspaceID, agentID pgtype.UUID, providerID, toolName string) error {
	_, err := h.agentCapabilityExecutionEntry(ctx, taskID, workspaceID, agentID, providerID, "", toolName)
	return err
}

func (h *Handler) agentCapabilityExecutionEntry(ctx context.Context, taskID, workspaceID, agentID pgtype.UUID, providerID, capabilityKey, toolName string) (agentCapabilityExecutionEntry, error) {
	snapshot, err := h.Queries.GetAgentCapabilityExecutionSnapshot(ctx, taskID)
	if err != nil || snapshot.WorkspaceID != workspaceID || snapshot.AgentID != agentID {
		return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
	}
	payload, digest, err := decodeAgentCapabilityExecutionPayload(snapshot.Entries)
	if err != nil || digest != snapshot.Digest {
		return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
	}
	for _, entry := range payload.Entries {
		if (toolName == "" || entry.ToolName == toolName) &&
			(providerID != "" || entry.Provider == "multica") &&
			(providerID == "" || entry.ProviderID == providerID) &&
			(capabilityKey == "" || entry.CapabilityKey == capabilityKey) {
			if err := h.validateAgentCapabilityExecutionEntry(ctx, workspaceID, agentID, entry); err != nil {
				return agentCapabilityExecutionEntry{}, err
			}
			entry.snapshotID = snapshot.ID
			return entry, nil
		}
	}
	return agentCapabilityExecutionEntry{}, errAgentCapabilityRevoked
}

func capabilitySnapshotErrorMessage(err error) string {
	if errors.Is(err, errAgentCapabilityRevoked) {
		return "the agent capability changed before this task could start"
	}
	return fmt.Sprintf("failed to snapshot agent capabilities: %v", err)
}
