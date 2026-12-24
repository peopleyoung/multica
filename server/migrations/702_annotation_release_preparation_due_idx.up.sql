CREATE INDEX CONCURRENTLY IF NOT EXISTS annotation_release_preparation_due_idx
ON annotation_release_preparation (created_at, id)
WHERE status IN ('queued', 'running');
