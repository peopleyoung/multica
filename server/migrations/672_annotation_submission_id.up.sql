CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS annotation_submission_id_unique
    ON annotation_submission (id);
