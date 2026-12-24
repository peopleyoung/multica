CREATE INDEX CONCURRENTLY IF NOT EXISTS agent_tool_invocation_audit_task_timeline_idx
    ON agent_tool_invocation_audit (workspace_id, task_id, created_at, id);
