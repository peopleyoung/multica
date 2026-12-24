CREATE TABLE annotation_task_change_request (
    id UUID NOT NULL,
    workspace_id UUID NOT NULL,
    task_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    snapshot_digest TEXT NOT NULL CHECK (snapshot_digest ~ '^[0-9a-f]{64}$'),
    reason TEXT NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 4000),
    returned_items JSONB NOT NULL CHECK (jsonb_typeof(returned_items) = 'array' AND jsonb_array_length(returned_items) > 0),
    requested_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
