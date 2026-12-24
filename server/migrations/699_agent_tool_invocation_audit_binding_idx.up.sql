CREATE INDEX CONCURRENTLY IF NOT EXISTS agent_tool_invocation_audit_binding_idx
    ON agent_tool_invocation_audit (workspace_id, binding_id, created_at DESC);
