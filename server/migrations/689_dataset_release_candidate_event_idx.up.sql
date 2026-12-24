CREATE INDEX CONCURRENTLY IF NOT EXISTS dataset_release_candidate_event_history
    ON dataset_release_candidate_event (workspace_id, candidate_id, revision DESC);
