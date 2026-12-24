-- name: CreateDatasetReleaseCandidate :one
INSERT INTO dataset_release_candidate (
    id, workspace_id, asset_id, asset_version_id, annotation_task_id,
    validation_report_id, source_manifest_digest, annotation_snapshot_digest,
    candidate_manifest_digest, frozen_revision, status, created_by
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending_review', $11)
RETURNING *;

-- name: CreateAnnotationReleasePreparation :one
INSERT INTO annotation_release_preparation (
    id, workspace_id, annotation_task_id, annotation_task_revision, created_by,
    origin_agent_task_id, origin_capability_snapshot_id, source_manifest_digest,
    annotation_snapshot_digest, validation_report_id, status, progress
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'queued',jsonb_build_object('stage','queued'))
ON CONFLICT (id) DO UPDATE SET id=annotation_release_preparation.id
RETURNING *;

-- name: GetAnnotationReleasePreparation :one
SELECT * FROM annotation_release_preparation WHERE workspace_id=$1 AND id=$2;

-- name: GetLatestAnnotationReleasePreparationForTask :one
SELECT * FROM annotation_release_preparation
WHERE workspace_id=$1 AND annotation_task_id=$2
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: RenewAnnotationReleasePreparationLease :execrows
UPDATE annotation_release_preparation
SET lease_until=$4, updated_at=now()
WHERE workspace_id=$1 AND id=$2 AND lease_token=$3 AND status='running';

-- name: SaveAnnotationReleasePreparationProgress :execrows
UPDATE annotation_release_preparation
SET progress=$4, updated_at=now()
WHERE workspace_id=$1 AND id=$2 AND lease_token=$3 AND status='running';

-- name: SaveAnnotationReleaseArchiveCheckpoint :execrows
UPDATE annotation_release_preparation
SET archive_checkpoint=$4, updated_at=now()
WHERE workspace_id=$1 AND id=$2 AND lease_token=$3 AND status='running';

-- name: ScheduleAnnotationReleaseStagingCleanup :exec
INSERT INTO asset_cleanup_intent (
    id, workspace_id, store_id, object_key, backend_upload_id, not_before, mode
) VALUES ($1, $2, $3, $4, '', now() + interval '30 days', 'object')
ON CONFLICT (id) DO NOTHING;

-- name: ClaimAnnotationReleasePreparation :one
UPDATE annotation_release_preparation
SET status='running', lease_token=sqlc.arg(lease_token), lease_until=sqlc.arg(lease_until),
    attempts=attempts+1, updated_at=now(), progress=progress || jsonb_build_object('stage','packaging')
WHERE id=(
  SELECT id FROM annotation_release_preparation
  WHERE status='queued' OR (status='running' AND lease_until < now())
  ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: FinishAnnotationReleasePreparation :one
UPDATE annotation_release_preparation
SET status=$4, candidate_id=$5, error_code=$6, progress=jsonb_set(progress,'{stage}',to_jsonb($4::text),true),
    lease_token=NULL, lease_until=NULL, updated_at=now()
WHERE workspace_id=$1 AND id=$2 AND lease_token=$3 AND status='running'
RETURNING *;

-- name: RetryAnnotationReleasePreparation :execrows
UPDATE annotation_release_preparation
SET status='queued', error_code=$4, progress=progress || jsonb_build_object('stage','retrying'),
    lease_token=NULL, lease_until=NULL, updated_at=now()
WHERE workspace_id=$1 AND id=$2 AND lease_token=$3 AND status='running'
  AND attempts < sqlc.arg(max_attempts);

-- name: DeleteAnnotationReleasePreparationsByWorkspace :exec
DELETE FROM annotation_release_preparation WHERE workspace_id=$1;

-- name: CreatePreparingDatasetReleaseCandidate :one
INSERT INTO dataset_release_candidate (
    id, workspace_id, asset_id, asset_version_id, annotation_task_id,
    validation_report_id, source_manifest_digest, annotation_snapshot_digest,
    frozen_revision, status, created_by, origin_agent_task_id, origin_capability_snapshot_id, annotation_task_revision
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'preparing', $10, $11, $12, $13)
RETURNING *;

-- name: FinalizeDatasetReleaseCandidate :one
UPDATE dataset_release_candidate
SET status = 'pending_review', candidate_manifest_digest = $4,
    revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status = 'preparing'
RETURNING *;

-- name: GetDatasetReleaseCandidate :one
SELECT * FROM dataset_release_candidate WHERE workspace_id = $1 AND id = $2;

-- name: GetDatasetReleaseCandidateByTaskSnapshot :one
SELECT * FROM dataset_release_candidate
WHERE workspace_id = $1 AND annotation_task_id = $2 AND annotation_snapshot_digest = $3;

-- name: GetCompletedDatasetReleaseCandidateByTaskRevision :one
SELECT * FROM dataset_release_candidate
WHERE workspace_id = $1 AND annotation_task_id = $2 AND annotation_task_revision = $3
  AND status IN ('pending_review', 'approved', 'published')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: GetDatasetReleaseCandidateForVersion :one
SELECT * FROM dataset_release_candidate
WHERE workspace_id = $1 AND asset_id = $2 AND asset_version_id = $3
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: GetPendingDatasetReleaseCandidateForTask :one
SELECT * FROM dataset_release_candidate
WHERE workspace_id = $1 AND annotation_task_id = $2 AND status = 'pending_review'
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: GetLatestDatasetReleaseCandidateForTask :one
SELECT * FROM dataset_release_candidate
WHERE workspace_id = $1 AND annotation_task_id = $2
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: ChangeDatasetReleaseCandidateStatus :one
UPDATE dataset_release_candidate
SET status = $4, revision = revision + 1, reviewed_by = $5,
    decision_reason = $6, reviewed_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status = 'pending_review'
RETURNING *;

-- name: InvalidateDatasetReleaseCandidate :one
UPDATE dataset_release_candidate
SET status = 'invalidated', revision = revision + 1, reviewed_by = $3,
    decision_reason = $4, reviewed_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND status IN ('preparing', 'pending_review')
RETURNING *;

-- name: LockDatasetReleaseCandidate :one
SELECT * FROM dataset_release_candidate WHERE workspace_id = $1 AND id = $2 FOR UPDATE;

-- name: ReviewDatasetReleaseCandidate :one
UPDATE dataset_release_candidate
SET status = $4, revision = revision + 1, reviewed_by = $5,
    decision_reason = $6, reviewed_at = now(), updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status = 'pending_review'
RETURNING *;

-- name: SetAssetVersionReviewStatus :execrows
UPDATE asset_version SET review_status = $4
WHERE workspace_id = $1 AND asset_id = $2 AND id = $3 AND publication_status = 'draft';

-- name: SetAnnotationTaskInReview :execrows
UPDATE annotation_task SET status = 'in_review', revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status = 'submitted';

-- name: SetAnnotationTaskAccepted :execrows
UPDATE annotation_task SET status = 'accepted', revision = revision + 1, updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND status = 'in_review';

-- name: MarkDatasetReleaseCandidatePublished :one
UPDATE dataset_release_candidate
SET status = 'published', revision = revision + 1, published_revision = $4,
    updated_at = now()
WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND status = 'approved'
RETURNING *;

-- name: CreateDatasetReleaseCandidateEvent :exec
INSERT INTO dataset_release_candidate_event (
    id, workspace_id, candidate_id, revision, action, actor_id, details
) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListDatasetReleaseCandidateEvents :many
SELECT * FROM dataset_release_candidate_event
WHERE workspace_id = $1 AND candidate_id = $2
ORDER BY revision, id;

-- name: DeleteDatasetReleaseCandidateEventsByWorkspace :exec
DELETE FROM dataset_release_candidate_event WHERE workspace_id = $1;

-- name: DeleteDatasetReleaseCandidatesByWorkspace :exec
DELETE FROM dataset_release_candidate WHERE workspace_id = $1;
