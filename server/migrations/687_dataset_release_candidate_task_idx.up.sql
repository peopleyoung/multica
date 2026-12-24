CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS dataset_release_candidate_task_snapshot
    ON dataset_release_candidate (workspace_id, annotation_task_id, annotation_snapshot_digest);
