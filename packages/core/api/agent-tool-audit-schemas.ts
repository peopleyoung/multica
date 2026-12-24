import { z } from "zod";

export const AgentToolInvocationAuditPageSchema = z.object({
  items: z.array(z.object({
    id: z.string().min(1),
    task_id: z.string().min(1),
    originator_user_id: z.string().min(1),
    provider: z.string().min(1),
    provider_id: z.string().min(1),
    provider_version: z.string().min(1),
    capability_key: z.string().min(1),
    tool_name: z.string().min(1),
    input_digest: z.string().regex(/^[0-9a-f]{64}$/),
    result_digest: z.string(),
    outcome: z.enum(["succeeded", "failed", "denied", "interrupted"]),
    error_code: z.string(),
    duration_ms: z.number().int().nonnegative(),
    created_at: z.string(),
  })).transform(items => items.map(item => ({
    id: item.id,
    taskId: item.task_id,
    originatorUserId: item.originator_user_id,
    provider: item.provider,
    providerId: item.provider_id,
    providerVersion: item.provider_version,
    capabilityKey: item.capability_key,
    toolName: item.tool_name,
    inputDigest: item.input_digest,
    resultDigest: item.result_digest,
    outcome: item.outcome,
    errorCode: item.error_code,
    durationMs: item.duration_ms,
    createdAt: item.created_at,
  }))),
  next_cursor: z.string().optional().default(""),
}).transform(value => ({ items: value.items, nextCursor: value.next_cursor }));

export type AgentToolInvocationAuditPage = z.infer<typeof AgentToolInvocationAuditPageSchema>;
