package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

func TestRecordAgentToolInvocationAuditStoresDigestsNotPayloads(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID := dbid.NewV7()
	fixture.Workspace(t, "Audit test", "tool-audit-"+workspaceID.String(), testutil.Cols{"id": workspaceID})

	input := []byte(`{"secret":"raw-input-must-not-be-stored"}`)
	result := []byte(`{"secret":"raw-result-must-not-be-stored"}`)
	started := time.Now().Add(-25 * time.Millisecond)
	err := RecordAgentToolInvocationAudit(ctx, queries, AgentToolInvocationAuditInput{
		WorkspaceID: workspaceID, TaskID: dbid.NewV7(), AgentID: dbid.NewV7(), RuntimeID: dbid.NewV7(),
		OriginatorUserID: dbid.NewV7(), CapabilitySnapshotID: dbid.NewV7(), BindingID: dbid.NewV7(),
		Provider: "multica", ProviderID: "dataset_annotation", ProviderVersion: "2",
		ProviderDigest: strings.Repeat("a", 64), CapabilityKey: "dataset_tools", ToolName: "inspect",
		SchemaDigest: strings.Repeat("b", 64), Input: input, Result: result, Outcome: "succeeded", StartedAt: started,
	})
	if err != nil {
		t.Fatal(err)
	}

	var stored string
	var inputDigest, resultDigest string
	if err := pool.QueryRow(ctx, `SELECT to_jsonb(a)::text, input_digest, result_digest
		FROM agent_tool_invocation_audit a WHERE workspace_id=$1`, workspaceID).Scan(&stored, &inputDigest, &resultDigest); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "raw-input-must-not-be-stored") || strings.Contains(stored, "raw-result-must-not-be-stored") {
		t.Fatalf("audit row contains raw payload: %s", stored)
	}
	if inputDigest != digestToolInvocationPayload(input) || resultDigest != digestToolInvocationPayload(result) {
		t.Fatalf("unexpected payload digests input=%q result=%q", inputDigest, resultDigest)
	}
}

func TestRecordAgentToolInvocationAuditNormalizesRemoteDigestPrefix(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID := dbid.NewV7()
	fixture.Workspace(t, "Audit digest test", "tool-audit-digest-"+workspaceID.String(), testutil.Cols{"id": workspaceID})
	if err := RecordAgentToolInvocationAudit(ctx, queries, AgentToolInvocationAuditInput{
		WorkspaceID: workspaceID, TaskID: dbid.NewV7(), AgentID: dbid.NewV7(), RuntimeID: dbid.NewV7(),
		OriginatorUserID: dbid.NewV7(), CapabilitySnapshotID: dbid.NewV7(), BindingID: dbid.NewV7(),
		Provider: "plugin_mcp", ProviderID: "installation:hook", ProviderVersion: "1",
		ProviderDigest: "sha256:" + strings.Repeat("a", 64), CapabilityKey: "hook",
		ToolName: "transform", SchemaDigest: "sha256:" + strings.Repeat("b", 64),
		Input: []byte(`{}`), Outcome: "denied", StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	var providerDigest, schemaDigest string
	if err := pool.QueryRow(ctx, `SELECT provider_digest, schema_digest FROM agent_tool_invocation_audit WHERE workspace_id=$1`, workspaceID).Scan(&providerDigest, &schemaDigest); err != nil {
		t.Fatal(err)
	}
	if providerDigest != strings.Repeat("a", 64) || schemaDigest != strings.Repeat("b", 64) {
		t.Fatalf("digest prefixes were not normalized: provider=%q schema=%q", providerDigest, schemaDigest)
	}
}

func TestListAgentToolInvocationAuditUsesAgentScopedCursor(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID := dbid.NewV7()
	agentID := dbid.NewV7()
	fixture.Workspace(t, "Audit pagination test", "tool-audit-page-"+workspaceID.String(), testutil.Cols{"id": workspaceID})

	for index := range 3 {
		input := AgentToolInvocationAuditInput{
			WorkspaceID: workspaceID, TaskID: dbid.NewV7(), AgentID: agentID, RuntimeID: dbid.NewV7(),
			OriginatorUserID: dbid.NewV7(), CapabilitySnapshotID: dbid.NewV7(), BindingID: dbid.NewV7(),
			Provider: "multica", ProviderID: "dataset_annotation", ProviderVersion: "2",
			ProviderDigest: strings.Repeat("a", 64), CapabilityKey: "dataset_tools", ToolName: "inspect",
			SchemaDigest: strings.Repeat("b", 64), Input: []byte(`{}`), Outcome: "succeeded",
			StartedAt: time.Now().Add(time.Duration(index) * time.Millisecond),
		}
		if err := RecordAgentToolInvocationAudit(ctx, queries, input); err != nil {
			t.Fatal(err)
		}
	}

	first, err := queries.ListAgentToolInvocationAuditForAgent(ctx, db.ListAgentToolInvocationAuditForAgentParams{
		WorkspaceID: workspaceID, AgentID: agentID, PageLimit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 {
		t.Fatalf("first audit page has %d entries, want 2", len(first))
	}
	cursor := first[1].ID
	second, err := queries.ListAgentToolInvocationAuditForAgent(ctx, db.ListAgentToolInvocationAuditForAgentParams{
		WorkspaceID: workspaceID, AgentID: agentID, CursorID: cursor, PageLimit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].ID == first[0].ID || second[0].ID == first[1].ID {
		t.Fatalf("cursor page did not contain only the remaining audit entry: %+v", second)
	}
}
