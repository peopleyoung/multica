// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

const id = "018b38a0-0000-7000-8000-000000000001";

afterEach(() => vi.unstubAllGlobals());

describe("agent tool invocation audit API", () => {
  it("parses bounded audit pages and sends the continuation cursor", async () => {
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({
        items: [{
          id, task_id: id, originator_user_id: id, provider: "multica", provider_id: "dataset_annotation",
          provider_version: "2", capability_key: "dataset_tools", tool_name: "inspect",
          input_digest: "a".repeat(64), result_digest: "b".repeat(64), outcome: "succeeded",
          error_code: "", duration_ms: 17, created_at: "2026-12-01T00:00:00Z",
        }],
        next_cursor: id,
      }), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify({ items: [], next_cursor: "" }), { status: 200 }));
    vi.stubGlobal("fetch", fetch);
    const client = new ApiClient("https://api.example.test");

    const first = await client.listAgentToolInvocationAudit(id);
    expect(first.items[0]).toMatchObject({ toolName: "inspect", inputDigest: "a".repeat(64), durationMs: 17 });
    expect(first.nextCursor).toBe(id);
    await client.listAgentToolInvocationAudit(id, first.nextCursor);
    expect(fetch.mock.calls[0]?.[0]).toBe(`https://api.example.test/api/agents/${id}/tool-invocations?limit=50`);
    expect(fetch.mock.calls[1]?.[0]).toBe(`https://api.example.test/api/agents/${id}/tool-invocations?limit=50&cursor=${id}`);
  });
});
