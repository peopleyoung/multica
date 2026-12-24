// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import type { AnnotationTaskItem } from "./annotation-schemas";
import { ApiClient } from "./client";

const id = "018b38a0-0000-7000-8000-000000000001";
const sha256 = "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881";
const task = {
  id, workspace_id: id, asset_id: id, asset_version_id: id, source_manifest_digest: "a".repeat(64),
  label_schema: { labels: [{ id: "object", name: "Object", color: "#4285f4" }] },
  instructions: "Find objects", created_by: id, assignee_id: null, status: "open", revision: 1,
  created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z",
  counts: { total: 1, submitted: 0, claimed: 0, failed: 0 }, page_url: "/annotations?task=" + id,
};
const item = {
  id, task_id: id, asset_id: id, asset_version_id: id, asset_file_id: id, relative_path: "images/a.png",
  content_sha256: sha256, content_type: "image/png", ordinal: 0, claimed_by: id, status: "claimed",
  draft: [], draft_revision: 1, submission_revision: 0, revision: 2,
};

function respond(body: unknown, status = 200) {
  const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status }));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

afterEach(() => vi.unstubAllGlobals());

describe("annotation task API", () => {
  it("creates a task with a stable idempotency key and parses its response", async () => {
    const fetch = respond(task);
    const result = await new ApiClient("https://api.example.test").createAnnotationTask(id, {
      assetId: id, assetVersionId: id, fileIds: [id], labels: [{ id: "object", name: "Object", color: "#4285f4" }],
      instructions: "Find objects", idempotencyKey: "retry-key",
    });
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/api/workspaces/${id}/annotation-tasks`), expect.objectContaining({
      method: "POST",
      body: JSON.stringify({ asset_id: id, asset_version_id: id, file_ids: [id], label_schema: { labels: [{ id: "object", name: "Object", color: "#4285f4" }] }, instructions: "Find objects", assignee_id: "", idempotency_key: "retry-key" }),
    }));
    expect(result).toMatchObject({ id, assetVersionId: id, labelSchema: task.label_schema, counts: task.counts });
  });

  it("cancels a task with its expected revision", async () => {
    const fetch = respond({ ...task, status: "cancelled", revision: 2 });
    const result = await new ApiClient("https://api.example.test").cancelAnnotationTask(id, id, 1);
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/annotation-tasks/${id}/cancel`), expect.objectContaining({
      method: "POST", body: JSON.stringify({ expected_revision: 1 }),
    }));
    expect(result).toMatchObject({ status: "cancelled", revision: 2 });
  });

  it("accepts queued release preparation and exposes its progress on the task", async () => {
    const preparation = {
      id, task_id: id, task_revision: 3, status: "queued", progress: { phase: "snapshot", completed: 0, total: 1 }, error_code: "",
    };
    const fetch = respond(preparation, 202);
    const client = new ApiClient("https://api.example.test");
    const queued = await client.prepareAnnotationTaskRelease(id, id, 3);
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/annotation-tasks/${id}/prepare-release`), expect.objectContaining({
      method: "POST", body: JSON.stringify({ expected_revision: 3 }),
    }));
    expect(queued).toMatchObject({ id, taskRevision: 3, status: "queued", progress: { phase: "snapshot", completed: 0, total: 1 } });

    respond({ ...task, release_preparation: { ...preparation, status: "running", progress: { phase: "archive", completed: 1, total: 4 } } });
    const current = await client.getAnnotationTask(id, id);
    expect(current.releasePreparation).toMatchObject({ status: "running", progress: { phase: "archive", completed: 1, total: 4 } });
  });

  it("parses claimed samples, rejects malformed responses, and preserves unknown task states", async () => {
    respond({ ...task, status: "future-state" });
    const client = new ApiClient("https://api.example.test");
    expect((await client.getAnnotationTask(id, id)).status).toBe("future-state");
    respond(item);
    expect((await client.claimAnnotationTaskItem(id, id, 1)).draftRevision).toBe(1);
    respond({ ...item, content_sha256: "bad" });
    await expect(client.getAnnotationTaskItem(id, id, id)).rejects.toThrow("Invalid annotation task item response");
  });

  it("saves drafts with the expected revision and submits the same revision", async () => {
    const shape = { id: "box", labelId: "object", type: "rectangle" as const, points: [{ x: 1, y: 2 }, { x: 10, y: 20 }] };
    const fetch = respond({ ...item, draft: [shape], draft_revision: 2, revision: 3 });
    const client = new ApiClient("https://api.example.test");
    const saved = await client.saveAnnotationTaskDraft(id, id, id, 1, [shape]);
    expect(saved.draftRevision).toBe(2);
    expect(JSON.parse(String(fetch.mock.calls[0]?.[1]?.body))).toEqual({ expected_revision: 1, annotations: [shape] });
    respond({ ...item, status: "submitted", draft_revision: 2, submission_revision: 1, revision: 4 });
    expect((await client.submitAnnotationTaskItem(id, id, id, 2)).status).toBe("submitted");
  });

  it("parses a validation report tied to an immutable submission snapshot", async () => {
    const report = {
      id, task_id: id, source_manifest_digest: "a".repeat(64), snapshot_digest: "b".repeat(64),
      passed: false, total_items: 2, submitted_items: 1,
      issues: [{ item_id: id, code: "submission_missing" }, { code: "source_manifest_changed" }],
      created_by: id, created_at: "2026-12-01T00:00:00Z",
    };
    const fetch = respond(report, 201);
    const result = await new ApiClient("https://api.example.test").validateAnnotationTask(id, id);
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/annotation-tasks/${id}/validate`), expect.objectContaining({ method: "POST", body: "{}" }));
    expect(result).toMatchObject({ taskId: id, snapshotDigest: "b".repeat(64), submittedItems: 1, issues: [{ itemId: id, code: "submission_missing" }, { code: "source_manifest_changed" }] });
  });

  it("parses annotation review pages when the final cursor is null", async () => {
    const fetch = respond({
      items: [{
        item_id: id, relative_path: "images/a.png", ordinal: 0, submission_revision: 1,
        submission_id: id, content_digest: "c".repeat(64),
      }],
      next_before_ordinal: null,
    });
    const page = await new ApiClient("https://api.example.test").listAnnotationTaskReviewItems(id, id);
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/annotation-tasks/${id}/review-items?limit=100`), expect.anything());
    expect(page).toEqual({ items: [{
      itemId: id, relativePath: "images/a.png", ordinal: 0, submissionRevision: 1,
      submissionId: id, contentDigest: "c".repeat(64),
    }], nextBeforeOrdinal: undefined });
  });

  it("downloads only a bounded image whose bytes match the fixed sample digest", async () => {
    const fetch = vi.fn().mockResolvedValue(new Response(new Blob(["x"]), { headers: { "Content-Length": "1" } }));
    vi.stubGlobal("fetch", fetch);
    const client = new ApiClient("https://api.example.test");
    const sample: AnnotationTaskItem = {
      id, taskId: id, assetId: id, assetVersionId: id, assetFileId: id, relativePath: "images/a.png",
      contentSha256: sha256, contentType: "image/png", ordinal: 0, claimedBy: id, status: "claimed",
      draft: [], draftRevision: 1, submissionRevision: 0, revision: 2,
    };
    const blob = await client.downloadAnnotationTaskImage(id, sample);
    expect(blob.size).toBe(1);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/api/workspaces/${id}/annotation-tasks/${id}/items/${id}/content`), expect.anything());
    fetch.mockResolvedValueOnce(new Response(new Blob(["changed"]), { headers: { "Content-Length": "7" } }));
    await expect(client.downloadAnnotationTaskImage(id, sample)).rejects.toThrow("changed after task creation");
  });
});
