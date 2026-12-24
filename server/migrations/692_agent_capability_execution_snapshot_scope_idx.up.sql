CREATE INDEX CONCURRENTLY IF NOT EXISTS agent_capability_execution_snapshot_scope
    ON agent_capability_execution_snapshot (workspace_id, agent_id, created_at DESC);
