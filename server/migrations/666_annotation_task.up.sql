CREATE TABLE annotation_task (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    asset_id UUID NOT NULL,
    asset_version_id UUID NOT NULL,
    source_manifest_digest TEXT NOT NULL,
    label_schema JSONB NOT NULL CHECK (jsonb_typeof(label_schema) = 'object'),
    instructions TEXT NOT NULL DEFAULT '',
    created_by UUID NOT NULL,
    assignee_id UUID,
    idempotency_key TEXT NOT NULL CHECK (char_length(idempotency_key) BETWEEN 1 AND 200),
    request_digest TEXT NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN (
        'open', 'in_progress', 'submitted', 'in_review',
        'changes_requested', 'accepted', 'cancelled', 'failed'
    )),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE annotation_task_item (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    task_id UUID NOT NULL,
    asset_file_id UUID NOT NULL,
    relative_path TEXT NOT NULL,
    content_sha256 TEXT NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
    content_type TEXT NOT NULL,
    ordinal BIGINT NOT NULL CHECK (ordinal >= 0),
    claimed_by UUID,
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'claimed', 'submitted', 'failed')),
    draft JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(draft) = 'array'),
    draft_revision BIGINT NOT NULL DEFAULT 1 CHECK (draft_revision > 0),
    submission_revision BIGINT NOT NULL DEFAULT 0 CHECK (submission_revision >= 0),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE annotation_submission (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    task_id UUID NOT NULL,
    item_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    submitted_by UUID NOT NULL,
    annotations JSONB NOT NULL CHECK (jsonb_typeof(annotations) = 'array'),
    content_digest TEXT NOT NULL CHECK (content_digest ~ '^[0-9a-f]{64}$'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
