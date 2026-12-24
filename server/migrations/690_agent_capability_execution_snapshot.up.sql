ALTER TABLE agent_capability_binding
    ADD COLUMN removed_at TIMESTAMPTZ,
    ADD COLUMN revocation_generation BIGINT NOT NULL DEFAULT 0 CHECK (revocation_generation >= 0);

ALTER TABLE plugin_installation
    ADD COLUMN authorization_generation BIGINT NOT NULL DEFAULT 0 CHECK (authorization_generation >= 0);

CREATE TABLE agent_capability_execution_snapshot (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    agent_id UUID NOT NULL,
    runtime_id UUID NOT NULL,
    task_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    entries JSONB NOT NULL CHECK (jsonb_typeof(entries) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
