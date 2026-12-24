CREATE INDEX CONCURRENTLY IF NOT EXISTS annotation_task_item_claimed
    ON annotation_task_item (workspace_id, task_id, claimed_by, ordinal)
    WHERE status = 'claimed' AND claimed_by IS NOT NULL;
