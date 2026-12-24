import { test, expect } from "@playwright/test";
import { TestApiClient } from "./fixtures";

test("agent extensions bind native tools and load the tool audit", async ({ page }) => {
  test.setTimeout(120_000);
  const api = new TestApiClient();
  const suffix = Date.now().toString(36);
  const login = await api.login(`agent-extensions-${suffix}@example.test`, "Agent extensions acceptance");
  await api.markUserOnboarded();
  const workspace = await api.createWorkspace("Agent extensions acceptance", `agent-extensions-${suffix}`);
  await page.addInitScript(token => {
    localStorage.setItem("multica_token", token);
    localStorage.setItem("multica:chat:isOpen", "false");
  }, api.getToken());

  try {
    const runtime = await api.registerModelTestRuntime();
    const agent = await api.createAgent({ name: "Dataset engineer", runtimeId: runtime.id });

    const auditResponsePromise = page.waitForResponse(response => response.url().includes(`/api/agents/${agent.id}/tool-invocations`));
    await page.goto(`/${workspace.slug}/agents/${agent.id}?view=extensions`);
    const auditResponse = await auditResponsePromise;
    expect(auditResponse.status(), await auditResponse.text()).toBe(200);
    await expect(page.getByRole("heading", { name: "Dataset processing and annotation", exact: true })).toBeVisible();
    await expect(page.getByRole("heading", { name: "Recent tool calls", exact: true })).toBeVisible();
    await expect(page.getByText("No tool calls recorded.", { exact: true })).toBeVisible();

    const inspectTool = page.getByRole("checkbox", { name: "Enable tool multica_inspect_dataset", exact: true });
    await inspectTool.check();
    const savedBinding = page.waitForResponse(response =>
      response.url().endsWith(`/api/agents/${agent.id}/capabilities`) && response.request().method() === "PUT",
    );
    await page.getByRole("button", { name: "Add selected tools", exact: true }).click();
    expect((await savedBinding).status()).toBe(200);
    await expect(inspectTool).toBeChecked();

    const enabled = page.getByRole("checkbox", { name: /Enable Dataset processing and annotation/ });
    await expect(enabled).toBeChecked();
    const disabledBinding = page.waitForResponse(response =>
      response.url().includes(`/api/agents/${agent.id}/capabilities/`) && response.url().endsWith("/enabled") && response.request().method() === "PUT",
    );
    await enabled.click();
    expect((await disabledBinding).status()).toBe(204);
    await expect(enabled).not.toBeChecked();

    const enabledAgain = page.waitForResponse(response =>
      response.url().includes(`/api/agents/${agent.id}/capabilities/`) && response.url().endsWith("/enabled") && response.request().method() === "PUT",
    );
    await enabled.click();
    expect((await enabledAgain).status()).toBe(204);
    await expect(enabled).toBeChecked();

    await api.seedAgentToolInvocationAudit(agent.id, login.user.id, 51);
    await page.reload();
    const audit = page.getByRole("region", { name: "Recent tool calls" });
    const auditRows = audit.getByRole("listitem");
    await expect(auditRows).toHaveCount(50);
    await expect(audit.getByText("a".repeat(64), { exact: true }).first()).toBeVisible();
    await expect(audit.getByText("b".repeat(64), { exact: true }).first()).toBeVisible();
    await audit.getByRole("button", { name: "Load more", exact: true }).click();
    await expect(auditRows).toHaveCount(51);

    const removedBinding = page.waitForResponse(response =>
      response.url().includes(`/api/agents/${agent.id}/capabilities/`) && response.request().method() === "DELETE",
    );
    await page.getByRole("button", { name: "Remove capability", exact: true }).click();
    expect((await removedBinding).status()).toBe(204);
    await expect(inspectTool).not.toBeChecked();
  } finally {
    await api.deleteWorkspace();
    await api.cleanup();
  }
});
