DROP TABLE IF EXISTS agent_capability_execution_snapshot;

ALTER TABLE plugin_installation
    DROP COLUMN IF EXISTS authorization_generation;

ALTER TABLE agent_capability_binding
    DROP COLUMN IF EXISTS removed_at,
    DROP COLUMN IF EXISTS revocation_generation;
