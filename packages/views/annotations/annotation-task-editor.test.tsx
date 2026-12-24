import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { renderWithI18n } from "../test/i18n";
import { AnnotationTaskEditor } from "./annotation-task-editor";

const { getTask, claimItem, downloadImage, getItem, listReviewItems, requestChanges, cancelTask } = vi.hoisted(() => ({
  getTask: vi.fn(),
  claimItem: vi.fn(),
  downloadImage: vi.fn(),
  getItem: vi.fn(),
  listReviewItems: vi.fn(),
  requestChanges: vi.fn(),
  cancelTask: vi.fn(),
}));

vi.mock("@multica/core/api", () => ({
  api: {
    getAnnotationTask: getTask,
    claimAnnotationTaskItem: claimItem,
    downloadAnnotationTaskImage: downloadImage,
    getAnnotationTaskItem: getItem,
    listAnnotationTaskReviewItems: listReviewItems,
    requestAnnotationTaskChanges: requestChanges,
    cancelAnnotationTask: cancelTask,
  },
}));

const task = {
  id: "task-1", workspaceId: "ws-1", assetId: "asset-1", assetVersionId: "version-1",
  sourceManifestDigest: "a".repeat(64), labelSchema: { labels: [{ id: "object", name: "Object", color: "#4285f4" }] },
  instructions: "Mark every visible object.", createdBy: "member-1", assigneeId: null, status: "open", revision: 4,
  createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z",
  counts: { total: 2, submitted: 0, claimed: 0, failed: 0 }, pageUrl: "/acme/annotations?task=task-1", canReview: false,
};

const item = {
  id: "item-1", taskId: "task-1", assetId: "asset-1", assetVersionId: "version-1", assetFileId: "file-1",
  relativePath: "images/one.png", contentSha256: "b".repeat(64), contentType: "image/png", ordinal: 0,
  claimedBy: "member-1", status: "claimed", draft: [], draftRevision: 1, submissionRevision: 0, revision: 2,
};

function renderTask(taskValue = task) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  getTask.mockResolvedValue(taskValue);
  return renderWithI18n(<QueryClientProvider client={client}><AnnotationTaskEditor workspaceId="ws-1" taskId="task-1" /></QueryClientProvider>);
}

beforeEach(() => {
  vi.clearAllMocks();
  getTask.mockResolvedValue(task);
  claimItem.mockResolvedValue(item);
  downloadImage.mockResolvedValue(new Blob(["image"]));
  listReviewItems.mockResolvedValue({ items: [{ itemId: "item-1", relativePath: "images/one.png", ordinal: 0, submissionRevision: 1, submissionId: "submission-1", contentDigest: "c".repeat(64) }] });
  getItem.mockResolvedValue({ ...item, status: "submitted", submission: { id: "submission-1", revision: 1, submittedBy: "member-1", annotations: [], contentDigest: "c".repeat(64), createdAt: "2026-12-01T00:00:00Z" } });
  cancelTask.mockImplementation(async (_workspaceId: string, _taskId: string, revision: number) => ({ ...task, status: "cancelled", revision: revision + 1 }));
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("annotation task editor", () => {
  it("loads fixed task guidance and claims with the current revision", async () => {
    renderTask();
    expect(await screen.findByText("Mark every visible object.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Claim a sample" }));
    expect(await screen.findByText("images/one.png")).toBeInTheDocument();
    expect(claimItem).toHaveBeenCalledWith("ws-1", "task-1", 4);
    expect(downloadImage).toHaveBeenCalledWith("ws-1", item);
  });

  it("allows a reclaimed sample to be edited when its prior submission is retained", async () => {
    vi.stubGlobal("Image", class {
      naturalWidth = 640;
      naturalHeight = 480;
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      set src(_value: string) { queueMicrotask(() => this.onload?.()); }
    });
    vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:returned-image");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
    claimItem.mockResolvedValueOnce({
      ...item,
      status: "claimed",
      submission: { id: "submission-1", revision: 1, submittedBy: "member-1", annotations: [], contentDigest: "c".repeat(64), createdAt: "2026-12-01T00:00:00Z" },
    });
    renderTask({ ...task, status: "changes_requested", revision: 5 });

    fireEvent.click(await screen.findByRole("button", { name: "Claim a sample" }));

    expect(await screen.findByRole("button", { name: "Submit sample" })).toBeEnabled();
    vi.unstubAllGlobals();
  });

  it("keeps the editor available when the task cannot be loaded", async () => {
    getTask.mockRejectedValueOnce(new Error("Unavailable"));
    renderTask();
    expect(await screen.findByRole("alert")).toHaveTextContent("Unable to open this annotation task.");
  });

  it("lets the task creator cancel with the current revision and shows the terminal state", async () => {
    renderTask({ ...task, canReview: true });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel task" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel task" }));
    expect(await screen.findByRole("status")).toHaveTextContent("This task was cancelled.");
    expect(cancelTask).toHaveBeenCalledWith("ws-1", "task-1", 4);
  });

  it("opens the submitted snapshot and displays its source image for review", async () => {
    vi.stubGlobal("Image", class {
      naturalWidth = 640;
      naturalHeight = 480;
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      set src(_value: string) { queueMicrotask(() => this.onload?.()); }
    });
    vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:review-image");
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
    renderTask({ ...task, status: "in_review", canReview: true });

    fireEvent.click(await screen.findByRole("button", { name: "View annotation" }));

    expect(await screen.findByRole("img", { name: "Image annotation canvas" })).toBeInTheDocument();
    expect(getItem).toHaveBeenCalledWith("ws-1", "task-1", "item-1");
    expect(downloadImage).toHaveBeenCalledWith("ws-1", expect.objectContaining({ id: "item-1" }));
    vi.unstubAllGlobals();
  });
});
