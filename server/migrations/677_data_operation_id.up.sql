CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS data_operation_id_unique
    ON data_operation_run (id);
