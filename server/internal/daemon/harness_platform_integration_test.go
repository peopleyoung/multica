package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/harness"
)

// Exercise the official Responses adapter and MCP client with a local model.
// No supplier account or production business endpoint is contacted.
func TestHarnessDistributionBusinessUpdateBody(t *testing.T) {
	root := os.Getenv("MULTICA_TEST_HARNESS_DIR")
	if root == "" {
		t.Skip("managed fake-model distribution not supplied")
	}
	distribution, err := harness.DistributionAt(root)
	if err != nil {
		t.Fatal(err)
	}
	var reads, updates, steps atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/issue" || r.Header.Get("Authorization") != "Bearer mat_test" {
			t.Error("wrong business route or identity")
			w.WriteHeader(403)
			return
		}
		switch r.Method {
		case http.MethodGet:
			reads.Add(1)
		case http.MethodPut:
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["status"] != "in_progress" {
				t.Error("invalid update reached the API")
				w.WriteHeader(400)
				return
			}
			updates.Add(1)
		default:
			t.Error("unexpected business method")
			w.WriteHeader(405)
			return
		}
		status := "backlog"
		if updates.Load() > 0 {
			status = "in_progress"
		}
		json.NewEncoder(w).Encode(map[string]string{"status": status})
	}))
	defer api.Close()
	task := Task{ID: "task", WorkspaceID: "ws", IssueID: "issue"}
	cwd := t.TempDir()
	mcp, set, err := startTaskHarnessPlatform(context.Background(), task, NewClient(api.URL), api.URL, map[string]string{"MULTICA_TOKEN": "mat_test"}, cwd, harness.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Error("wrong model protocol")
			w.WriteHeader(400)
			return
		}
		var body struct {
			Input json.RawMessage
			Tools []struct {
				Name       string
				Parameters json.RawMessage
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid model request")
			w.WriteHeader(400)
			return
		}
		found := false
		for _, tool := range body.Tools {
			if tool.Name == "mcp__multica__multica_request" {
				found = true
				if !strings.Contains(string(tool.Parameters), "body") {
					t.Error("model did not receive request body schema")
				}
			}
		}
		if !found {
			t.Error("business tool missing from model request")
		}
		step := steps.Add(1)
		var item map[string]any
		args := `{"method":"PUT","path":"/api/issues/issue"}`
		switch step {
		case 1:
		case 2:
			if !strings.Contains(string(body.Input), "Request was not sent") || !strings.Contains(string(body.Input), "body") {
				t.Error("missing body feedback did not reach the model")
			}
			if reads.Load() != 0 || updates.Load() != 0 {
				t.Error("malformed call reached the business API")
			}
			args = `{"method":"GET","path":"/api/issues/issue"}`
		case 3:
			if reads.Load() != 1 || updates.Load() != 0 || !strings.Contains(string(body.Input), "backlog") {
				t.Error("issue was not read before corrected update")
			}
			args = `{"method":"PUT","path":"/api/issues/issue","body":{"status":"in_progress"}}`
		case 4:
			if updates.Load() != 1 || !strings.Contains(string(body.Input), "in_progress") {
				t.Error("corrected update result did not reach the model")
			}
			item = map[string]any{"type": "message", "id": "msg_final", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "issue updated", "annotations": []any{}}}}
		default:
			t.Error("unexpected model retry")
			w.WriteHeader(400)
			return
		}
		if item == nil {
			item = map[string]any{"type": "function_call", "id": fmt.Sprintf("fc_%d", step), "call_id": fmt.Sprintf("call_%d", step), "name": "mcp__multica__multica_request", "arguments": args, "status": "completed"}
		}
		responseID := fmt.Sprintf("resp_%d", step)
		response := map[string]any{"id": responseID, "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 2, "total_tokens": 12, "input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": responseID, "status": "in_progress"}},
			{"type": "response.output_item.added", "output_index": 0, "item": item},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": response},
		} {
			raw, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], raw)
		}
	}))
	defer model.Close()
	options := agent.HarnessOptions{Distribution: distribution, Profile: harness.Profile{Home: t.TempDir(), Gateway: model.URL + "/v1", Model: "fake-gpt", API: "responses", ContextTokens: 1000000, MaxOutputTokens: 1024, MCP: mcp}, Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "DSH_MULTICA_MODEL_TOKEN=fake-model-token"}}
	session, err := agent.NewHarness(options).Execute(context.Background(), buildHarnessPrompt(task), agent.ExecOptions{Cwd: cwd, Timeout: 45 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for range session.Messages {
	}
	result := <-session.Result
	if result.Status != "completed" || result.Output != "issue updated" || !session.TerminalObserved() || steps.Load() != 4 || reads.Load() != 1 || updates.Load() != 1 {
		t.Fatalf("result %+v; steps=%d reads=%d updates=%d", result, steps.Load(), reads.Load(), updates.Load())
	}
}
