CREATE INDEX CONCURRENTLY IF NOT EXISTS data_operation_unfinished_output
    ON data_operation_run (workspace_id, asset_id, output_version_id)
    WHERE output_version_id IS NOT NULL AND status <> 'succeeded';
