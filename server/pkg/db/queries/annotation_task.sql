-- name: CreateAnnotationTask :one
INSERT INTO annotation_task (
    id, workspace_id, asset_id, asset_version_id, source_manifest_digest,
    label_schema, instructions, created_by, assignee_id, idempotency_key, request_digest,
    origin_agent_task_id, origin_capability_snapshot_id
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: GetAnnotationTask :one
SELECT * FROM annotation_task
WHERE workspace_id = $1 AND id = $2;

-- name: GetAnnotationTaskAssetFile :one
SELECT * FROM asset_file
WHERE workspace_id = $1 AND asset_id = $2 AND version_id = $3 AND id = $4;

-- name: LockAnnotationTask :one
SELECT * FROM annotation_task
WHERE workspace_id = $1 AND id = $2
FOR UPDATE;

-- name: CancelAnnotationTask :one
UPDATE annotation_task
SET status = 'cancelled', revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3
  AND status IN ('open', 'in_progress', 'submitted', 'in_review', 'changes_requested')
RETURNING *;

-- name: FailAnnotationTask :execrows
UPDATE annotation_task
SET status = 'failed', revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2
  AND status IN ('open', 'in_progress', 'submitted', 'in_review', 'changes_requested');

-- name: GetAnnotationTaskByIdempotencyKey :one
SELECT * FROM annotation_task
WHERE workspace_id = $1 AND created_by = $2 AND idempotency_key = $3;

-- name: ListVerifiedAnnotationFiles :many
SELECT f.* FROM asset_file f
JOIN asset_object_receipt r
  ON r.workspace_id = f.workspace_id
 AND r.asset_id = f.asset_id
 AND r.version_id = f.version_id
 AND r.file_id = f.id
 AND r.detached_at IS NULL
 AND r.deleted_at IS NULL
 AND r.size_bytes = f.size_bytes
 AND r.sha256 = f.sha256
WHERE f.workspace_id = $1 AND f.asset_id = $2 AND f.version_id = $3
  AND f.id = ANY(sqlc.arg(file_ids)::uuid[])
  AND f.verification_status = 'verified'
  AND f.content_type IN ('image/png', 'image/jpeg', 'image/webp')
  AND f.size_bytes > 0 AND f.size_bytes <= 20971520
ORDER BY f.relative_path, f.id;

-- name: CreateAnnotationTaskItem :exec
INSERT INTO annotation_task_item (
    id, workspace_id, task_id, asset_file_id, relative_path, content_sha256,
    content_type, ordinal
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListAnnotationTaskItems :many
SELECT * FROM annotation_task_item
WHERE workspace_id = $1 AND task_id = $2
  AND (sqlc.narg(before_ordinal)::bigint IS NULL OR ordinal > sqlc.narg(before_ordinal))
ORDER BY ordinal
LIMIT sqlc.arg(page_limit);

-- name: GetAnnotationTaskItem :one
SELECT * FROM annotation_task_item
WHERE workspace_id = $1 AND task_id = $2 AND id = $3;

-- name: GetAnnotationTaskItemByAssetFile :one
SELECT * FROM annotation_task_item
WHERE workspace_id=$1 AND task_id=$2 AND asset_file_id=$3;

-- name: LockAnnotationTaskItem :one
SELECT * FROM annotation_task_item
WHERE workspace_id = $1 AND task_id = $2 AND id = $3
FOR UPDATE;

-- name: ClaimNextAnnotationTaskItem :one
WITH existing AS (
    SELECT i.* FROM annotation_task_item i
    WHERE i.workspace_id = $1 AND i.task_id = $2 AND i.claimed_by = $3 AND i.status = 'claimed'
    ORDER BY i.ordinal
    LIMIT 1
), candidate AS (
    SELECT i.id FROM annotation_task_item i
    JOIN annotation_task t ON t.workspace_id = i.workspace_id AND t.id = i.task_id
    WHERE i.workspace_id = $1 AND i.task_id = $2 AND i.claimed_by IS NULL AND i.status = 'open'
      AND t.status IN ('open', 'in_progress', 'changes_requested')
      AND (t.assignee_id IS NULL OR t.assignee_id = $3)
      AND NOT EXISTS (SELECT 1 FROM existing)
    ORDER BY i.ordinal
    FOR UPDATE OF i SKIP LOCKED
    LIMIT 1
), claimed AS (
    UPDATE annotation_task_item i
    SET claimed_by = $3, status = 'claimed', revision = revision + 1, updated_at = now()
    FROM candidate c
    WHERE i.workspace_id = $1 AND i.id = c.id
    RETURNING i.*
)
SELECT * FROM existing
UNION ALL
SELECT * FROM claimed
LIMIT 1;

-- name: GetClaimedAnnotationTaskItemByActor :one
SELECT * FROM annotation_task_item
WHERE workspace_id = $1 AND task_id = $2 AND claimed_by = $3 AND status = 'claimed'
ORDER BY ordinal
LIMIT 1;

-- name: AdvanceAnnotationTaskRevisionOnClaim :execrows
UPDATE annotation_task
SET status = CASE WHEN status IN ('open', 'changes_requested') THEN 'in_progress' ELSE status END,
    revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status IN ('open', 'in_progress', 'changes_requested');

-- name: ListAnnotationTaskReviewItems :many
SELECT i.id AS item_id, i.relative_path, i.ordinal, i.submission_revision,
       s.id AS submission_id, s.content_digest
FROM annotation_task_item i
JOIN LATERAL (
    SELECT id, revision, content_digest FROM annotation_submission s
    WHERE s.workspace_id = i.workspace_id AND s.task_id = i.task_id AND s.item_id = i.id
    ORDER BY s.revision DESC
    LIMIT 1
) s ON TRUE
WHERE i.workspace_id = $1 AND i.task_id = $2 AND i.status = 'submitted'
  AND (sqlc.narg(before_ordinal)::bigint IS NULL OR i.ordinal > sqlc.narg(before_ordinal))
ORDER BY i.ordinal
LIMIT sqlc.arg(page_limit);

-- name: ReopenAnnotationTaskItem :one
UPDATE annotation_task_item
SET status = 'open', claimed_by = NULL, draft = $5,
    draft_revision = draft_revision + 1, revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND task_id = $2 AND id = $3
  AND status = 'submitted' AND submission_revision = $4
RETURNING *;

-- name: SetAnnotationTaskChangesRequested :execrows
UPDATE annotation_task
SET status = 'changes_requested', revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status IN ('submitted', 'in_review');

-- name: CreateAnnotationTaskChangeRequest :one
INSERT INTO annotation_task_change_request (
    id, workspace_id, task_id, revision, snapshot_digest, reason, returned_items, requested_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetLatestAnnotationTaskChangeRequest :one
SELECT * FROM annotation_task_change_request
WHERE workspace_id = $1 AND task_id = $2
ORDER BY revision DESC
LIMIT 1;

-- name: DeleteAnnotationTaskChangeRequestsByWorkspace :exec
DELETE FROM annotation_task_change_request WHERE workspace_id = $1;

-- name: SaveAnnotationTaskDraft :one
UPDATE annotation_task_item i
SET draft = $5, draft_revision = draft_revision + 1,
    revision = revision + 1, updated_at = now()
WHERE i.workspace_id = $1 AND i.task_id = $2 AND i.id = $3
  AND i.claimed_by = $4 AND i.status = 'claimed' AND i.draft_revision = $6
  AND EXISTS (
      SELECT 1 FROM annotation_task t
      WHERE t.workspace_id = i.workspace_id AND t.id = i.task_id
        AND t.status IN ('in_progress', 'changes_requested')
  )
RETURNING i.*;

-- name: CreateAnnotationSubmission :exec
INSERT INTO annotation_submission (
    id, workspace_id, task_id, item_id, revision, submitted_by, annotations, content_digest
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: MarkAnnotationTaskItemSubmitted :one
UPDATE annotation_task_item
SET status = 'submitted', submission_revision = submission_revision + 1,
    revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND task_id = $2 AND id = $3
  AND claimed_by = $4 AND status = 'claimed' AND draft_revision = $5
RETURNING *;

-- name: MarkAnnotationTaskSubmittedWhenComplete :execrows
UPDATE annotation_task t
SET status = 'submitted', revision = revision + 1, updated_at = now()
WHERE t.workspace_id = $1 AND t.id = $2 AND t.status = 'in_progress'
  AND NOT EXISTS (
      SELECT 1 FROM annotation_task_item i
      WHERE i.workspace_id = t.workspace_id AND i.task_id = t.id AND i.status <> 'submitted'
  );

-- name: GetLatestAnnotationSubmission :one
SELECT * FROM annotation_submission
WHERE workspace_id = $1 AND task_id = $2 AND item_id = $3
ORDER BY revision DESC
LIMIT 1;

-- name: CountAnnotationTaskItems :one
SELECT count(*)::bigint AS total,
       count(*) FILTER (WHERE status = 'submitted')::bigint AS submitted,
       count(*) FILTER (WHERE status = 'claimed')::bigint AS claimed,
       count(*) FILTER (WHERE status = 'failed')::bigint AS failed
FROM annotation_task_item
WHERE workspace_id = $1 AND task_id = $2;

-- name: GetAnnotationTaskValidationSnapshot :one
SELECT COALESCE(jsonb_agg(jsonb_build_object(
    'item_id', i.id,
    'asset_file_id', i.asset_file_id,
    'relative_path', i.relative_path,
    'content_sha256', i.content_sha256,
    'content_type', i.content_type,
    'ordinal', i.ordinal,
    'item_status', i.status,
    'submission_revision', i.submission_revision,
    'submission_id', s.id,
    'submission_revision_actual', s.revision,
    'submitted_by', s.submitted_by,
    'annotations', s.annotations,
    'content_digest', s.content_digest
) ORDER BY i.ordinal), '[]'::jsonb)::jsonb
FROM annotation_task_item i
LEFT JOIN LATERAL (
    SELECT * FROM annotation_submission s
    WHERE s.workspace_id = i.workspace_id AND s.task_id = i.task_id AND s.item_id = i.id
    ORDER BY s.revision DESC
    LIMIT 1
) s ON TRUE
WHERE i.workspace_id = $1 AND i.task_id = $2;

-- name: CreateAnnotationValidationReport :one
INSERT INTO annotation_validation_report (
    id, workspace_id, task_id, source_manifest_digest, snapshot_digest,
    passed, report, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetLatestAnnotationValidationReport :one
SELECT * FROM annotation_validation_report
WHERE workspace_id = $1 AND task_id = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: GetAnnotationValidationReport :one
SELECT * FROM annotation_validation_report
WHERE workspace_id = $1 AND task_id = $2 AND id = $3;

-- name: DeleteAnnotationValidationReportsByWorkspace :exec
DELETE FROM annotation_validation_report WHERE workspace_id = $1;

-- name: DeleteAnnotationSubmissionsByWorkspace :exec
DELETE FROM annotation_submission WHERE workspace_id = $1;
-- name: DeleteAnnotationTaskItemsByWorkspace :exec
DELETE FROM annotation_task_item WHERE workspace_id = $1;
-- name: DeleteAnnotationTasksByWorkspace :exec
DELETE FROM annotation_task WHERE workspace_id = $1;
