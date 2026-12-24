CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_capability_binding_agent
    ON agent_capability_binding (workspace_id, agent_id, enabled);
