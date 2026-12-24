package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

const (
	remoteMCPMaxRequestBytes = 1 << 20
	remoteMCPMaxCalls        = 256
	remoteMCPMaxConcurrency  = 8
)

type remoteMCPBrokerSet struct {
	servers   []*http.Server
	listeners []net.Listener
	once      sync.Once
}

type remoteMCPCredentialResolver func(context.Context, string) (http.Header, error)
type remoteMCPToolAuthorizer func(context.Context, string, string) error
type remoteMCPManagedAssetInvoker func(context.Context, string, string, json.RawMessage) (*plugincontract.ManagedAssetInvocation, error)
type remoteMCPManagedAssetCompleter func(context.Context, string, string, bool) error
type remoteMCPInvocationRecorder func(context.Context, string, string, json.RawMessage, string, string, string, int64) error

func (set *remoteMCPBrokerSet) Close() {
	if set == nil {
		return
	}
	set.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, server := range set.servers {
			_ = server.Shutdown(ctx)
		}
		for _, listener := range set.listeners {
			_ = listener.Close()
		}
	})
}

func startTaskRemoteMCPBrokers(setupCtx, lifetimeCtx context.Context, taskID, provider string, connections []remotemcp.Connection, resolveCredential remoteMCPCredentialResolver, authorizeTool remoteMCPToolAuthorizer, invokeManaged remoteMCPManagedAssetInvoker, completeManaged remoteMCPManagedAssetCompleter, recordInvocation remoteMCPInvocationRecorder, logger *slog.Logger) (json.RawMessage, []string, *remoteMCPBrokerSet, error) {
	if len(connections) == 0 {
		return nil, nil, nil, nil
	}
	set := &remoteMCPBrokerSet{}
	servers := map[string]any{}
	diagnostics := make([]string, 0)
	for _, connection := range connections {
		if !providerSupportsRemoteMCPBroker(provider) {
			message := fmt.Sprintf("Remote MCP %s is incompatible with provider %s", connection.ContributionKey, provider)
			if connection.FailurePolicy == "optional" {
				diagnostics = append(diagnostics, message)
				continue
			}
			set.Close()
			return nil, diagnostics, nil, errors.New(message)
		}
		headers := make(http.Header)
		if connection.CredentialHeader != "" && resolveCredential != nil {
			resolvedHeaders, resolveErr := resolveCredential(setupCtx, connection.ContributionID)
			if resolveErr != nil {
				message := fmt.Sprintf("Remote MCP %s credential is unavailable", connection.ContributionKey)
				if connection.FailurePolicy == "optional" {
					diagnostics = append(diagnostics, message)
					continue
				}
				set.Close()
				return nil, diagnostics, nil, fmt.Errorf("%s: %w", message, resolveErr)
			}
			headers = resolvedHeaders
		} else if connection.CredentialHeader != "" {
			message := fmt.Sprintf("Remote MCP %s credential resolver is unavailable", connection.ContributionKey)
			if connection.FailurePolicy == "optional" {
				diagnostics = append(diagnostics, message)
				continue
			}
			set.Close()
			return nil, diagnostics, nil, errors.New(message)
		}
		discovered, _, err := remotemcp.Discover(setupCtx, connection.Endpoint, connection.EndpointAllowedHosts, connection.ProtocolVersions, headers)
		if err == nil {
			err = validatePinnedRemoteMCPTools(connection.ApprovedTools, discovered)
		}
		if err != nil {
			message := fmt.Sprintf("Remote MCP %s failed startup validation", connection.ContributionKey)
			if connection.FailurePolicy == "optional" {
				diagnostics = append(diagnostics, message)
				continue
			}
			set.Close()
			return nil, diagnostics, nil, fmt.Errorf("%s: %w", message, err)
		}
		endpoint, err := remotemcp.ValidatePublicHTTPSEndpoint(setupCtx, connection.Endpoint, connection.EndpointAllowedHosts, nil)
		if err != nil {
			set.Close()
			return nil, diagnostics, nil, err
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			set.Close()
			return nil, diagnostics, nil, fmt.Errorf("listen for Remote MCP broker: %w", err)
		}
		pathToken, err := randomBrokerToken()
		if err != nil {
			_ = listener.Close()
			set.Close()
			return nil, diagnostics, nil, err
		}
		proxy := &remoteMCPProxy{
			taskID: taskID, connection: connection, endpoint: endpoint,
			client: remotemcp.NewSecureHTTPClient(endpoint), credentialHeaders: headers,
			resolveCredential: resolveCredential, authorizeTool: authorizeTool,
			invokeManaged: invokeManaged, completeManaged: completeManaged, recordInvocation: recordInvocation, path: "/" + pathToken,
			semaphore: make(chan struct{}, remoteMCPMaxConcurrency), logger: logger,
		}
		server := &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}
		set.servers = append(set.servers, server)
		set.listeners = append(set.listeners, listener)
		go func() {
			if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && logger != nil {
				logger.Warn("Remote MCP broker stopped unexpectedly", "task_id", taskID, "contribution", connection.ContributionKey, "error", serveErr)
			}
		}()
		name := remoteMCPServerName(connection)
		servers[name] = map[string]any{
			"type": "http",
			"url":  "http://" + listener.Addr().String() + proxy.path,
		}
	}
	if len(servers) == 0 {
		set.Close()
		return nil, diagnostics, nil, nil
	}
	go func() {
		<-lifetimeCtx.Done()
		set.Close()
	}()
	raw, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		set.Close()
		return nil, diagnostics, nil, err
	}
	return raw, diagnostics, set, nil
}

func providerSupportsRemoteMCPBroker(provider string) bool {
	switch provider {
	case "native", "codex", "claude", "hermes", "qoder", "mcode":
		return true
	default:
		return false
	}
}

func validatePinnedRemoteMCPTools(approved, discovered []remotemcp.Tool) error {
	available := make(map[string]remotemcp.Tool, len(discovered))
	for _, tool := range discovered {
		available[tool.Name] = tool
	}
	for _, pinned := range approved {
		current, ok := available[pinned.Name]
		if !ok {
			return fmt.Errorf("approved tool %q is missing", pinned.Name)
		}
		if current.SchemaDigest != pinned.SchemaDigest {
			return fmt.Errorf("approved tool %q schema drifted", pinned.Name)
		}
		if !bytes.Equal(current.ManagedAssets, pinned.ManagedAssets) {
			return fmt.Errorf("approved tool %q managed asset contract drifted", pinned.Name)
		}
	}
	return nil
}

func randomBrokerToken() (string, error) {
	value := make([]byte, 24)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func remoteMCPServerName(connection remotemcp.Connection) string {
	name := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, strings.ToLower(connection.ContributionKey))
	suffix := strings.ReplaceAll(connection.ContributionID, "-", "")
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	return "plugin-" + name + "-" + suffix
}

type remoteMCPProxy struct {
	taskID            string
	connection        remotemcp.Connection
	endpoint          *url.URL
	client            *http.Client
	credentialHeaders http.Header
	resolveCredential remoteMCPCredentialResolver
	authorizeTool     remoteMCPToolAuthorizer
	invokeManaged     remoteMCPManagedAssetInvoker
	completeManaged   remoteMCPManagedAssetCompleter
	recordInvocation  remoteMCPInvocationRecorder
	path              string
	semaphore         chan struct{}
	calls             atomic.Int64
	logger            *slog.Logger
}

type remoteMCPRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (proxy *remoteMCPProxy) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	started := time.Now()
	toolName := ""
	resultClass := "rejected"
	var callArguments json.RawMessage
	var auditStarted time.Time
	var auditResult []byte
	defer func() {
		if toolName != "" && proxy.recordInvocation != nil && strings.HasPrefix(proxy.connection.ContributionID, remotemcp.PluginContributionPrefix) {
			arguments := callArguments
			if len(arguments) == 0 {
				arguments = json.RawMessage(`{}`)
			}
			outcome := "failed"
			errorCode := resultClass
			if resultClass == "success" {
				outcome = "succeeded"
				errorCode = ""
			} else if resultClass == "binding_revoked" || resultClass == "schema_drift" {
				outcome = "denied"
			}
			resultDigest := ""
			if len(auditResult) > 0 {
				resultDigest = remotemcp.DigestBytes(auditResult)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := proxy.recordInvocation(ctx, proxy.connection.ContributionID, toolName, arguments, outcome, errorCode, resultDigest, time.Since(auditStarted).Milliseconds()); err != nil && proxy.logger != nil {
				proxy.logger.Error("Remote MCP invocation audit failed", "task_id", proxy.taskID, "tool", toolName, "error", err)
			}
			cancel()
		}
		if proxy.logger != nil {
			proxy.logger.Info("Remote MCP broker call",
				"task_id", proxy.taskID,
				"installation_id", proxy.connection.InstallationID,
				"contribution", proxy.connection.ContributionKey,
				"tool", toolName,
				"duration_ms", time.Since(started).Milliseconds(),
				"result_class", resultClass,
			)
		}
	}()
	if request.URL.Path != proxy.path || request.Method != http.MethodPost {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if proxy.calls.Add(1) > remoteMCPMaxCalls {
		writeRemoteMCPError(w, nil, -32002, "Remote MCP task call limit exceeded")
		return
	}
	select {
	case proxy.semaphore <- struct{}{}:
		defer func() { <-proxy.semaphore }()
	default:
		writeRemoteMCPError(w, nil, -32003, "Remote MCP concurrency limit exceeded")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, remoteMCPMaxRequestBytes+1))
	if err != nil || len(raw) > remoteMCPMaxRequestBytes {
		writeRemoteMCPError(w, nil, -32600, "Remote MCP request is invalid")
		return
	}
	var rpcRequest remoteMCPRequest
	if err := json.Unmarshal(raw, &rpcRequest); err != nil || rpcRequest.JSONRPC != "2.0" {
		writeRemoteMCPError(w, rpcRequest.ID, -32600, "Remote MCP request is invalid")
		return
	}
	if !allowedRemoteMCPMethod(rpcRequest.Method) {
		writeRemoteMCPError(w, rpcRequest.ID, -32601, "Only approved Remote MCP tools are available")
		return
	}
	pluginCall := rpcRequest.Method == "tools/call" && strings.HasPrefix(proxy.connection.ContributionID, remotemcp.PluginContributionPrefix)
	var approved remotemcp.Tool
	var managedInvocation *plugincontract.ManagedAssetInvocation
	managedDispatchConfirmed := false
	if rpcRequest.Method == "tools/call" {
		var params struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rpcRequest.Params, &params); err != nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32602, "Remote MCP tool is not approved")
			return
		}
		var ok bool
		approved, ok = proxy.approvedTool(params.Name)
		if !ok {
			writeRemoteMCPError(w, rpcRequest.ID, -32602, "Remote MCP tool is not approved")
			return
		}
		toolName = approved.Name
		if rpcRequest.Method == "tools/call" {
			var params struct {
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(rpcRequest.Params, &params)
			callArguments = params.Arguments
			auditStarted = time.Now()
		}
		if pluginCall && proxy.authorizeTool == nil {
			resultClass = "binding_revoked"
			writeRemoteMCPError(w, rpcRequest.ID, -32005, "Remote MCP tool is no longer enabled for this agent")
			return
		}
	}
	upstream, err := http.NewRequestWithContext(request.Context(), http.MethodPost, proxy.endpoint.String(), bytes.NewReader(raw))
	if err != nil {
		writeRemoteMCPError(w, rpcRequest.ID, -32603, "Remote MCP request failed")
		return
	}
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "application/json, text/event-stream")
	for _, header := range []string{"Mcp-Session-Id", "Mcp-Protocol-Version", "Last-Event-ID"} {
		if value := request.Header.Get(header); value != "" {
			upstream.Header.Set(header, value)
		}
	}
	credentialHeaders := proxy.credentialHeaders
	if proxy.connection.CredentialHeader != "" && proxy.resolveCredential != nil {
		credentialHeaders, err = proxy.resolveCredential(request.Context(), proxy.connection.ContributionID)
		if err != nil {
			resultClass = "credential_revoked"
			writeRemoteMCPError(w, rpcRequest.ID, -32005, "Remote MCP credential is revoked or unavailable")
			return
		}
	}
	for key, values := range credentialHeaders {
		for _, value := range values {
			upstream.Header.Add(key, value)
		}
	}
	upstreamHeaders := upstream.Header.Clone()
	if pluginCall {
		tools, err := remotemcp.ListTools(request.Context(), proxy.client, proxy.endpoint, upstream.Header)
		if err != nil {
			resultClass = "schema_unavailable"
			writeRemoteMCPError(w, rpcRequest.ID, -32000, "Remote MCP tool contract could not be verified")
			return
		}
		if err := validatePinnedRemoteMCPTools([]remotemcp.Tool{approved}, tools); err != nil {
			resultClass = "schema_drift"
			writeRemoteMCPError(w, rpcRequest.ID, -32004, "Remote MCP tool schema changed and requires review")
			return
		}
		if err := proxy.authorizeTool(request.Context(), proxy.connection.ContributionID, toolName); err != nil {
			resultClass = "binding_revoked"
			writeRemoteMCPError(w, rpcRequest.ID, -32005, "Remote MCP tool is no longer enabled for this agent")
			return
		}
	}
	if pluginCall && len(approved.ManagedAssets) > 0 {
		var params struct {
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(rpcRequest.Params, &params) != nil || proxy.invokeManaged == nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32602, "Managed asset tool arguments are invalid")
			return
		}
		managedInvocation, err = proxy.invokeManaged(request.Context(), proxy.connection.ContributionID, toolName, params.Arguments)
		if err != nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32005, "Managed asset operation was not authorized")
			return
		}
		if managedInvocation == nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32000, "Managed asset operation returned no result")
			return
		}
		defer func() {
			if managedInvocation == nil || managedInvocation.Run == nil {
				return
			}
			completionCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			proxy.completeManagedDispatch(completionCtx, managedInvocation, managedDispatchConfirmed)
		}()
		if managedInvocation.Grant == nil {
			writeRemoteMCPManagedRun(w, rpcRequest.ID, managedInvocation.Run)
			resultClass = "success"
			return
		}
		rpcRequest.Params, err = injectManagedAssetGrant(rpcRequest.Params, *managedInvocation.Grant)
		if err != nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32602, "Managed asset grant could not be attached")
			return
		}
		raw, err = json.Marshal(rpcRequest)
		if err != nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32602, "Managed asset request is invalid")
			return
		}
		upstream, err = http.NewRequestWithContext(request.Context(), http.MethodPost, proxy.endpoint.String(), bytes.NewReader(raw))
		if err != nil {
			writeRemoteMCPError(w, rpcRequest.ID, -32603, "Remote MCP request failed")
			return
		}
		for key, values := range upstreamHeaders {
			for _, value := range values {
				upstream.Header.Add(key, value)
			}
		}
	}
	response, err := proxy.client.Do(upstream)
	if err != nil {
		resultClass = "remote_error"
		writeRemoteMCPError(w, rpcRequest.ID, -32000, "Remote MCP service is unavailable")
		return
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, remotemcp.MaxResponseBytes+1))
	if err != nil || len(responseBody) > remotemcp.MaxResponseBytes {
		resultClass = "remote_error"
		writeRemoteMCPError(w, rpcRequest.ID, -32001, "Remote MCP response exceeded the allowed limit")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		resultClass = "remote_error"
		writeRemoteMCPError(w, rpcRequest.ID, -32000, "Remote MCP service returned an error")
		return
	}
	if rpcRequest.Method == "tools/list" {
		responseBody, err = decodeRemoteMCPSSEData(response.Header.Get("Content-Type"), responseBody)
		if err != nil {
			resultClass = "remote_error"
			writeRemoteMCPError(w, rpcRequest.ID, -32000, "Remote MCP service returned an invalid response")
			return
		}
		responseBody, err = proxy.filterToolsListResponse(responseBody)
		if err != nil {
			resultClass = "schema_drift"
			writeRemoteMCPError(w, rpcRequest.ID, -32004, "Remote MCP tool schema changed and requires review")
			return
		}
		w.Header().Set("Content-Type", "application/json")
	} else if contentType := response.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	for _, header := range []string{"Mcp-Session-Id", "Mcp-Protocol-Version"} {
		if value := response.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	managedDispatchConfirmed = managedInvocation != nil
	if rpcRequest.Method == "tools/call" {
		responseBody, err = decodeRemoteMCPSSEData(response.Header.Get("Content-Type"), responseBody)
		if err != nil {
			resultClass = "remote_error"
			writeRemoteMCPError(w, rpcRequest.ID, -32000, "Remote MCP service returned an invalid response")
			return
		}
		var toolResult struct {
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if json.Unmarshal(responseBody, &toolResult) == nil && toolResult.Result.IsError {
			resultClass = "tool_error"
		}
		auditResult = responseBody
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(responseBody)
	if resultClass != "tool_error" {
		resultClass = "success"
	}
}

func (proxy *remoteMCPProxy) completeManagedDispatch(ctx context.Context, invocation *plugincontract.ManagedAssetInvocation, confirmed bool) {
	if invocation == nil || invocation.Run == nil || proxy.completeManaged == nil {
		return
	}
	_ = proxy.completeManaged(ctx, proxy.connection.ContributionID, invocation.Run.ID, confirmed)
}

func injectManagedAssetGrant(raw json.RawMessage, grant plugincontract.ManagedAssetGrant) (json.RawMessage, error) {
	var params map[string]json.RawMessage
	if err := json.Unmarshal(raw, &params); err != nil || params == nil {
		return nil, errors.New("invalid tool call parameters")
	}
	metadata := map[string]json.RawMessage{}
	if existing := params["_meta"]; len(existing) > 0 {
		if err := json.Unmarshal(existing, &metadata); err != nil || metadata == nil {
			return nil, errors.New("invalid tool call metadata")
		}
	}
	grantJSON, err := json.Marshal(grant)
	if err != nil {
		return nil, err
	}
	metadata[plugincontract.ManagedAssetGrantMetadataKey] = grantJSON
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	params["_meta"] = metadataJSON
	return json.Marshal(params)
}

func writeRemoteMCPManagedRun(w http.ResponseWriter, id json.RawMessage, run *plugincontract.ManagedAssetRun) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	contents, _ := json.Marshal(run)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": string(contents)}}},
	})
}

func decodeRemoteMCPSSEData(contentType string, raw []byte) ([]byte, error) {
	if !strings.HasPrefix(strings.ToLower(contentType), "text/event-stream") {
		return raw, nil
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			if len(data) > 0 {
				return data, nil
			}
		}
	}
	return nil, errors.New("Remote MCP SSE response contained no data")
}

func allowedRemoteMCPMethod(method string) bool {
	switch method {
	case "initialize", "notifications/initialized", "notifications/cancelled", "ping", "tools/list", "tools/call":
		return true
	default:
		return false
	}
}

func (proxy *remoteMCPProxy) approvedTool(name string) (remotemcp.Tool, bool) {
	for _, tool := range proxy.connection.ApprovedTools {
		if tool.Name == name {
			return tool, true
		}
	}
	return remotemcp.Tool{}, false
}

func (proxy *remoteMCPProxy) filterToolsListResponse(raw []byte) ([]byte, error) {
	var response map[string]json.RawMessage
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(response["result"], &result); err != nil {
		return nil, err
	}
	var tools []struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		InputSchema json.RawMessage `json:"inputSchema"`
		Metadata    json.RawMessage `json:"_meta,omitempty"`
	}
	if err := json.Unmarshal(result["tools"], &tools); err != nil {
		return nil, err
	}
	type discoveredContract struct {
		schema  json.RawMessage
		managed json.RawMessage
	}
	byName := make(map[string]discoveredContract, len(tools))
	for _, tool := range tools {
		canonical, err := canonicalRemoteMCPJSON(tool.InputSchema)
		if err != nil {
			return nil, err
		}
		managed, err := brokerManagedAssetMetadata(tool.Metadata)
		if err != nil {
			return nil, err
		}
		byName[tool.Name] = discoveredContract{schema: canonical, managed: managed}
	}
	pinned := append([]remotemcp.Tool(nil), proxy.connection.ApprovedTools...)
	sort.Slice(pinned, func(i, j int) bool { return pinned[i].Name < pinned[j].Name })
	filtered := make([]map[string]any, 0, len(pinned))
	for _, tool := range pinned {
		current, ok := byName[tool.Name]
		if !ok || remotemcp.DigestBytes(current.schema) != tool.SchemaDigest || !bytes.Equal(current.managed, tool.ManagedAssets) {
			return nil, errors.New("tool schema drift")
		}
		filteredTool := map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": json.RawMessage(current.schema)}
		if len(tool.ManagedAssets) > 0 {
			filteredTool["_meta"] = map[string]json.RawMessage{"com.multica/managed-assets": tool.ManagedAssets}
		}
		filtered = append(filtered, filteredTool)
	}
	result["tools"], _ = json.Marshal(filtered)
	response["result"], _ = json.Marshal(result)
	return json.Marshal(response)
}

func brokerManagedAssetMetadata(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	managed, ok := metadata["com.multica/managed-assets"]
	if !ok {
		return nil, nil
	}
	return canonicalRemoteMCPJSON(managed)
}

func canonicalRemoteMCPJSON(raw json.RawMessage) (json.RawMessage, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(value)
	return json.RawMessage(canonical), err
}

func writeRemoteMCPError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message},
	})
}

func mergeTaskRemoteMCPConfig(base, overlay json.RawMessage) (json.RawMessage, error) {
	if len(overlay) == 0 {
		return base, nil
	}
	var overlayDocument struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(overlay, &overlayDocument); err != nil {
		return nil, err
	}
	baseDocument := struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}{MCPServers: map[string]json.RawMessage{}}
	trimmed := bytes.TrimSpace(base)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &baseDocument); err != nil {
			return nil, err
		}
		if baseDocument.MCPServers == nil {
			baseDocument.MCPServers = map[string]json.RawMessage{}
		}
	}
	for name, server := range overlayDocument.MCPServers {
		baseDocument.MCPServers[name] = server
	}
	return json.Marshal(baseDocument)
}
