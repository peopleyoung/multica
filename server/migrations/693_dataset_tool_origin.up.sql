ALTER TABLE data_operation_run
    ADD COLUMN origin_agent_task_id UUID,
    ADD COLUMN origin_capability_snapshot_id UUID,
    ADD CHECK ((origin_agent_task_id IS NULL) = (origin_capability_snapshot_id IS NULL));

ALTER TABLE annotation_task
    ADD COLUMN origin_agent_task_id UUID,
    ADD COLUMN origin_capability_snapshot_id UUID,
    ADD CHECK ((origin_agent_task_id IS NULL) = (origin_capability_snapshot_id IS NULL));

ALTER TABLE dataset_release_candidate
    ADD COLUMN origin_agent_task_id UUID,
    ADD COLUMN origin_capability_snapshot_id UUID,
    ADD COLUMN annotation_task_revision BIGINT CHECK (annotation_task_revision > 0),
    ADD CHECK ((origin_agent_task_id IS NULL) = (origin_capability_snapshot_id IS NULL));
