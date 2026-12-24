CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_capability_binding_key
    ON agent_capability_binding (workspace_id, agent_id, provider, provider_id, capability_key);
