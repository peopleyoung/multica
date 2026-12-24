-- name: CreateAgentToolInvocationAudit :exec
INSERT INTO agent_tool_invocation_audit (
    id, workspace_id, task_id, agent_id, runtime_id, originator_user_id,
    capability_snapshot_id, binding_id, provider, provider_id,
    provider_version, provider_digest, installation_id, capability_key,
    tool_name, schema_digest, input_digest, result_digest, outcome,
    error_code, duration_ms
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
    $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21
);

-- name: ListAgentToolInvocationAuditForTask :many
SELECT * FROM agent_tool_invocation_audit
WHERE workspace_id = $1 AND task_id = $2
ORDER BY created_at, id;

-- name: ListAgentToolInvocationAuditForAgent :many
SELECT audit.* FROM agent_tool_invocation_audit audit
WHERE audit.workspace_id = $1 AND audit.agent_id = $2
  AND (sqlc.narg(cursor_id)::uuid IS NULL OR
       (audit.created_at, audit.id) < (
           SELECT cursor.created_at, cursor.id FROM agent_tool_invocation_audit cursor
           WHERE cursor.workspace_id = $1 AND cursor.agent_id = $2 AND cursor.id = sqlc.narg(cursor_id)
       ))
ORDER BY audit.created_at DESC, audit.id DESC
LIMIT sqlc.arg(page_limit);

-- name: DeleteAgentToolInvocationAuditByWorkspace :exec
DELETE FROM agent_tool_invocation_audit WHERE workspace_id = $1;
