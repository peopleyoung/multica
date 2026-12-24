CREATE INDEX CONCURRENTLY IF NOT EXISTS plugin_data_operation_due_idx
    ON data_operation_run (plugin_deadline_at, id) WHERE operation = 'plugin' AND status = 'running';
