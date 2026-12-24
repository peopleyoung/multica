// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

const id = "018b38a0-0000-7000-8000-000000000001";

afterEach(() => vi.unstubAllGlobals());

describe("asset workflow links API", () => {
  it("loads annotation candidate and processing links for one asset version", async () => {
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ release_candidate: null, data_operations: [] }), { status: 200 }));
    vi.stubGlobal("fetch", fetch);

    const result = await new ApiClient("https://api.example.test").getAssetWorkflowLinks(id, id, id);

    expect(fetch.mock.calls[0]?.[0]).toContain(`/assets/${id}/versions/${id}/workflow-links`);
    expect(result).toEqual({ releaseCandidate: null, dataOperations: [] });
  });

  it("uses the documented fallback for malformed workflow data", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(JSON.stringify({
      release_candidate: null,
      data_operations: [{ id, status: "queued" }],
    }), { status: 200 })));

    await expect(new ApiClient("https://api.example.test").getAssetWorkflowLinks(id, id, id)).resolves.toEqual({
      releaseCandidate: null,
      dataOperations: [],
    });
  });
});
