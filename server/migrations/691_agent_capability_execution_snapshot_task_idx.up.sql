CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS agent_capability_execution_snapshot_task
    ON agent_capability_execution_snapshot (task_id);
