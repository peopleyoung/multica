CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_change_request_id_unique
    ON annotation_task_change_request (id);
