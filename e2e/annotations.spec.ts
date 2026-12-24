import { test, expect } from "@playwright/test";
import { createHash } from "node:crypto";
import { TestApiClient } from "./fixtures";

const onePixelPNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/p8sAAAAASUVORK5CYII=",
  "base64",
);

test("annotation task supports member handoff, revision and asset release", async ({ page, browser }) => {
  test.setTimeout(180_000);
  const api = new TestApiClient();
  const suffix = Date.now().toString(36);
  const login = await api.login(`annotations-${suffix}@example.test`, "Annotation acceptance");
  await api.markUserOnboarded();
  const workspace = await api.createWorkspace("Annotation acceptance", `annotation-${suffix}`);
  const annotator = new TestApiClient();
  const annotatorEmail = `annotator-${suffix}@example.test`;
  await annotator.login(annotatorEmail, "Annotation member");
  await annotator.markUserOnboarded();
  await api.addMemberByEmail(annotatorEmail);
  annotator.setWorkspaceId(workspace.id);
  annotator.setWorkspaceSlug(workspace.slug);
  await page.addInitScript(token => {
    localStorage.setItem("multica_token", token);
    localStorage.setItem("multica:chat:isOpen", "false");
  }, api.getToken());

  try {
    test.skip(!(await api.getAssetStorageCapabilities()).enabled, "Requires explicitly configured private asset storage");
    const record = await api.registerAsset({
      kind: "dataset",
      name: "Synthetic annotation dataset",
      owner_id: login.user.id,
      version: {
        label: "v1",
        source_summary: "Synthetic browser acceptance image",
        files: [{
          relative_path: "sample.png",
          role: "data",
          size_bytes: onePixelPNG.length,
          sha256: createHash("sha256").update(onePixelPNG).digest("hex"),
          content_type: "image/png",
        }],
      },
    });

    await page.goto(`/${workspace.slug}/assets/${record.asset.id}?version=${record.version.id}`);
    await page.getByRole("button", { name: "Upload file", exact: true }).click();
    const uploadDialog = page.getByRole("dialog");
    await uploadDialog.getByLabel("Local file", { exact: true }).setInputFiles({
      name: "sample.png",
      mimeType: "image/png",
      buffer: onePixelPNG,
    });
    await uploadDialog.getByRole("button", { name: "Start upload", exact: true }).click();
    await expect(uploadDialog.getByText("Upload verified", { exact: true })).toBeVisible({ timeout: 60_000 });
    await uploadDialog.getByRole("button", { name: "Close", exact: true }).last().click();

    const files = await api.listAssetFiles(record.asset.id, record.version.id);
    const file = files.items.find(item => item.relative_path === "sample.png");
    expect(file).toBeDefined();
    const task = await api.createAnnotationTask({
      assetId: record.asset.id,
      versionId: record.version.id,
      fileIds: [file!.id],
    });

    await page.goto(task.page_url);
    await expect(page.getByRole("heading", { name: "Annotation task", exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Claim a sample", exact: true }).click();
    await expect(page.getByText("sample.png", { exact: true })).toBeVisible();
    await expect(page.getByText("Saved to workspace", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Submit sample", exact: true }).click();
    await expect(page.getByText("All samples have been submitted.", { exact: true })).toBeVisible({ timeout: 30_000 });
    await expect(page.getByText("1 / 1 · submitted", { exact: true })).toBeVisible();
    const submittedTask = await api.getAnnotationTask(task.id);
    expect(submittedTask.can_review).toBe(true);
    const preparation = await api.prepareAnnotationTaskRelease(task.id, submittedTask.revision);
    expect(preparation.status).toMatch(/queued|running|succeeded/);
    const deadline = Date.now() + 60_000;
    let completedTask = await api.getAnnotationTask(task.id);
    while (completedTask.release_preparation?.status !== "succeeded" && Date.now() < deadline) {
      if (completedTask.release_preparation?.status === "failed") {
        throw new Error(`Release preparation failed: ${completedTask.release_preparation.error_code}`);
      }
      await new Promise(resolve => setTimeout(resolve, 1_000));
      completedTask = await api.getAnnotationTask(task.id);
    }
    expect(completedTask.release_preparation?.id).toBe(preparation.id);
    const candidate = completedTask.release_preparation?.candidate;
    expect(candidate).toBeDefined();
    let releaseCandidate = candidate!;
    expect(releaseCandidate.candidate.status).toBe("pending_review");
    expect(releaseCandidate.version).toMatchObject({ publication_status: "draft", review_status: "pending" });

    const reviewItemsResponse = page.waitForResponse(response => response.url().includes("/review-items?"));
    await page.reload();
    const reviewPage = await reviewItemsResponse;
    expect(reviewPage.status()).toBe(200);
    const browserReviewItems = await reviewPage.json();
    expect(browserReviewItems.items.map((item: { relative_path: string }) => item.relative_path)).toContain("sample.png");
    await expect(page.getByText("1 / 1 · in_review", { exact: true })).toBeVisible();
    await expect(page.getByText("Release candidate", { exact: false })).toBeVisible();
    await expect(page.getByRole("checkbox", { name: "Request changes for sample.png" })).toBeVisible();

    await page.getByRole("checkbox", { name: "Request changes for sample.png" }).check();
    await page.getByLabel("Reason for requested changes").fill("Please verify the sample as a second annotator.");
    await page.getByRole("button", { name: "Request changes for 1 samples", exact: true }).click();
    await expect(page.getByText(/· changes_requested$/, { exact: true })).toBeVisible({ timeout: 30_000 });

    const annotatorContext = await browser.newContext();
    const annotatorPage = await annotatorContext.newPage();
    await annotatorPage.addInitScript(token => {
      localStorage.setItem("multica_token", token);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, annotator.getToken());
    try {
      await annotatorPage.goto(new URL(task.page_url, page.url()).toString());
      const annotatorClaim = annotatorPage.waitForResponse(response =>
        response.url().endsWith(`/annotation-tasks/${task.id}/claim`) && response.request().method() === "POST",
      );
      await annotatorPage.getByRole("button", { name: "Claim a sample", exact: true }).click();
      const claimResponse = await annotatorClaim;
      expect(claimResponse.status(), await claimResponse.text()).toBe(200);
      await expect(annotatorPage.getByText("sample.png", { exact: true })).toBeVisible();
      await expect(annotatorPage.getByRole("button", { name: "Fit image", exact: true })).toBeEnabled({ timeout: 30_000 });
      await expect(annotatorPage.getByRole("button", { name: "Submit sample", exact: true })).toBeEnabled();
      await annotatorPage.getByRole("button", { name: "Submit sample", exact: true }).click();
      await expect(annotatorPage.getByText("All samples have been submitted.", { exact: true })).toBeVisible({ timeout: 30_000 });
    } finally {
      await annotatorContext.close();
    }

    const revisedTask = await api.getAnnotationTask(task.id);
    const revisedPreparation = await api.prepareAnnotationTaskRelease(task.id, revisedTask.revision);
    expect(revisedPreparation.status).toMatch(/queued|running|succeeded/);
    const revisedDeadline = Date.now() + 60_000;
    let reviewedTask = await api.getAnnotationTask(task.id);
    while (reviewedTask.release_preparation?.status !== "succeeded" && Date.now() < revisedDeadline) {
      if (reviewedTask.release_preparation?.status === "failed") {
        throw new Error(`Revised release preparation failed: ${reviewedTask.release_preparation.error_code}`);
      }
      await new Promise(resolve => setTimeout(resolve, 1_000));
      reviewedTask = await api.getAnnotationTask(task.id);
    }
    expect(reviewedTask.release_preparation?.status).toBe("succeeded");
    const revisedCandidate = reviewedTask.release_preparation.candidate;
    expect(revisedCandidate).toBeDefined();
    releaseCandidate = revisedCandidate!;
    await page.reload();
    await expect(page.getByText("1 / 1 · in_review", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Approve candidate", exact: true }).click();
    await expect(page.getByText("1 / 1 · accepted", { exact: true })).toBeVisible({ timeout: 30_000 });

    await page.goto(`/${workspace.slug}/assets/${record.asset.id}?version=${releaseCandidate.version.id}`);
    await expect(page.getByText("Human review: Approved", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Publish", exact: true }).click();
    const publishDialog = page.getByRole("alertdialog");
    await publishDialog.getByRole("button", { name: "Publish", exact: true }).click();
    await expect(publishDialog).not.toBeVisible();
    await expect(page.getByText("Publication: Published", { exact: true })).toBeVisible();
  } finally {
    await api.deleteWorkspace();
    await api.cleanup();
  }
});
