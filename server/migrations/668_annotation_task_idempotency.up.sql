CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_idempotency_unique
    ON annotation_task (workspace_id, created_by, idempotency_key);
