CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_capability_binding_id
    ON agent_capability_binding (id);
