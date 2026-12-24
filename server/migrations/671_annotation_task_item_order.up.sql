CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_item_order_unique
    ON annotation_task_item (workspace_id, task_id, ordinal);
