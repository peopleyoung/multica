package handler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

func TestListAgentToolInvocationAuditReturnsOnlyBoundedSummaries(t *testing.T) {
	ctx := t.Context()
	scope := newAssetTestScope(t)
	fixture := testutil.New(testPool, scope.ws, scope.owner)
	runtimeID := fixture.Runtime(t, "Audit runtime", testutil.Cols{"owner_id": scope.owner, "visibility": "public"})
	agentID := fixture.Agent(t, "Audit agent", runtimeID)
	if err := service.RecordAgentToolInvocationAudit(ctx, testHandler.Queries, service.AgentToolInvocationAuditInput{
		WorkspaceID: parseUUID(scope.ws), TaskID: dbid.NewV7(), AgentID: parseUUID(agentID), RuntimeID: parseUUID(runtimeID),
		OriginatorUserID: parseUUID(scope.owner), CapabilitySnapshotID: dbid.NewV7(), BindingID: dbid.NewV7(),
		Provider: "multica", ProviderID: "dataset_annotation", ProviderVersion: "2", ProviderDigest: strings.Repeat("a", 64),
		CapabilityKey: "dataset_tools", ToolName: "inspect", SchemaDigest: strings.Repeat("b", 64),
		Input: []byte(`{"private":"must-not-be-returned"}`), Result: []byte(`{"private":"must-not-be-returned"}`),
		Outcome: "succeeded", DurationMS: 12, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Items []agentToolInvocationAuditResponse `json:"items"`
		Next  string                             `json:"next_cursor"`
	}
	testutil.Call(t, testHandler.ListAgentToolInvocationAudit,
		scope.request(http.MethodGet, "/", scope.owner, nil, "id", agentID),
	).Want(http.StatusOK).JSON(&response)
	if len(response.Items) != 1 || response.Items[0].ToolName != "inspect" || response.Items[0].Outcome != "succeeded" ||
		response.Items[0].DurationMS != 12 || response.Items[0].InputDigest == "" {
		t.Fatalf("unexpected audit response: %+v", response)
	}
	if response.Items[0].ResultDigest == "" || response.Next != "" {
		t.Fatalf("missing result digest or unexpected cursor: %+v", response)
	}
}
