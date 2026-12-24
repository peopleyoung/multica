-- name: CountActiveNativeDatasetWorkers :one
SELECT
    (SELECT count(*)::bigint
     FROM data_operation_run
     WHERE operation <> 'plugin' AND status = 'running' AND lease_until > now())
    +
    (SELECT count(*)::bigint
     FROM annotation_release_preparation
     WHERE status = 'running' AND lease_until > now());
