CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS data_operation_idempotency_unique
    ON data_operation_run (workspace_id, created_by, idempotency_key);
