import { z } from "zod";
import { AnnotationReleaseCandidateSchema } from "./annotation-schemas";
import { DataOperationSchema } from "./data-operation-schemas";

export const AssetWorkflowLinksSchema = z.object({
  release_candidate: AnnotationReleaseCandidateSchema.nullable().default(null),
  data_operations: z.array(DataOperationSchema).default([]),
}).transform(value => ({
  releaseCandidate: value.release_candidate,
  dataOperations: value.data_operations,
}));

export type AssetWorkflowLinks = z.infer<typeof AssetWorkflowLinksSchema>;
