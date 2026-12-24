import { readFileSync } from "node:fs";
import { createServer } from "node:https";
import { once } from "node:events";
import { test, expect } from "@playwright/test";
import { TestApiClient } from "./fixtures";

const MCP_PORT = 19286;
const MCP_ORIGIN = `https://127.0.0.1:${MCP_PORT}`;

function crc32(bytes: Buffer): number {
  let crc = 0xffffffff;
  for (const byte of bytes) {
    crc ^= byte;
    for (let bit = 0; bit < 8; bit++) {
      crc = (crc >>> 1) ^ ((crc & 1) === 1 ? 0xedb88320 : 0);
    }
  }
  return (crc ^ 0xffffffff) >>> 0;
}

function pluginBundle(manifest: string): Buffer {
  const name = Buffer.from("multica.plugin.json");
  const content = Buffer.from(manifest);
  const checksum = crc32(content);
  const localHeader = Buffer.alloc(30);
  localHeader.writeUInt32LE(0x04034b50, 0);
  localHeader.writeUInt16LE(20, 4);
  localHeader.writeUInt32LE(checksum, 14);
  localHeader.writeUInt32LE(content.length, 18);
  localHeader.writeUInt32LE(content.length, 22);
  localHeader.writeUInt16LE(name.length, 26);

  const centralHeader = Buffer.alloc(46);
  centralHeader.writeUInt32LE(0x02014b50, 0);
  centralHeader.writeUInt16LE(20, 4);
  centralHeader.writeUInt16LE(20, 6);
  centralHeader.writeUInt32LE(checksum, 16);
  centralHeader.writeUInt32LE(content.length, 20);
  centralHeader.writeUInt32LE(content.length, 24);
  centralHeader.writeUInt16LE(name.length, 28);

  const centralDirectory = Buffer.concat([centralHeader, name]);
  const endRecord = Buffer.alloc(22);
  endRecord.writeUInt32LE(0x06054b50, 0);
  endRecord.writeUInt16LE(1, 8);
  endRecord.writeUInt16LE(1, 10);
  endRecord.writeUInt32LE(centralDirectory.length, 12);
  endRecord.writeUInt32LE(localHeader.length + name.length + content.length, 16);
  return Buffer.concat([localHeader, name, content, centralDirectory, endRecord]);
}

function startMcpServer() {
  const certificatePath = process.env.MULTICA_PLUGIN_DEV_CA;
  const keyPath = process.env.MULTICA_PLUGIN_TEST_TLS_KEY;
  if (!certificatePath || !keyPath) {
    throw new Error("MULTICA_PLUGIN_DEV_CA and MULTICA_PLUGIN_TEST_TLS_KEY are required for the local MCP fixture");
  }
  const toolSchema = {
    type: "object",
    properties: { query: { type: "string" } },
    required: ["query"],
    additionalProperties: false,
  };
  const server = createServer({
    cert: readFileSync(certificatePath),
    key: readFileSync(keyPath),
  }, async (request, response) => {
    const chunks: Buffer[] = [];
    for await (const chunk of request) chunks.push(Buffer.from(chunk));
    const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
      id?: string | number;
      method: string;
    };
    response.setHeader("content-type", "application/json");
    if (message.method === "notifications/initialized") {
      response.writeHead(202).end();
      return;
    }
    const result = message.method === "initialize"
      ? { protocolVersion: "2025-03-26", capabilities: { tools: {} }, serverInfo: { name: "fixture", version: "1" } }
      : message.method === "tools/list"
        ? { tools: [{ name: "query_dataset", description: "Query the fixture dataset service.", inputSchema: toolSchema }] }
        : {};
    response.end(JSON.stringify({ jsonrpc: "2.0", id: message.id, result }));
  });
  server.listen(MCP_PORT, "127.0.0.1");
  const ready = once(server, "listening");
  return { server, ready };
}

test("workspace admins install, approve, and bind an external MCP Plugin", async ({ page }) => {
  test.setTimeout(120_000);
  const mcp = startMcpServer();
  await mcp.ready;
  const api = new TestApiClient();
  const suffix = Date.now().toString(36);
  try {
    await api.login(`external-plugin-${suffix}@example.test`, "External Plugin acceptance");
    await api.markUserOnboarded();
    const workspace = await api.createWorkspace("External Plugin acceptance", `external-plugin-${suffix}`);
    await page.addInitScript(token => {
      localStorage.setItem("multica_token", token);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, api.getToken());

    const manifest = JSON.stringify({
      manifest_version: 1,
      key: "com.example.e2e-dataset-tools",
      name: "Dataset Tools Fixture",
      description: "A workspace-owned MCP tool for browser acceptance.",
      version: "1.0.0",
      author: { name: "Multica E2E" },
      scopes: ["net:127.0.0.1"],
      contributes: {
        hooks: [{
          key: "dataset_tools",
          name: "Dataset tools",
          description: "Query the fixture dataset service.",
          triggers: ["agent"],
          transport: { type: "mcp", url: `${MCP_ORIGIN}/mcp` },
          timeout_ms: 30000,
        }],
      },
    });

    await page.goto(`/${workspace.slug}/settings?tab=plugins`);
    const bundle = pluginBundle(manifest);
    await page.getByLabel("Upload package", { exact: true }).setInputFiles({
      name: "dataset-tools.zip",
      mimeType: "application/zip",
      buffer: bundle,
    });
    await expect(page.getByText("Dataset Tools Fixture", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Review and install", exact: true }).click();
    await expect(page.getByText("This Plugin is asking for the following access", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Grant and install", exact: true }).click();

    const approval = page.getByRole("checkbox", { name: /query_dataset/ });
    await expect(approval).toBeVisible({ timeout: 15_000 });
    await expect(approval).not.toBeChecked();
    await approval.check();
    await page.getByRole("button", { name: "Save approvals", exact: true }).click();
    await expect(page.getByText("Approved tools updated.", { exact: true })).toBeVisible();

    const runtime = await api.registerModelTestRuntime();
    const agent = await api.createAgent({ name: "External dataset agent", runtimeId: runtime.id });
    await page.goto(`/${workspace.slug}/agents/${agent.id}?view=extensions`);
    const toolBinding = page.getByRole("checkbox", { name: "Enable tool query_dataset", exact: true });
    await expect(toolBinding).toBeVisible({ timeout: 15_000 });
    await toolBinding.check();
    const pluginCapability = page.getByRole("listitem").filter({
      has: page.getByRole("heading", { name: /Dataset tools/ }),
    });
    await pluginCapability.getByRole("button", { name: "Add selected tools", exact: true }).click();
    await expect(toolBinding).toBeChecked();
    await expect(page.getByText(/plugin_mcp/)).toBeVisible();
  } finally {
    await api.deleteWorkspace();
    await api.cleanup();
    mcp.server.close();
    await once(mcp.server, "close");
  }
});
