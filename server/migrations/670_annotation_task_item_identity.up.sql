CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_item_identity_unique
    ON annotation_task_item (workspace_id, task_id, asset_file_id);
