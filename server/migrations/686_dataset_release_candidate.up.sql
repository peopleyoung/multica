CREATE TABLE dataset_release_candidate (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    asset_id UUID NOT NULL,
    asset_version_id UUID NOT NULL,
    annotation_task_id UUID NOT NULL,
    validation_report_id UUID NOT NULL,
    source_manifest_digest TEXT NOT NULL CHECK (source_manifest_digest ~ '^[0-9a-f]{64}$'),
    annotation_snapshot_digest TEXT NOT NULL CHECK (annotation_snapshot_digest ~ '^[0-9a-f]{64}$'),
    candidate_manifest_digest TEXT CHECK (candidate_manifest_digest IS NULL OR candidate_manifest_digest ~ '^[0-9a-f]{64}$'),
    frozen_revision BIGINT NOT NULL CHECK (frozen_revision > 0),
    status TEXT NOT NULL CHECK (status IN ('preparing', 'pending_review', 'approved', 'changes_requested', 'invalidated', 'published')),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_by UUID NOT NULL,
    reviewed_by UUID,
    decision_reason TEXT NOT NULL DEFAULT '',
    reviewed_at TIMESTAMPTZ,
    published_revision BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE dataset_release_candidate_event (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    candidate_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    action TEXT NOT NULL CHECK (action IN ('preparing', 'prepared', 'approved', 'changes_requested', 'published', 'invalidated')),
    actor_id UUID NOT NULL,
    details JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(details) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
