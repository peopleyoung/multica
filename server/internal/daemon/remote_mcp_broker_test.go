package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
	"github.com/multica-ai/multica/server/pkg/remotemcp/remotemcptest"
)

func TestRemoteMCPProxyFiltersToolsAndInjectsCredential(t *testing.T) {
	fixture := remotemcptest.NewServer()
	defer fixture.Close()
	schema := json.RawMessage(`{"type":"object","properties":{}}`)
	canonical, err := canonicalRemoteMCPJSON(schema)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, _ := url.Parse(fixture.URL)
	proxy := &remoteMCPProxy{
		taskID: "task", endpoint: endpoint, client: fixture.Client(), path: "/capability",
		credentialHeaders: http.Header{"Authorization": []string{"Bearer " + remotemcptest.Credential}},
		semaphore:         make(chan struct{}, remoteMCPMaxConcurrency), logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		connection: remotemcp.Connection{
			InstallationID: "installation", ContributionKey: "fixture",
			ApprovedTools: []remotemcp.Tool{{
				Name: "fixture.read", Description: "pinned", InputSchema: canonical,
				SchemaDigest: remotemcp.DigestBytes(canonical), Risk: "read",
			}},
		},
	}

	request := httptest.NewRequest(http.MethodPost, "/capability", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "fixture.write") || !strings.Contains(response.Body.String(), "fixture.read") {
		t.Fatalf("filtered tools/list = %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "pinned") {
		t.Fatalf("tools/list did not preserve reviewed description: %s", response.Body.String())
	}

	writeSchema, err := canonicalRemoteMCPJSON(json.RawMessage(`{
		"type":"object",
		"required":["value"],
		"properties":{"value":{"type":"string"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	proxy.connection.ApprovedTools = append(proxy.connection.ApprovedTools, remotemcp.Tool{
		Name: "fixture.write", InputSchema: writeSchema, SchemaDigest: remotemcp.DigestBytes(writeSchema), Risk: "write",
	})
	writeRequest := httptest.NewRequest(http.MethodPost, "/capability", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fixture.write","arguments":{"value":"broker-write"}}}`))
	writeResponse := httptest.NewRecorder()
	proxy.ServeHTTP(writeResponse, writeRequest)
	if writes := fixture.Writes(); len(writes) != 1 || writes[0] != "broker-write" {
		t.Fatalf("fixture writes = %#v, response = %s", writes, writeResponse.Body.String())
	}
}

func TestRemoteMCPProxyRejectsUnapprovedToolWithoutCallingUpstream(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	proxy := &remoteMCPProxy{
		endpoint: endpoint, client: upstream.Client(), path: "/capability",
		semaphore:  make(chan struct{}, remoteMCPMaxConcurrency),
		connection: remotemcp.Connection{ApprovedTools: []remotemcp.Tool{{Name: "allowed"}}},
	}
	request := httptest.NewRequest(http.MethodPost, "/capability", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"denied","arguments":{"secret":"not logged"}}}`))
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if called || !strings.Contains(response.Body.String(), "not approved") {
		t.Fatalf("called=%v response=%s", called, response.Body.String())
	}
}

func TestRemoteMCPToolsListPinsManagedAssetMetadata(t *testing.T) {
	metadata := json.RawMessage(`[{"mode":"async","result":"report","arguments":{"asset_id":"asset_id","version_id":"version_id","idempotency_key":"key"}}]`)
	canonicalMetadata, err := canonicalRemoteMCPJSON(metadata)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &remoteMCPProxy{connection: remotemcp.Connection{ApprovedTools: []remotemcp.Tool{{
		Name: "transform", InputSchema: json.RawMessage(`{"type":"object"}`),
		SchemaDigest: remotemcp.DigestBytes(json.RawMessage(`{"type":"object"}`)), ManagedAssets: canonicalMetadata,
	}}}}
	raw := []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"transform","inputSchema":{"type":"object"},"_meta":{"com.multica/managed-assets":[{"mode":"async","result":"report","arguments":{"asset_id":"asset_id","version_id":"version_id","idempotency_key":"key"}}]}}]}}`)
	filtered, err := proxy.filterToolsListResponse(raw)
	if err != nil || !bytes.Contains(filtered, []byte(`"com.multica/managed-assets"`)) {
		t.Fatalf("filter tools/list = %s, %v", filtered, err)
	}
	changed := bytes.Replace(raw, []byte(`"mode":"async"`), []byte(`"mode":"sync"`), 1)
	if _, err := proxy.filterToolsListResponse(changed); err == nil {
		t.Fatal("changed managed asset metadata was accepted")
	}
}

func TestRemoteMCPManagedAssetGrantRoundTrip(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string"},"version_id":{"type":"string"},"idempotency_key":{"type":"string"}},"required":["asset_id","version_id","idempotency_key"]}`)
	canonicalSchema, err := canonicalRemoteMCPJSON(schema)
	if err != nil {
		t.Fatal(err)
	}
	metadata := json.RawMessage(`[{"mode":"sync","result":"dataset","arguments":{"asset_id":"asset_id","version_id":"version_id","idempotency_key":"idempotency_key"}}]`)
	canonicalMetadata, err := canonicalRemoteMCPJSON(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var sourceRead atomic.Bool
	grantToken := "mdat_test-managed-grant"
	grantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+grantToken {
			t.Errorf("grant API authorization = %q", r.Header.Get("Authorization"))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/dataset-runs/workspace/run/source" {
			t.Errorf("grant API path = %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		sourceRead.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"asset_id":"asset","version_id":"version","manifest_digest":"digest","files":[]}`)
	}))
	defer grantServer.Close()
	grantURL := grantServer.URL + "/dataset-runs/workspace/run"
	var forwarded atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request remoteMCPRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var result any
		switch request.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "normalize", "description": "Normalize a dataset", "inputSchema": json.RawMessage(canonicalSchema),
				"_meta": map[string]json.RawMessage{plugincontract.ManagedAssetMCPMetadataKey: canonicalMetadata},
			}}}
		case "tools/call":
			var params struct {
				Name     string                     `json:"name"`
				Metadata map[string]json.RawMessage `json:"_meta"`
			}
			if err := json.Unmarshal(request.Params, &params); err != nil || params.Name != "normalize" {
				t.Errorf("decode managed tool call: params=%s err=%v", request.Params, err)
				return
			}
			var grant plugincontract.ManagedAssetGrant
			if err := json.Unmarshal(params.Metadata[plugincontract.ManagedAssetGrantMetadataKey], &grant); err != nil {
				t.Errorf("decode injected managed grant: %v", err)
				return
			}
			if grant.Token != grantToken || grant.URL != grantURL {
				t.Errorf("injected grant = %+v", grant)
				return
			}
			apiRequest, err := http.NewRequest(http.MethodGet, grant.URL+"/source", nil)
			if err != nil {
				t.Errorf("create managed grant request: %v", err)
				return
			}
			apiRequest.Header.Set("Authorization", "Bearer "+grant.Token)
			response, err := http.DefaultClient.Do(apiRequest)
			if err != nil {
				t.Errorf("call managed grant endpoint: %v", err)
				return
			}
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Errorf("managed grant endpoint status = %d", response.StatusCode)
				return
			}
			forwarded.Add(1)
			result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "completed"}}}
		default:
			t.Errorf("unexpected MCP method %q", request.Method)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer upstream.Close()
	endpoint, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	completed := false
	proxy := &remoteMCPProxy{
		endpoint: endpoint, client: upstream.Client(), path: "/capability",
		semaphore: make(chan struct{}, remoteMCPMaxConcurrency),
		connection: remotemcp.Connection{
			ContributionID: remotemcp.PluginContributionPrefix + "installation:dataset",
			ApprovedTools: []remotemcp.Tool{{
				Name: "normalize", InputSchema: canonicalSchema,
				SchemaDigest: remotemcp.DigestBytes(canonicalSchema), ManagedAssets: canonicalMetadata,
			}},
		},
		authorizeTool: func(context.Context, string, string) error { return nil },
		invokeManaged: func(_ context.Context, contribution, tool string, args json.RawMessage) (*plugincontract.ManagedAssetInvocation, error) {
			if contribution != remotemcp.PluginContributionPrefix+"installation:dataset" || tool != "normalize" || !bytes.Contains(args, []byte(`"asset_id"`)) {
				t.Errorf("managed invocation context contribution=%q tool=%q args=%s", contribution, tool, args)
			}
			return &plugincontract.ManagedAssetInvocation{
				Run:   &plugincontract.ManagedAssetRun{ID: "run", Status: "running"},
				Grant: &plugincontract.ManagedAssetGrant{RunID: "run", URL: grantURL, Token: grantToken},
			}, nil
		},
		completeManaged: func(_ context.Context, _ string, runID string, confirmed bool) error {
			completed = runID == "run" && confirmed
			return nil
		},
	}
	request := httptest.NewRequest(http.MethodPost, "/capability", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"normalize","arguments":{"asset_id":"asset","version_id":"version","idempotency_key":"mcp-round-trip"}}}`))
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusOK || forwarded.Load() != 1 || !sourceRead.Load() || !completed {
		t.Fatalf("MCP managed round trip status=%d forwarded=%d source_read=%v completed=%v response=%s", response.Code, forwarded.Load(), sourceRead.Load(), completed, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "completed") {
		t.Fatalf("MCP managed result was not returned: %s", response.Body.String())
	}
}

func TestRemoteMCPProxyRejectsPluginSchemaDriftBeforeToolCall(t *testing.T) {
	approved := json.RawMessage(`{"properties":{},"type":"object"}`)
	var changed atomic.Bool
	var forwarded atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request remoteMCPRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "active-session" || r.Header.Get("Mcp-Protocol-Version") != "2025-03-26" {
			t.Error("schema check or invocation did not use the current session")
		}
		var result any
		switch request.Method {
		case "tools/list":
			schema := approved
			if changed.Load() {
				schema = json.RawMessage(`{"properties":{"version":{"type":"string"}},"required":["version"],"type":"object"}`)
			}
			result = map[string]any{"tools": []map[string]any{{"name": "clean", "inputSchema": schema}}}
		case "tools/call":
			forwarded.Add(1)
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": "completed"}}}
		default:
			t.Errorf("unexpected upstream method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer upstream.Close()
	endpoint, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &remoteMCPProxy{
		endpoint: endpoint, client: upstream.Client(), path: "/capability",
		semaphore: make(chan struct{}, remoteMCPMaxConcurrency),
		connection: remotemcp.Connection{
			ContributionID: remotemcp.PluginContributionPrefix + "dataset:clean",
			ApprovedTools:  []remotemcp.Tool{{Name: "clean", InputSchema: approved, SchemaDigest: remotemcp.DigestBytes(approved)}},
		},
		authorizeTool: func(context.Context, string, string) error { return nil },
	}
	send := func(body string) string {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/capability", strings.NewReader(body))
		request.Header.Set("Mcp-Session-Id", "active-session")
		request.Header.Set("Mcp-Protocol-Version", "2025-03-26")
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, request)
		return response.Body.String()
	}
	if listed := send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`); !strings.Contains(listed, `"name":"clean"`) {
		t.Fatalf("approved schema was not listed: %s", listed)
	}
	if called := send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"clean","arguments":{}}}`); !strings.Contains(called, "completed") {
		t.Fatalf("approved schema could not be invoked: %s", called)
	}
	changed.Store(true)
	called := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"clean","arguments":{}}}`)
	if forwarded.Load() != 1 || !strings.Contains(called, `"code":-32004`) {
		t.Fatalf("drifted schema received a call: forwarded=%d response=%s", forwarded.Load(), called)
	}
}

func TestRemoteMCPProxyPreservesAcceptedNotificationStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			t.Fatalf("upstream method = %s", request.Method)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	proxy := &remoteMCPProxy{
		endpoint: endpoint, client: upstream.Client(), path: "/capability",
		semaphore: make(chan struct{}, remoteMCPMaxConcurrency),
	}

	request := httptest.NewRequest(http.MethodPost, "/capability", bytes.NewBufferString(
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
	))
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusAccepted)
	}
	if response.Body.Len() != 0 {
		t.Fatalf("notification response body = %q, want empty", response.Body.String())
	}
}

func TestRemoteMCPProxyRechecksCredentialBeforeUpstreamCall(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	proxy := &remoteMCPProxy{
		endpoint: endpoint, client: upstream.Client(), path: "/capability",
		semaphore: make(chan struct{}, remoteMCPMaxConcurrency),
		connection: remotemcp.Connection{
			ContributionID: "contribution", CredentialHeader: "Authorization",
			ApprovedTools: []remotemcp.Tool{{Name: "allowed"}},
		},
		resolveCredential: func(context.Context, string) (http.Header, error) {
			return nil, errors.New("revoked")
		},
	}
	request := httptest.NewRequest(http.MethodPost, "/capability", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"allowed","arguments":{}}}`))
	response := httptest.NewRecorder()
	proxy.ServeHTTP(response, request)
	if called || !strings.Contains(response.Body.String(), "revoked or unavailable") {
		t.Fatalf("called=%v response=%s", called, response.Body.String())
	}
}

func TestRemoteMCPProviderMatrixAndConfigMerge(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "hermes", "qoder", "mcode"} {
		if !providerSupportsRemoteMCPBroker(provider) {
			t.Fatalf("provider %s must support Remote MCP", provider)
		}
	}
	if providerSupportsRemoteMCPBroker("deveco") {
		t.Fatal("unsupported provider was accepted")
	}
	merged, err := mergeTaskRemoteMCPConfig(
		json.RawMessage(`{"mcpServers":{"agent":{"command":"agent"}}}`),
		json.RawMessage(`{"mcpServers":{"plugin":{"type":"http","url":"http://127.0.0.1/mcp"}}}`),
	)
	if err != nil || !strings.Contains(string(merged), `"agent"`) || !strings.Contains(string(merged), `"plugin"`) {
		t.Fatalf("merge = %s, %v", merged, err)
	}
}

func TestDecodeRemoteMCPSSEData(t *testing.T) {
	raw, err := decodeRemoteMCPSSEData("text/event-stream; charset=utf-8", []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1}\n\n"))
	if err != nil || string(raw) != `{"jsonrpc":"2.0","id":1}` {
		t.Fatalf("decodeRemoteMCPSSEData = %q, %v", raw, err)
	}
}
