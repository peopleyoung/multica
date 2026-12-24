ALTER TABLE annotation_release_preparation
    ADD COLUMN archive_checkpoint JSONB NOT NULL DEFAULT '{}'::jsonb
    CHECK (jsonb_typeof(archive_checkpoint) = 'object');
