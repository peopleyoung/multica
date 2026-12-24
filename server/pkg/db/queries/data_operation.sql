-- name: CreateDataOperation :one
INSERT INTO data_operation_run (
    id, workspace_id, asset_id, source_version_id, source_manifest_digest,
    source_files, operation, options, request_digest, idempotency_key, created_by,
    origin_agent_task_id, origin_capability_snapshot_id
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: CreatePluginDataOperation :one
INSERT INTO data_operation_run (
    id, workspace_id, asset_id, source_version_id, source_manifest_digest,
    source_files, operation, options, request_digest, idempotency_key, created_by,
    origin_agent_task_id, origin_capability_snapshot_id, plugin_execution,
    plugin_token_hash, plugin_grant_until, plugin_deadline_at, status, attempts, lease_token
) VALUES (
    $1, $2, $3, $4, $5, $6, 'plugin', $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, 'running', 1, $1
)
RETURNING *;

-- name: GetDataOperation :one
SELECT * FROM data_operation_run
WHERE workspace_id = $1 AND id = $2;

-- name: ListDataOperationsForAssetVersion :many
SELECT * FROM data_operation_run
WHERE workspace_id = $1 AND asset_id = $2
  AND (source_version_id = $3 OR output_version_id = $3)
ORDER BY created_at DESC, id DESC
LIMIT 100;

-- name: GetDataOperationByIdempotencyKey :one
SELECT * FROM data_operation_run
WHERE workspace_id = $1 AND created_by = $2 AND idempotency_key = $3;

-- name: HasIncompleteDataOperationOutput :one
SELECT EXISTS (
    SELECT 1 FROM data_operation_run
    WHERE workspace_id = $1 AND asset_id = $2 AND output_version_id = $3
      AND status <> 'succeeded'
);

-- name: HasIncompletePluginDataOperationOutput :one
SELECT EXISTS (
    SELECT 1 FROM data_operation_run
    WHERE workspace_id = $1 AND asset_id = $2 AND output_version_id = $3
      AND operation = 'plugin' AND status <> 'succeeded'
);

-- name: AttachDataOperationOutputVersion :execrows
UPDATE data_operation_run
SET output_version_id = $4
WHERE workspace_id = $1 AND id = $2 AND lease_token = $3 AND status = 'running'
  AND (output_version_id IS NULL OR output_version_id = $4);

-- name: AttachPluginDataOperationOutput :one
UPDATE data_operation_run
SET output_version_id = $3, output_plan = $4, revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND operation = 'plugin' AND status = 'running'
  AND output_version_id IS NULL AND NOT cancel_requested
  AND plugin_deadline_at > clock_timestamp()
RETURNING *;

-- name: RenewPluginDataOperationGrant :one
UPDATE data_operation_run
SET plugin_grant_until = LEAST(plugin_deadline_at, sqlc.arg(grant_until)::timestamptz)
WHERE workspace_id = $1 AND id = $2 AND operation = 'plugin' AND status = 'running'
  AND NOT cancel_requested AND plugin_grant_until > clock_timestamp()
RETURNING *;

-- name: ExpirePluginDataOperations :many
WITH due AS (
    SELECT workspace_id, id FROM data_operation_run
    WHERE operation = 'plugin' AND status = 'running' AND plugin_deadline_at <= now()
    ORDER BY plugin_deadline_at, id
    LIMIT 100
    FOR UPDATE SKIP LOCKED
)
UPDATE data_operation_run r
SET status = 'failed', error_code = 'plugin_deadline_exceeded', lease_token = NULL,
    revision = revision + 1, updated_at = now(), finished_at = now()
FROM due
WHERE r.workspace_id = due.workspace_id AND r.id = due.id
RETURNING r.*;

-- name: ScheduleDataOperationStagingCleanup :exec
INSERT INTO asset_cleanup_intent (
    id, workspace_id, store_id, object_key, backend_upload_id, not_before, mode
) VALUES ($1, $2, $3, $4, '', now() + interval '30 days', 'object')
ON CONFLICT (id) DO NOTHING;

-- name: LockDataOperation :one
SELECT * FROM data_operation_run
WHERE workspace_id = $1 AND id = $2
FOR UPDATE;

-- name: PauseDataOperation :one
UPDATE data_operation_run
SET status = CASE WHEN status = 'queued' THEN 'paused' ELSE status END,
    pause_requested = CASE WHEN status = 'running' THEN TRUE ELSE FALSE END,
    revision = revision + 1,
    updated_at = now(),
    finished_at = CASE WHEN status = 'queued' THEN now() ELSE finished_at END
WHERE workspace_id = $1 AND id = $2 AND revision = $3
  AND operation <> 'plugin' AND status IN ('queued', 'running')
RETURNING *;

-- name: ResumeDataOperation :one
UPDATE data_operation_run
SET status = 'queued', pause_requested = FALSE, cancel_requested = FALSE,
    retryable = FALSE, error_code = '', revision = revision + 1,
    updated_at = now(), finished_at = NULL
WHERE workspace_id = $1 AND id = $2 AND revision = $3
  AND operation <> 'plugin' AND (status = 'paused' OR (status = 'failed' AND retryable))
RETURNING *;

-- name: CancelDataOperation :one
UPDATE data_operation_run
SET status = CASE WHEN operation = 'plugin' OR status IN ('queued', 'paused') THEN 'cancelled' ELSE status END,
    cancel_requested = status = 'running' AND operation <> 'plugin',
    lease_token = CASE WHEN operation = 'plugin' THEN NULL ELSE lease_token END,
    revision = revision + 1,
    updated_at = now(),
    finished_at = CASE WHEN operation = 'plugin' OR status IN ('queued', 'paused') THEN now() ELSE finished_at END
WHERE workspace_id = $1 AND id = $2 AND revision = $3
  AND status IN ('queued', 'running', 'paused')
RETURNING *;

-- name: ClaimNextDataOperation :one
WITH candidate AS (
    SELECT id FROM data_operation_run
    WHERE operation <> 'plugin'
      AND ((status = 'queued' AND NOT pause_requested AND NOT cancel_requested)
        OR (status = 'running' AND (lease_until IS NULL OR lease_until <= now())))
    ORDER BY created_at, id
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
UPDATE data_operation_run r
SET status = 'running', attempts = attempts + 1,
    lease_token = sqlc.arg(lease_token),
    lease_until = sqlc.arg(lease_until), updated_at = now()
FROM candidate c
WHERE r.id = c.id
RETURNING r.*;

-- name: RenewDataOperationLease :one
UPDATE data_operation_run
SET lease_until = sqlc.arg(lease_until), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND lease_token = $3 AND status = 'running'
RETURNING *;

-- name: SaveDataOperationProgress :execrows
UPDATE data_operation_run
SET progress = $4, report = $5, output_version_id = $6, output_plan = $7,
    output_manifest_digest = $8, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND lease_token = $3 AND status = 'running';

-- name: FinishDataOperation :one
UPDATE data_operation_run
SET status = CASE WHEN cancel_requested THEN 'cancelled' WHEN pause_requested THEN 'paused' ELSE sqlc.arg(status)::text END,
    progress = CASE WHEN cancel_requested OR pause_requested THEN progress ELSE sqlc.arg(progress)::jsonb END,
    report = CASE WHEN cancel_requested OR pause_requested THEN report ELSE sqlc.arg(report)::jsonb END,
    output_manifest_digest = COALESCE(sqlc.narg(output_manifest_digest)::text, output_manifest_digest),
    error_code = CASE WHEN cancel_requested OR pause_requested THEN '' ELSE sqlc.arg(error_code)::text END,
    retryable = CASE WHEN cancel_requested OR pause_requested THEN FALSE ELSE sqlc.arg(retryable)::boolean END,
    lease_token = NULL, lease_until = NULL,
    pause_requested = FALSE, cancel_requested = FALSE,
    revision = revision + 1, updated_at = now(),
    finished_at = CASE WHEN cancel_requested THEN now() WHEN pause_requested THEN NULL
        WHEN sqlc.arg(status)::text IN ('succeeded', 'failed', 'cancelled') THEN now() ELSE NULL END
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id)
  AND lease_token = sqlc.arg(lease_token) AND status = 'running'
RETURNING *;

-- name: CreateDataOperationResultSupplement :one
-- The exact running AgentTask is locked before its result message is created.
-- The capability check keeps this on runtimes that negotiated durable task
-- supplements. The operation ID is the request key, so retrying completion
-- cannot inject duplicate instructions.
WITH target AS MATERIALIZED (
    SELECT operation.id AS operation_id, operation.workspace_id,
           task.id AS task_id, task.issue_id, task.runtime_id,
           task.trigger_comment_id
    FROM data_operation_run operation
    JOIN agent_task_queue task ON task.id = operation.origin_agent_task_id
    JOIN task_supplement_capability capability ON capability.task_id = task.id
      AND capability.workspace_id = operation.workspace_id
      AND capability.issue_id = task.issue_id
      AND capability.capability = 'task-supplement-v1'
    WHERE operation.workspace_id = @workspace_id
      AND operation.id = @operation_id
      AND operation.status IN ('succeeded', 'failed', 'cancelled')
      AND task.status = 'running'
    FOR UPDATE OF task
), touched_issue AS (
    UPDATE issue
    SET updated_at = now(),
        revision = revision + 1,
        last_activity_at = GREATEST(COALESCE(last_activity_at, updated_at), now())
    FROM target
    WHERE issue.id = target.issue_id
      AND issue.workspace_id = target.workspace_id
    RETURNING issue.id, issue.workspace_id
), inserted_comment AS (
    INSERT INTO comment (
        issue_id, workspace_id, author_type, author_id, content, type,
        parent_id, source_task_id
    )
    SELECT target.issue_id, target.workspace_id, 'system',
           '00000000-0000-0000-0000-000000000000'::uuid,
           @content, 'system', target.trigger_comment_id, target.task_id
    FROM target
    JOIN touched_issue ON touched_issue.id = target.issue_id
    RETURNING id, issue_id, workspace_id
), inserted_supplement AS (
    INSERT INTO task_supplement (
        task_id, workspace_id, issue_id, comment_id, author_id,
        client_request_id, status
    )
    SELECT target.task_id, target.workspace_id, target.issue_id,
           inserted_comment.id,
           '00000000-0000-0000-0000-000000000000'::uuid,
           target.operation_id, 'pending'
    FROM target
    JOIN inserted_comment ON inserted_comment.issue_id = target.issue_id
    RETURNING task_id
)
SELECT target.runtime_id, target.task_id
FROM target
JOIN inserted_supplement ON inserted_supplement.task_id = target.task_id;

-- name: DeleteDataOperationsByWorkspace :exec
DELETE FROM data_operation_run WHERE workspace_id = $1;

-- name: CancelQueuedDataOperationsForWorkspaceDeletion :exec
UPDATE data_operation_run
SET status = 'cancelled', pause_requested = FALSE, cancel_requested = FALSE,
    retryable = FALSE, error_code = 'workspace_deleted',
    lease_token = NULL, lease_until = NULL, revision = revision + 1,
    updated_at = now(), finished_at = now()
WHERE workspace_id = $1 AND (status IN ('queued', 'paused') OR (operation = 'plugin' AND status = 'running'));

-- name: RequestRunningDataOperationCancellationForWorkspaceDeletion :exec
UPDATE data_operation_run
SET pause_requested = FALSE, cancel_requested = TRUE,
    revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND status = 'running';

-- name: DeleteTerminalDataOperationsForWorkspace :exec
DELETE FROM data_operation_run
WHERE workspace_id = $1 AND status IN ('succeeded', 'failed', 'cancelled');

-- name: PruneDeletedWorkspaceDataOperation :execrows
DELETE FROM data_operation_run r
WHERE r.workspace_id = $1 AND r.id = $2
  AND r.status IN ('succeeded', 'failed', 'cancelled')
  AND NOT EXISTS (SELECT 1 FROM workspace w WHERE w.id = r.workspace_id);
