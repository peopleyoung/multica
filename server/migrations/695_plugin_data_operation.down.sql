DELETE FROM data_operation_run WHERE operation = 'plugin';

ALTER TABLE data_operation_run
    DROP CONSTRAINT data_operation_run_plugin_execution_check,
    DROP CONSTRAINT data_operation_run_operation_check,
    DROP COLUMN plugin_execution,
    DROP COLUMN plugin_token_hash,
    DROP COLUMN plugin_grant_until,
    DROP COLUMN plugin_deadline_at,
    ADD CONSTRAINT data_operation_run_operation_check CHECK (
        operation IN ('inspect', 'clean', 'unzip', 'extract_video_frames')
    );
