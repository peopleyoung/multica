CREATE INDEX CONCURRENTLY IF NOT EXISTS annotation_validation_report_task
    ON annotation_validation_report (workspace_id, task_id, created_at DESC, id DESC);
