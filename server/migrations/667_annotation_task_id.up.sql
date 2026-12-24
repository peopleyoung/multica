CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_id_unique
    ON annotation_task (id);
