CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_submission_revision_unique
    ON annotation_submission (workspace_id, task_id, item_id, revision);
