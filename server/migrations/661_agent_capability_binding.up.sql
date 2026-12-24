CREATE TABLE agent_capability_binding (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    agent_id UUID NOT NULL,
    provider TEXT NOT NULL CHECK (provider IN ('plugin_hook', 'plugin_mcp', 'multica')),
    provider_id TEXT NOT NULL,
    provider_version TEXT NOT NULL DEFAULT '',
    provider_digest TEXT NOT NULL DEFAULT '',
    capability_key TEXT NOT NULL,
    tool_allowlist JSONB NOT NULL DEFAULT '[]'::jsonb,
    schema_digests JSONB NOT NULL DEFAULT '{}'::jsonb,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    revision BIGINT NOT NULL DEFAULT 1,
    bound_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (jsonb_typeof(tool_allowlist) = 'array'),
    CHECK (jsonb_typeof(schema_digests) = 'object')
);
