ALTER TABLE data_operation_run
    DROP CONSTRAINT data_operation_run_operation_check,
    ADD COLUMN plugin_execution JSONB,
    ADD COLUMN plugin_token_hash TEXT,
    ADD COLUMN plugin_grant_until TIMESTAMPTZ,
    ADD COLUMN plugin_deadline_at TIMESTAMPTZ,
    ADD CONSTRAINT data_operation_run_operation_check CHECK (
        operation IN ('inspect', 'clean', 'unzip', 'extract_video_frames', 'plugin')
    ),
    ADD CONSTRAINT data_operation_run_plugin_execution_check CHECK (
        (operation <> 'plugin' AND plugin_execution IS NULL AND plugin_token_hash IS NULL
         AND plugin_grant_until IS NULL AND plugin_deadline_at IS NULL)
        OR
        (operation = 'plugin' AND plugin_execution IS NOT NULL AND jsonb_typeof(plugin_execution) = 'object'
         AND plugin_token_hash IS NOT NULL AND plugin_token_hash ~ '^[0-9a-f]{64}$'
         AND plugin_grant_until IS NOT NULL AND plugin_deadline_at IS NOT NULL
         AND plugin_grant_until <= plugin_deadline_at)
    );
