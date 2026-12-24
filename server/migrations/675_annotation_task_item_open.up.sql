CREATE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_item_open
    ON annotation_task_item (workspace_id, task_id, ordinal)
    WHERE status = 'open' AND claimed_by IS NULL;
