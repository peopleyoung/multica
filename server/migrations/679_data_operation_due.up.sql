CREATE INDEX CONCURRENTLY IF NOT EXISTS data_operation_due
    ON data_operation_run (created_at, id)
    WHERE status IN ('queued', 'running');
