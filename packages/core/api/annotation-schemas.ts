import { z } from "zod";

export const AnnotationLabelSchema = z.object({
  id: z.string().min(1),
  name: z.string().min(1),
  color: z.string().regex(/^#[0-9a-f]{6}$/i),
});

export const AnnotationShapeSchema = z.object({
  id: z.string().min(1),
  labelId: z.string().min(1),
  type: z.enum(["rectangle", "polygon"]),
  points: z.array(z.object({ x: z.number().finite().min(0).max(50000), y: z.number().finite().min(0).max(50000) })),
}).superRefine((shape, context) => {
  if (shape.type === "rectangle") {
    const [first, second] = shape.points;
    if (shape.points.length !== 2 || !first || !second || second.x - first.x < 1 || second.y - first.y < 1) {
      context.addIssue({ code: "custom", message: "Invalid rectangle geometry" });
    }
    return;
  }
  if (shape.points.length < 3) {
    context.addIssue({ code: "custom", message: "Invalid polygon geometry" });
    return;
  }
  const area = shape.points.reduce((total, point, index, points) => {
    const next = points[(index + 1) % points.length]!;
    return total + point.x * next.y - next.x * point.y;
  }, 0);
  if (Math.abs(area) < 2) context.addIssue({ code: "custom", message: "Invalid polygon geometry" });
});

const AnnotationSubmissionSchema = z.object({
  id: z.string().min(1),
  revision: z.number().int().positive(),
  submitted_by: z.string().min(1),
  annotations: z.array(AnnotationShapeSchema),
  content_digest: z.string().regex(/^[0-9a-f]{64}$/),
  created_at: z.string(),
}).transform(value => ({
  id: value.id,
  revision: value.revision,
  submittedBy: value.submitted_by,
  annotations: value.annotations,
  contentDigest: value.content_digest,
  createdAt: value.created_at,
}));

export const AnnotationTaskSchema = z.object({
  id: z.string().min(1),
  workspace_id: z.string().min(1),
  asset_id: z.string().min(1),
  asset_version_id: z.string().min(1),
  source_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/),
  label_schema: z.object({ labels: z.array(AnnotationLabelSchema) }),
  instructions: z.string(),
  created_by: z.string().min(1),
  assignee_id: z.string().nullable(),
  status: z.string(),
  revision: z.number().int().positive(),
  created_at: z.string(),
  updated_at: z.string(),
  counts: z.object({
    total: z.number().int().nonnegative(),
    submitted: z.number().int().nonnegative(),
    claimed: z.number().int().nonnegative(),
    failed: z.number().int().nonnegative(),
  }),
  page_url: z.string(),
  can_review: z.boolean().optional().default(false),
  release_preparation: z.lazy(() => AnnotationReleasePreparationSchema).nullable().optional().default(null),
}).transform(value => ({
  id: value.id,
  workspaceId: value.workspace_id,
  assetId: value.asset_id,
  assetVersionId: value.asset_version_id,
  sourceManifestDigest: value.source_manifest_digest,
  labelSchema: value.label_schema,
  instructions: value.instructions,
  createdBy: value.created_by,
  assigneeId: value.assignee_id,
  status: value.status,
  revision: value.revision,
  createdAt: value.created_at,
  updatedAt: value.updated_at,
  counts: value.counts,
  pageUrl: value.page_url,
  canReview: value.can_review,
  releasePreparation: value.release_preparation,
}));

export const AnnotationTaskItemSchema = z.object({
  id: z.string().min(1),
  task_id: z.string().min(1),
  asset_id: z.string().min(1),
  asset_version_id: z.string().min(1),
  asset_file_id: z.string().min(1),
  relative_path: z.string().min(1),
  content_sha256: z.string().regex(/^[0-9a-f]{64}$/),
  content_type: z.string().min(1),
  ordinal: z.number().int().nonnegative(),
  claimed_by: z.string().nullable(),
  status: z.string(),
  draft: z.array(AnnotationShapeSchema),
  draft_revision: z.number().int().positive(),
  submission_revision: z.number().int().nonnegative(),
  revision: z.number().int().positive(),
  submission: AnnotationSubmissionSchema.optional(),
}).transform(value => ({
  id: value.id,
  taskId: value.task_id,
  assetId: value.asset_id,
  assetVersionId: value.asset_version_id,
  assetFileId: value.asset_file_id,
  relativePath: value.relative_path,
  contentSha256: value.content_sha256,
  contentType: value.content_type,
  ordinal: value.ordinal,
  claimedBy: value.claimed_by,
  status: value.status,
  draft: value.draft,
  draftRevision: value.draft_revision,
  submissionRevision: value.submission_revision,
  revision: value.revision,
  ...(value.submission ? { submission: value.submission } : {}),
}));

export const AnnotationValidationReportSchema = z.object({
  id: z.string().min(1),
  task_id: z.string().min(1),
  source_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/),
  snapshot_digest: z.string().regex(/^[0-9a-f]{64}$/),
  passed: z.boolean(),
  total_items: z.number().int().nonnegative(),
  submitted_items: z.number().int().nonnegative(),
  issues: z.array(z.object({ item_id: z.string().optional(), code: z.string().min(1) })),
  created_by: z.string().min(1),
  created_at: z.string(),
}).transform(value => ({
  id: value.id,
  taskId: value.task_id,
  sourceManifestDigest: value.source_manifest_digest,
  snapshotDigest: value.snapshot_digest,
  passed: value.passed,
  totalItems: value.total_items,
  submittedItems: value.submitted_items,
  issues: value.issues.map(issue => ({ ...(issue.item_id ? { itemId: issue.item_id } : {}), code: issue.code })),
  createdBy: value.created_by,
  createdAt: value.created_at,
}));

export const AnnotationReviewItemsSchema = z.object({
  items: z.array(z.object({
    item_id: z.string().min(1),
    relative_path: z.string().min(1),
    ordinal: z.number().int().nonnegative(),
    submission_revision: z.number().int().positive(),
    submission_id: z.string().min(1),
    content_digest: z.string().regex(/^[0-9a-f]{64}$/),
  })).transform(items => items.map(item => ({
    itemId: item.item_id,
    relativePath: item.relative_path,
    ordinal: item.ordinal,
    submissionRevision: item.submission_revision,
    submissionId: item.submission_id,
    contentDigest: item.content_digest,
  }))),
  next_before_ordinal: z.number().int().nonnegative().nullable().optional(),
}).transform(value => ({ items: value.items, nextBeforeOrdinal: value.next_before_ordinal ?? undefined }));

export const AnnotationTaskChangeRequestSchema = z.object({
  id: z.string().min(1),
  task_id: z.string().min(1),
  revision: z.number().int().positive(),
  snapshot_digest: z.string().regex(/^[0-9a-f]{64}$/),
  reason: z.string(),
  items: z.array(z.object({
    item_id: z.string().min(1),
    submission_id: z.string().min(1),
    submission_revision: z.number().int().positive(),
    content_digest: z.string().regex(/^[0-9a-f]{64}$/),
  })).transform(items => items.map(item => ({
    itemId: item.item_id,
    submissionId: item.submission_id,
    submissionRevision: item.submission_revision,
    contentDigest: item.content_digest,
  }))),
  requested_by: z.string().min(1),
  created_at: z.string(),
}).transform(value => ({
  id: value.id,
  taskId: value.task_id,
  revision: value.revision,
  snapshotDigest: value.snapshot_digest,
  reason: value.reason,
  items: value.items,
  requestedBy: value.requested_by,
  createdAt: value.created_at,
}));

export const AnnotationReleaseCandidateSchema = z.object({
  candidate: z.object({
    id: z.string().min(1),
    workspace_id: z.string().min(1),
    asset_id: z.string().min(1),
    asset_version_id: z.string().min(1),
    annotation_task_id: z.string().min(1),
    validation_report_id: z.string().min(1),
    source_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/),
    annotation_snapshot_digest: z.string().regex(/^[0-9a-f]{64}$/),
    candidate_manifest_digest: z.string().regex(/^[0-9a-f]{64}$/).nullable(),
    frozen_revision: z.number().int().positive(),
    status: z.string(),
    revision: z.number().int().positive(),
    created_by: z.string().min(1),
    reviewed_by: z.string().nullable(),
    decision_reason: z.string(),
    reviewed_at: z.string().nullable(),
    published_revision: z.number().int().positive().nullable(),
    created_at: z.string(),
    updated_at: z.string(),
  }),
  version: z.object({
    id: z.string().min(1),
    label: z.string(),
    revision: z.number().int().positive(),
    publication_status: z.string(),
    verification_status: z.string(),
    review_status: z.string(),
    manifest_digest: z.string().nullable(),
  }),
}).transform(value => ({
  candidate: {
    id: value.candidate.id,
    workspaceId: value.candidate.workspace_id,
    assetId: value.candidate.asset_id,
    assetVersionId: value.candidate.asset_version_id,
    taskId: value.candidate.annotation_task_id,
    validationReportId: value.candidate.validation_report_id,
    sourceManifestDigest: value.candidate.source_manifest_digest,
    snapshotDigest: value.candidate.annotation_snapshot_digest,
    manifestDigest: value.candidate.candidate_manifest_digest,
    frozenRevision: value.candidate.frozen_revision,
    status: value.candidate.status,
    revision: value.candidate.revision,
    createdBy: value.candidate.created_by,
    reviewedBy: value.candidate.reviewed_by,
    decisionReason: value.candidate.decision_reason,
    reviewedAt: value.candidate.reviewed_at,
    publishedRevision: value.candidate.published_revision,
    createdAt: value.candidate.created_at,
    updatedAt: value.candidate.updated_at,
  },
  version: {
    id: value.version.id,
    label: value.version.label,
    revision: value.version.revision,
    publicationStatus: value.version.publication_status,
    verificationStatus: value.version.verification_status,
    reviewStatus: value.version.review_status,
    manifestDigest: value.version.manifest_digest,
  },
}));

export const AnnotationReleasePreparationSchema = z.object({
  id: z.string().min(1),
  task_id: z.string().min(1),
  task_revision: z.number().int().positive(),
  status: z.enum(["queued", "running", "succeeded", "failed"]).catch("failed"),
  progress: z.record(z.string(), z.unknown()).default({}),
  error_code: z.string().default(""),
  candidate: z.lazy(() => AnnotationReleaseCandidateSchema).optional(),
}).transform(value => ({
  id: value.id,
  taskId: value.task_id,
  taskRevision: value.task_revision,
  status: value.status,
  progress: value.progress,
  errorCode: value.error_code,
  candidate: value.candidate,
}));

export type AnnotationLabel = z.infer<typeof AnnotationLabelSchema>;
export type AnnotationShape = z.infer<typeof AnnotationShapeSchema>;
export type AnnotationTask = z.infer<typeof AnnotationTaskSchema>;
export type AnnotationTaskItem = z.infer<typeof AnnotationTaskItemSchema>;
export type AnnotationValidationReport = z.infer<typeof AnnotationValidationReportSchema>;
export type AnnotationReviewItem = z.infer<typeof AnnotationReviewItemsSchema>["items"][number];
export type AnnotationReviewItemsPage = z.infer<typeof AnnotationReviewItemsSchema>;
export type AnnotationTaskChangeRequest = z.infer<typeof AnnotationTaskChangeRequestSchema>;
export type AnnotationReleaseCandidate = z.infer<typeof AnnotationReleaseCandidateSchema>;
export type AnnotationReleasePreparation = z.infer<typeof AnnotationReleasePreparationSchema>;
export interface CreateAnnotationTaskInput {
  assetId: string;
  assetVersionId: string;
  fileIds: string[];
  labels: AnnotationLabel[];
  instructions: string;
  assigneeId?: string;
  idempotencyKey: string;
}
