CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS dataset_release_candidate_asset_version
    ON dataset_release_candidate (workspace_id, asset_version_id);
