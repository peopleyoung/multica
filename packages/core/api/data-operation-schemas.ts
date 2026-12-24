import { z } from "zod";

export const DataOperationSchema = z.object({
  id: z.string().min(1),
  workspace_id: z.string().min(1),
  asset_id: z.string().min(1),
  source_version_id: z.string().min(1),
  source_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/),
  operation: z.string().min(1),
  options: z.record(z.string(), z.unknown()),
  status: z.string().min(1),
  revision: z.number().int().positive(),
  progress: z.record(z.string(), z.unknown()),
  report: z.record(z.string(), z.unknown()),
  output_version_id: z.string().optional(),
  output_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/).optional(),
  attempts: z.number().int().nonnegative(),
  error_code: z.string().optional(),
  retryable: z.boolean(),
  created_by: z.string().min(1),
}).transform(value => ({
  id: value.id,
  workspaceId: value.workspace_id,
  assetId: value.asset_id,
  sourceVersionId: value.source_version_id,
  sourceManifestDigest: value.source_manifest_digest,
  operation: value.operation,
  options: value.options,
  status: value.status,
  revision: value.revision,
  progress: value.progress,
  report: value.report,
  ...(value.output_version_id ? { outputVersionId: value.output_version_id } : {}),
  ...(value.output_manifest_digest ? { outputManifestDigest: value.output_manifest_digest } : {}),
  attempts: value.attempts,
  errorCode: value.error_code ?? "",
  retryable: value.retryable,
  createdBy: value.created_by,
}));

export type DataOperation = z.infer<typeof DataOperationSchema>;

export interface CreateDataOperationInput {
  assetId: string;
  assetVersionId: string;
  fileIds?: string[];
  operation: "inspect" | "clean" | "unzip" | "extract_video_frames";
  options?: Record<string, unknown>;
  idempotencyKey: string;
}
