// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

const id = "018b38a0-0000-7000-8000-000000000001";
const operation = {
  id,
  workspace_id: id,
  asset_id: id,
  source_version_id: id,
  source_manifest_digest: "a".repeat(64),
  operation: "unzip",
  options: {},
  status: "queued",
  revision: 1,
  progress: {},
  report: {},
  attempts: 0,
  retryable: false,
  created_by: id,
};

function respond(body: unknown) {
  const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status: 200 }));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

afterEach(() => vi.unstubAllGlobals());

describe("data operation API", () => {
  it("creates a durable operation with an idempotency key", async () => {
    const fetch = respond(operation);
    const result = await new ApiClient("https://api.example.test").createDataOperation(id, {
      assetId: id,
      assetVersionId: id,
      fileIds: [id],
      operation: "unzip",
      idempotencyKey: "retry-key",
    });
    expect(fetch).toHaveBeenCalledWith(expect.stringContaining(`/api/workspaces/${id}/data-operations`), expect.objectContaining({
      method: "POST",
      body: JSON.stringify({ asset_id: id, asset_version_id: id, file_ids: [id], operation: "unzip", options: {}, idempotency_key: "retry-key" }),
    }));
    expect(result).toMatchObject({ id, operation: "unzip", status: "queued", revision: 1 });
  });

  it("accepts video frame extraction as a data operation", async () => {
    respond({ ...operation, operation: "extract_video_frames", options: { interval_seconds: 2 } });
    const result = await new ApiClient("https://api.example.test").createDataOperation(id, {
      assetId: id,
      assetVersionId: id,
      fileIds: [id],
      operation: "extract_video_frames",
      options: { interval_seconds: 2 },
      idempotencyKey: "video-retry-key",
    });
    expect(result).toMatchObject({ operation: "extract_video_frames", options: { interval_seconds: 2 } });
  });

  it("queries and controls a run with its current revision", async () => {
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify(operation), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify(operation), { status: 200 }));
    vi.stubGlobal("fetch", fetch);
    const client = new ApiClient("https://api.example.test");
    expect((await client.getDataOperation(id, id)).id).toBe(id);
    await client.pauseDataOperation(id, id, 1);
    expect(fetch.mock.calls[1]?.[0]).toContain(`/data-operations/${id}/pause`);
    expect(JSON.parse(String(fetch.mock.calls[1]?.[1]?.body))).toEqual({ expected_revision: 1 });
    fetch.mockResolvedValueOnce(new Response(JSON.stringify({ ...operation, source_manifest_digest: "invalid" }), { status: 200 }));
    await expect(client.getDataOperation(id, id)).rejects.toThrow("Invalid data operation response");
  });
});
