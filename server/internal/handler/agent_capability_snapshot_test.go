package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestAgentCapabilitySnapshotPreservesBoundPluginTools(t *testing.T) {
	ctx := t.Context()
	installationID := installExamplePlugin(t, exampleServers{
		sentinel: quietServer(t, func(http.ResponseWriter, *http.Request) {}),
		metrics:  metricsServer(t),
	})
	installation, err := testHandler.PluginService.InstallationForWorkspace(ctx, parseUUID(testWorkspaceID), installationID)
	if err != nil {
		t.Fatal(err)
	}
	approval, _ := json.Marshal(map[string]any{
		"tools": []string{"query_timeseries"}, "expected_installation_version": installation.Version,
		"expected_manifest_digest":          service.PluginManifestDigest(installation.Manifest),
		"expected_authorization_generation": installation.AuthorizationGeneration,
		"schema_digests":                    map[string]string{"query_timeseries": discoveredMCPDigest(t, installation, "metrics", "query_timeseries")},
		"managed_assets_digests":            map[string]string{"query_timeseries": discoveredMCPManagedAssetsDigest(t, installation, "metrics", "query_timeseries")},
	})
	testutil.Call(t, testHandler.ApprovePluginMCPTools, pluginHandlerRequest(http.MethodPut, "/tools", approval, map[string]string{
		"id": testWorkspaceID, "installationId": installationID, "hookKey": "metrics",
	})).Want(http.StatusOK)

	runtimeID := dbfx.Runtime(t, "capability snapshot runtime")
	agentID := dbfx.Agent(t, "capability snapshot agent", runtimeID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID})
	dbfx.Cleanup(t, "DELETE FROM agent_capability_binding WHERE agent_id=$1", agentID)
	dbfx.Cleanup(t, "DELETE FROM agent_capability_execution_snapshot WHERE task_id=$1", taskID)
	workspace, agent := parseUUID(testWorkspaceID), parseUUID(agentID)
	hookKey := "correlate_deploys"
	tools, err := testHandler.PluginService.AgentHookTools(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var hookName string
	for _, tool := range tools {
		if tool.InstallationID == installationID && tool.HookKey == hookKey {
			hookName = tool.Name
		}
	}
	if hookName == "" {
		t.Fatal("fixture has no agent-trigger HTTP hook")
	}
	bind := func(provider, providerID, key, tool string, enabled bool, revision int64) agentCapabilityBindingResponse {
		t.Helper()
		agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
		if err != nil {
			t.Fatal(err)
		}
		bindingRequest := saveAgentCapabilityBindingRequest{
			Provider: provider, ProviderID: providerID, CapabilityKey: key, Tools: []string{tool},
		}
		_, version, digest, schemaDigests, valid := testHandler.validateAgentCapabilityBinding(
			pluginHandlerRequest(http.MethodPut, "/capabilities", nil, map[string]string{"id": agentID}), agent, bindingRequest,
		)
		if !valid {
			t.Fatalf("test capability %s/%s is unavailable", provider, key)
		}
		body, err := json.Marshal(map[string]any{
			"provider": provider, "provider_id": providerID, "capability_key": key,
			"provider_version": version, "provider_digest": digest,
			"tools": []string{tool}, "schema_digests": schemaDigests,
			"enabled": enabled, "expected_revision": revision,
		})
		if err != nil {
			t.Fatal(err)
		}
		var out agentCapabilityBindingResponse
		request := pluginHandlerRequest(http.MethodPut, "/capabilities", body, map[string]string{"id": agentID})
		testutil.Call(t, testHandler.SaveAgentCapability, testutil.WithHeaders(request, "X-Workspace-ID", testWorkspaceID)).Want(http.StatusOK).JSON(&out)
		return out
	}
	hook := bind("plugin_hook", installationID, hookKey, hookName, true, 0)
	staleReview, err := json.Marshal(map[string]any{
		"provider": hook.Provider, "provider_id": hook.ProviderID, "provider_version": hook.ProviderVersion,
		"provider_digest": "stale-manifest-digest", "capability_key": hook.CapabilityKey,
		"tools": hook.Tools, "schema_digests": hook.SchemaDigests,
		"enabled": true, "expected_revision": hook.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	staleRequest := pluginHandlerRequest(http.MethodPut, "/capabilities", staleReview, map[string]string{"id": agentID})
	testutil.Call(t, testHandler.SaveAgentCapability, testutil.WithHeaders(staleRequest, "X-Workspace-ID", testWorkspaceID)).Want(http.StatusConflict)
	mcpProvider := installationID + ":metrics"
	bind("plugin_mcp", mcpProvider, "metrics", "query_timeseries", true, 0)

	task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	var response AgentTaskResponse
	if err := testHandler.snapshotClaimedAgentCapabilities(ctx, task, testWorkspaceID, &response); err != nil {
		t.Fatal(err)
	}
	if len(response.PluginHookTools) != 1 || response.PluginHookTools[0].Name != hookName ||
		len(response.RemoteMCPConnections) != 1 || len(response.RemoteMCPConnections[0].ApprovedTools) != 1 {
		t.Fatalf("unexpected claimed tools: hooks=%+v connections=%+v", response.PluginHookTools, response.RemoteMCPConnections)
	}
	entry, err := testHandler.agentCapabilityExecutionEntry(ctx, task.ID, workspace, agent, installationID, hookKey, "")
	if err != nil || entry.SchemaDigest != service.PluginSchemaDigest(response.PluginHookTools[0].InputSchema) {
		t.Fatalf("hook contract changed after JSONB round trip: %v", err)
	}
	if err := testHandler.authorizeAgentCapabilityTaskTool(ctx, task.ID, workspace, agent, mcpProvider, "list_alerts"); !errors.Is(err, errAgentCapabilityRevoked) {
		t.Fatalf("unbound MCP tool was authorized: %v", err)
	}

	disabled := bind("plugin_hook", installationID, hookKey, hookName, false, hook.Revision)
	bind("plugin_hook", installationID, hookKey, hookName, true, disabled.Revision)
	if _, err := testHandler.agentCapabilityExecutionEntry(ctx, task.ID, workspace, agent, installationID, hookKey, ""); !errors.Is(err, errAgentCapabilityRevoked) {
		t.Fatalf("re-enabling the binding restored old access: %v", err)
	}
	if err := testHandler.authorizeAgentCapabilityTaskTool(ctx, task.ID, workspace, agent, mcpProvider, "query_timeseries"); err != nil {
		t.Fatalf("revoking a hook affected another binding: %v", err)
	}

	installation, err = testHandler.PluginService.InstallationForWorkspace(ctx, parseUUID(testWorkspaceID), installationID)
	if err != nil {
		t.Fatal(err)
	}
	approval, _ = json.Marshal(map[string]any{
		"tools": []string{}, "expected_installation_version": installation.Version,
		"expected_manifest_digest":          service.PluginManifestDigest(installation.Manifest),
		"expected_authorization_generation": installation.AuthorizationGeneration,
		"schema_digests":                    map[string]string{},
		"managed_assets_digests":            map[string]string{},
	})
	testutil.Call(t, testHandler.ApprovePluginMCPTools, pluginHandlerRequest(http.MethodPut, "/tools", approval, map[string]string{
		"id": testWorkspaceID, "installationId": installationID, "hookKey": "metrics",
	})).Want(http.StatusOK)
	if err := testHandler.authorizeAgentCapabilityTaskTool(ctx, task.ID, workspace, agent, mcpProvider, "query_timeseries"); !errors.Is(err, errAgentCapabilityRevoked) {
		t.Fatalf("withdrawing MCP approval did not revoke the existing snapshot: %v", err)
	}
	nextTaskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID})
	dbfx.Cleanup(t, "DELETE FROM agent_capability_execution_snapshot WHERE task_id=$1", nextTaskID)
	nextTask, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(nextTaskID))
	if err != nil {
		t.Fatal(err)
	}
	// Exercise a claim response already populated with stale connections.
	nextResponse := AgentTaskResponse{RemoteMCPConnections: response.RemoteMCPConnections}
	if err := testHandler.snapshotClaimedAgentCapabilities(ctx, nextTask, testWorkspaceID, &nextResponse); err != nil {
		t.Fatal(err)
	}
	if len(nextResponse.RemoteMCPConnections) != 0 {
		t.Fatalf("withdrawn approvals appeared in a new snapshot: %+v", nextResponse.RemoteMCPConnections)
	}
}

func discoveredMCPDigest(t *testing.T, installation db.PluginInstallation, hookKey, toolName string) string {
	t.Helper()
	tools, err := testHandler.PluginService.DiscoverMCPHookTools(t.Context(), installation, hookKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if tool.Name == toolName {
			return tool.SchemaDigest
		}
	}
	t.Fatalf("MCP tool %q was not discovered", toolName)
	return ""
}

func discoveredMCPManagedAssetsDigest(t *testing.T, installation db.PluginInstallation, hookKey, toolName string) string {
	t.Helper()
	tools, err := testHandler.PluginService.DiscoverMCPHookTools(t.Context(), installation, hookKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if tool.Name == toolName {
			return managedAssetsDigest(tool.ManagedAssets)
		}
	}
	t.Fatalf("MCP tool %q was not discovered", toolName)
	return ""
}
