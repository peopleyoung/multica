package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/harness"
	"github.com/multica-ai/multica/server/pkg/llm"
)

type uploadFailureClient struct{}

type gatewayTransportFailureClient struct {
	err    error
	status int
}

func (c gatewayTransportFailureClient) Do(req *http.Request) (*http.Response, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &http.Response{StatusCode: c.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Timed out reading request body; private-provider-detail","type":"invalid_request_error"}}`)), Request: req}, nil
}

func TestHarnessGatewayReportsTransportFailuresSafely(t *testing.T) {
	for _, tc := range []struct {
		name     string
		upstream gatewayTransportFailureClient
		status   int
		code     string
	}{
		{"connection-reset", gatewayTransportFailureClient{err: syscall.ECONNRESET}, 502, "model_transport_error"},
		{"early-eof", gatewayTransportFailureClient{err: io.ErrUnexpectedEOF}, 502, "model_transport_error"},
		{"network-timeout", gatewayTransportFailureClient{err: context.DeadlineExceeded}, 408, "model_request_timeout"},
		{"upstream-408", gatewayTransportFailureClient{status: 408}, 408, "model_request_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machine, token := "gateway-transport-"+tc.name, "mdt_gateway_transport_"+tc.name
			rt := dbfx.Runtime(t, "transport", testutil.Cols{"daemon_id": machine})
			a := dbfx.Agent(t, "transport", rt)
			stamp := time.Now().UTC().Truncate(time.Microsecond)
			taskID := dbfx.Task(t, a, testutil.Cols{"runtime_id": rt, "issue_id": dbfx.Issue(t, "transport", nil), "status": "running", "attempt": 1, "dispatched_at": stamp})
			dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
			h := *testHandler
			h.LLM = llm.New(llm.Config{BaseURL: "http://model.invalid", DefaultModel: "fixture", HTTPClient: tc.upstream, Capabilities: llm.Capabilities{API: "responses", StreamingToolCalls: true, ContextTokens: 8192, MaxOutputTokens: 1024, MaxToolArgumentBytes: 1024, MaxTools: 2}})
			r := testutil.JSONRequest(http.MethodPost, "/gateway", `{"model":"fixture","max_output_tokens":128,"input":"test","stream":true}`)
			r.Header.Set("Authorization", "Bearer "+token)
			r = r.WithContext(middleware.WithDaemonContext(r.Context(), testWorkspaceID, machine))
			r = testutil.WithURLParams(r, "taskId", taskID, "attempt", "1", "dispatch", stamp.Format(time.RFC3339Nano), "*", "responses")
			var result struct {
				Error struct{ Type, Code, Message string }
			}
			response := testutil.Call(t, h.HarnessModelProxy, r).Want(tc.status).JSON(&result)
			if result.Error.Code != tc.code || result.Error.Type == "invalid_request_error" || strings.Contains(response.Body.String(), "private-provider-detail") {
				t.Fatalf("transport failure mislabeled or provider text exposed: %s", response.Body.String())
			}
		})
	}
}

func (uploadFailureClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.Join(llm.ErrUploadTimeout, errors.New("private-provider-detail"))
}

func TestHarnessGatewayReportsUploadTimeoutSafely(t *testing.T) {
	const machine, token = "harness-upload-test", "mdt_harness_upload_fixture"
	rt := dbfx.Runtime(t, "gateway upload", testutil.Cols{"daemon_id": machine})
	a := dbfx.Agent(t, "gateway upload", rt)
	issue := dbfx.Issue(t, "gateway upload", nil)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	taskID := dbfx.Task(t, a, testutil.Cols{"runtime_id": rt, "issue_id": issue, "status": "running", "attempt": 1, "dispatched_at": stamp})
	dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
	h := *testHandler
	h.LLM = llm.New(llm.Config{BaseURL: "http://model.invalid", DefaultModel: "fixture", HTTPClient: uploadFailureClient{}, Capabilities: llm.Capabilities{API: "responses", StreamingToolCalls: true, ContextTokens: 8192, MaxOutputTokens: 1024, MaxToolArgumentBytes: 1024, MaxTools: 2}})
	r := testutil.JSONRequest(http.MethodPost, "/gateway", `{"model":"fixture","max_output_tokens":128,"input":"test","stream":true}`)
	r.Header.Set("Authorization", "Bearer "+token)
	r = r.WithContext(middleware.WithDaemonContext(r.Context(), testWorkspaceID, machine))
	r = testutil.WithURLParams(r, "taskId", taskID, "attempt", "1", "dispatch", stamp.Format(time.RFC3339Nano), "*", "responses")
	var result struct {
		Error struct{ Type, Code, Message string }
	}
	response := testutil.Call(t, h.HarnessModelProxy, r).Want(http.StatusRequestTimeout).JSON(&result)
	if response.Header().Get("X-Should-Retry") != "false" || result.Error.Code != "model_upload_timeout" || !strings.Contains(result.Error.Message, "upload") || strings.Contains(result.Error.Message, "private-provider-detail") {
		t.Fatalf("upload failure contract or redaction broken: %+v", result)
	}
}

func TestHarnessGatewayRejectsOversizeWithoutRetry(t *testing.T) {
	const machine, token = "harness-size-test", "mdt_harness_size_fixture"
	rt := dbfx.Runtime(t, "gateway size", testutil.Cols{"daemon_id": machine})
	a := dbfx.Agent(t, "gateway size", rt)
	issue := dbfx.Issue(t, "gateway size", nil)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	taskID := dbfx.Task(t, a, testutil.Cols{"runtime_id": rt, "issue_id": issue, "status": "running", "attempt": 1, "dispatched_at": stamp})
	dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
	h := *testHandler
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("oversized request reached the provider")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer provider.Close()
	h.LLM = llm.New(llm.Config{BaseURL: provider.URL, DefaultModel: "fixture", Capabilities: llm.Capabilities{API: "responses", StreamingToolCalls: true, ContextTokens: 8192, MaxOutputTokens: 1024, MaxToolArgumentBytes: 1024, MaxTools: 2}})
	for _, tc := range []struct {
		name string
		size int
	}{
		{"incoming", llm.MaxRequestBytes + 1},
		{"after-store-normalization", llm.MaxRequestBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"fixture","max_output_tokens":128,"input":"%s"}`, strings.Repeat("A", tc.size-len(`{"model":"fixture","max_output_tokens":128,"input":""}`)))
			r := testutil.JSONRequest(http.MethodPost, "/gateway", body)
			r.Header.Set("Authorization", "Bearer "+token)
			r = r.WithContext(middleware.WithDaemonContext(r.Context(), testWorkspaceID, machine))
			r = testutil.WithURLParams(r, "taskId", taskID, "attempt", "1", "dispatch", stamp.Format(time.RFC3339Nano), "*", "responses")
			var result struct {
				Error string `json:"error"`
			}
			response := testutil.Call(t, h.HarnessModelProxy, r).Want(http.StatusRequestEntityTooLarge).JSON(&result)
			if response.Header().Get("X-Should-Retry") != "false" || !strings.Contains(result.Error, "32 MiB") {
				t.Fatalf("missing actionable nonretryable error: header=%q error=%q", response.Header().Get("X-Should-Retry"), result.Error)
			}
		})
	}
}

func TestHarnessGatewayChecksCurrentClaimAndAuthority(t *testing.T) {
	for _, name := range []string{"active", "attempt", "dispatch", "daemon", "revoked-token", "offline", "agent-rebound", "agent-archived", "workspace", "runtime-protocol"} {
		t.Run(name, func(t *testing.T) {
			machine, token := "harness-gateway-"+name, "mdt_harness_fixture_"+name
			rt := dbfx.Runtime(t, "gateway", testutil.Cols{"daemon_id": machine})
			a := dbfx.Agent(t, "gateway", rt)
			issue := dbfx.Issue(t, "gateway", nil)
			stamp := time.Now().UTC().Truncate(time.Microsecond)
			taskID := dbfx.Task(t, a, testutil.Cols{"runtime_id": rt, "issue_id": issue, "status": "running", "attempt": 3, "dispatched_at": stamp})
			dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
			claim := harness.Claim{Attempt: 3, DispatchedAt: stamp.Format(time.RFC3339Nano)}
			workspace := testWorkspaceID
			switch name {
			case "attempt":
				claim.Attempt++
			case "dispatch":
				claim.DispatchedAt = stamp.Add(-time.Second).Format(time.RFC3339Nano)
			case "daemon":
				machine = "different-daemon"
			case "revoked-token":
				dbfx.Exec(t, "DELETE FROM daemon_token WHERE token_hash=$1", auth.HashToken(token))
			case "offline":
				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline' WHERE id=$1", rt)
			case "agent-rebound":
				other := dbfx.Runtime(t, "other")
				dbfx.Exec(t, "UPDATE agent SET runtime_id=$1 WHERE id=$2", other, a)
			case "agent-archived":
				dbfx.Exec(t, "UPDATE agent SET archived_at=now() WHERE id=$1", a)
			case "workspace":
				workspace = "00000000-0000-0000-0000-000000000001"
			case "runtime-protocol":
				dbfx.Exec(t, "UPDATE agent_runtime SET metadata='{}'::jsonb WHERE id=$1", rt)
			}
			r := httptest.NewRequest(http.MethodPost, "/gateway", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			r = r.WithContext(middleware.WithDaemonContext(context.Background(), workspace, machine))
			task, err := testHandler.loadHarnessRun(r, taskID, claim)
			if name == "active" {
				if err != nil || uuidToString(task.ID) != taskID {
					t.Fatal("active claim rejected", err)
				}
			} else if err == nil {
				t.Fatal("stale or revoked authority admitted")
			}
		})
	}
}
