package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/harness"
	"github.com/multica-ai/multica/server/pkg/llm"
)

// This uses only an explicitly selected official distribution, local model
// stubs and isolated fixture tasks. No real model or business tool is executed.
func TestHarnessGatewayRuntimeTransportRecovery(t *testing.T) {
	root := os.Getenv("MULTICA_TEST_HARNESS_DIR")
	if root == "" {
		t.Skip("managed fake-model distribution not supplied")
	}
	d, err := harness.DistributionAt(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		recover   bool
		status    int
		wantCalls int32
		wantCode  string
	}{
		{"recovers-after-disconnect", true, 0, 2, ""},
		{"disconnect-stops-after-one-retry", false, 0, 2, "SERVER"},
		{"upstream-timeout-stops-after-one-retry", false, 408, 2, "TIMEOUT"},
		{"invalid-request-is-not-retried", false, 400, 1, "INVALID_REQUEST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if calls.Add(1) == 1 || !tc.recover {
					if tc.status == 0 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					fmt.Fprint(w, `{"error":{"message":"Timed out reading request body","type":"invalid_request_error"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"recovered\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
			}))
			defer provider.Close()
			machine, token := "transport-recovery-"+tc.name, "mdt_recovery_"+tc.name
			rt := dbfx.Runtime(t, "recovery", testutil.Cols{"daemon_id": machine})
			a := dbfx.Agent(t, "recovery", rt)
			stamp := time.Now().UTC().Truncate(time.Microsecond)
			taskID := dbfx.Task(t, a, testutil.Cols{"runtime_id": rt, "issue_id": dbfx.Issue(t, "recovery", nil), "status": "running", "attempt": 1, "dispatched_at": stamp})
			dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
			h := *testHandler
			h.LLM = llm.New(llm.Config{BaseURL: provider.URL, DefaultModel: "fake-model", Capabilities: llm.Capabilities{API: "chat_completions", StreamingToolCalls: true, ContextTokens: 32768, MaxOutputTokens: 1024, MaxToolArgumentBytes: 1024, MaxTools: 128}})
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+token)
				r = r.WithContext(middleware.WithDaemonContext(r.Context(), testWorkspaceID, machine))
				r = testutil.WithURLParams(r, "taskId", taskID, "attempt", "1", "dispatch", stamp.Format(time.RFC3339Nano), "*", strings.TrimPrefix(r.URL.Path, "/v1/"))
				h.HarnessModelProxy(w, r)
			}))
			defer gateway.Close()
			options := agent.HarnessOptions{Distribution: d, Profile: harness.Profile{Home: t.TempDir(), Gateway: gateway.URL + "/v1", Model: "fake-model", API: "chat_completions", ContextTokens: 32768, MaxOutputTokens: 1024}, Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "DSH_MULTICA_MODEL_TOKEN=fake"}}
			session, err := agent.NewHarness(options).Execute(t.Context(), "Answer briefly without using tools.", agent.ExecOptions{Cwd: t.TempDir(), Timeout: 45 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			for range session.Messages {
			}
			result := <-session.Result
			if calls.Load() != tc.wantCalls {
				t.Fatalf("retry ceiling changed: upstream calls=%d, want %d", calls.Load(), tc.wantCalls)
			}
			if tc.recover {
				if result.Status != "completed" || result.Output != "recovered" {
					t.Fatalf("transient model disconnect did not recover: %+v", result)
				}
			} else if result.Status != "failed" || !strings.Contains(result.Error, tc.wantCode) {
				t.Fatalf("wrong terminal classification: %+v", result)
			}
		})
	}
}
