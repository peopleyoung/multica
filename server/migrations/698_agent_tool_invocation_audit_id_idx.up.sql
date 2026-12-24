CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS agent_tool_invocation_audit_id_idx
    ON agent_tool_invocation_audit (workspace_id, task_id, id);
