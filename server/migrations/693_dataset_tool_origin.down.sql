ALTER TABLE dataset_release_candidate
    DROP COLUMN annotation_task_revision,
    DROP COLUMN origin_capability_snapshot_id,
    DROP COLUMN origin_agent_task_id;

ALTER TABLE annotation_task
    DROP COLUMN origin_capability_snapshot_id,
    DROP COLUMN origin_agent_task_id;

ALTER TABLE data_operation_run
    DROP COLUMN origin_capability_snapshot_id,
    DROP COLUMN origin_agent_task_id;
