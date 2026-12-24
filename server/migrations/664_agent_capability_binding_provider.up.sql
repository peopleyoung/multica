CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_capability_binding_provider
    ON agent_capability_binding (workspace_id, provider, provider_id);
