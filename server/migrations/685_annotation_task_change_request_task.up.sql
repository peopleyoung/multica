CREATE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_change_request_task
    ON annotation_task_change_request (workspace_id, task_id, revision DESC);
