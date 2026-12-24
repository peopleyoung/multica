import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { ApiError } from "@multica/core/api";
import { emptyAssetMetadata, type AssetDetail as Detail } from "@multica/core/assets";
import { NavigationProvider, type NavigationAdapter } from "../navigation";
import { renderWithI18n } from "../test/i18n";
import { AssetsPage } from "./assets-page";
import { AssetDetail } from "./asset-detail";

const mocks = vi.hoisted(() => ({ list: vi.fn(), detail: vi.fn(), members: vi.fn(), projects: vi.fn(), files: vi.fn(), versions: vi.fn(), publish: vi.fn(), archive: vi.fn(), save: vi.fn(), create: vi.fn(), storage: vi.fn(), uploads: vi.fn(), cancelUpload: vi.fn(), mint: vi.fn(), prepare: vi.fn(), run: vi.fn(), download: vi.fn(), previewImport: vi.fn(), importAttachment: vi.fn(), reserveDeclaration: vi.fn(), workflowLinks: vi.fn() }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: Object.assign((selector: (s: { user: { id: string } }) => unknown) => selector({ user: { id: "u" } }), { getState: () => ({ user: { id: "u" } }) }) }));
vi.mock("@multica/core/paths", async importOriginal => {
  const original = await importOriginal<typeof import("@multica/core/paths")>();
  return { ...original, useWorkspacePaths: () => original.paths.workspace("ml") };
});
vi.mock("@multica/core/api", async importOriginal => ({ ...await importOriginal<typeof import("@multica/core/api")>(), api: {
  getAssetTrainingCapabilities: vi.fn(async () => ({ enabled: false, runners: [] })), getAssetTrainingApproval: vi.fn(async () => ({ approval: null })), listAssetTrainingRuns: vi.fn(async () => ({ items: [], nextCursor: "" })), getAssetEvaluations: vi.fn(async () => ({ items: [] })),
  getBaseUrl: () => "", listAssets: mocks.list, getAsset: mocks.detail, listMembers: mocks.members, listProjects: mocks.projects,
  listAssetFiles: mocks.files, listAssetVersions: mocks.versions, publishAssetVersion: mocks.publish,
  getAssetWorkflowLinks: mocks.workflowLinks,
  archiveAsset: mocks.archive, saveAssetVersion: mocks.save, createAsset: mocks.create, getAssetStorage: mocks.storage, listAssetUploads: mocks.uploads, cancelAssetUpload: mocks.cancelUpload, mintAssetDownload: mocks.mint, previewAssetAttachmentImport: mocks.previewImport, importAssetAttachment: mocks.importAttachment,
} }));
vi.mock("@multica/core/assets", async importOriginal => ({ ...await importOriginal<typeof import("@multica/core/assets")>(), prepareAssetUpload: mocks.prepare, runAssetUpload: mocks.run, reserveDeclaredAssetUpload: mocks.reserveDeclaration }));
vi.mock("../platform/download-url", () => ({ downloadURL: mocks.download }));
const detail: Detail = {
  asset: { id: "a", workspaceId: "ws", kind: "dataset", name: "Survey data", description: "", ownerId: "u", projectId: null, tags: [], archivedAt: null, createdAt: "2026-11-30", updatedAt: "2026-11-30" },
  version: { id: "v", workspaceId: "ws", assetId: "a", label: "v1", revision: 2, publicationStatus: "draft", verificationStatus: "pending", reviewStatus: "unknown", metadata: emptyAssetMetadata, sourceSummary: "Legacy source", manifestDigest: null, verifiedAt: null, createdAt: "2026-11-30", publishedAt: null, filesManaged: false },
  locations: [], relations: [],
};
function mount(children: ReactNode, search = "") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const nav: NavigationAdapter = { push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/ml/assets", searchParams: new URLSearchParams(search), hash: "", getShareableUrl: p => p };
  renderWithI18n(<QueryClientProvider client={client}><NavigationProvider value={nav}>{children}</NavigationProvider></QueryClientProvider>);
  return { client, nav };
}
beforeEach(() => {
  vi.clearAllMocks();
  mocks.storage.mockResolvedValue({ enabled: false });
  mocks.uploads.mockResolvedValue({ items: [], nextCursor: "" });
  mocks.list.mockResolvedValue({ items: [{ asset: detail.asset, version: detail.version }], nextCursor: "next", appliedFilters: {} });
  mocks.detail.mockResolvedValue(detail);
  mocks.members.mockResolvedValue([{ user_id: "u", name: "Owner", role: "owner" }]);
  mocks.projects.mockResolvedValue({ projects: [] });
  mocks.files.mockResolvedValue({ items: [], nextCursor: "" });
  mocks.workflowLinks.mockResolvedValue({ releaseCandidate: null, dataOperations: [] });
  mocks.versions.mockResolvedValue({ items: [detail.version], nextCursor: "" });
  mocks.publish.mockRejectedValue(new ApiError("Conflict", 409, "Conflict"));
});
afterEach(() => cleanup());
describe("shared asset pages", () => {
  it("passes URL filters and links to the matched version without upgrading evidence", async () => {
    const { nav } = mount(<AssetsPage />, "kind=dataset&publication=draft&format=coco&cursor=before");
    const link = await screen.findByRole("link", { name: /Survey data/ });
    expect(link).toHaveAttribute("href", "/ml/assets/a?version=v");
    expect(mocks.list).toHaveBeenCalledWith("ws", { kind: "dataset", publication: "draft", format: "coco" }, "before");
    expect(within(link).getByText("Content verification: Pending verification")).toBeVisible();
    expect(within(link).getByText("Human review: Unknown")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    expect(nav.push).toHaveBeenCalledWith(expect.stringContaining("cursor=next"));
    fireEvent.click(screen.getByRole("button", { name: "Reset" }));
    expect(nav.push).toHaveBeenCalledWith("/ml/assets");
  });
  it("keeps a failed publication confirmation open and shows the conflict", async () => {
    mount(<AssetDetail assetId="a" />, "version=v");
    fireEvent.click(await screen.findByRole("button", { name: "Publish" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/Content verification and human review stay unchanged/)).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Publish" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("This version changed");
    expect(mocks.publish).toHaveBeenCalledWith("ws", "a", "v", 2);
    expect(dialog).toBeVisible();
  });
  it("shows dataset size, project and update time for the matched version", async () => {
    mocks.list.mockResolvedValue({ items: [{ asset: { ...detail.asset, projectId: "p" }, version: { ...detail.version, metadata: { ...emptyAssetMetadata, sampleCount: 4 } } }], nextCursor: "", appliedFilters: {} });
    mocks.projects.mockResolvedValue({ projects: [{ id: "p", title: "Survey project" }] });
    mount(<AssetsPage />);
    const link = await screen.findByRole("link", { name: /Survey data/ });
    expect(await within(link).findByText("Project: Survey project")).toBeVisible();
    expect(within(link).getByText("Sample count: 4")).toBeVisible();
    expect(link.querySelector("time")).toHaveAttribute("dateTime", "2026-11-30");
  });
  it("hides publish/archive for members and retains draft editing", async () => {
    mocks.members.mockResolvedValue([{ user_id: "u", name: "Member", role: "member" }]);
    mount(<AssetDetail assetId="a" />);
    expect(await screen.findByRole("button", { name: "Edit draft" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Publish" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Archive" })).not.toBeInTheDocument();
  });
  it("links a candidate to its annotation task and processing runs to their asset versions", async () => {
    mocks.workflowLinks.mockResolvedValue({
      releaseCandidate: {
        candidate: { id: "candidate", taskId: "task", status: "pending_review", manifestDigest: "d".repeat(64) },
        version: { id: "candidate-version", label: "annotations-v1" },
      },
      dataOperations: [{ id: "run", operation: "extract_video_frames", status: "succeeded", sourceVersionId: "source-version", outputVersionId: "output-version" }],
    });
    mount(<AssetDetail assetId="a" />);

    expect(await screen.findByRole("link", { name: "Open annotation task" })).toHaveAttribute("href", "/ml/annotations?task=task");
    expect(screen.getByRole("link", { name: "annotations-v1" })).toHaveAttribute("href", "/ml/assets/a?version=candidate-version");
    expect(screen.getByRole("link", { name: "Source version" })).toHaveAttribute("href", "/ml/assets/a?version=source-version");
    expect(screen.getByRole("link", { name: "Output version" })).toHaveAttribute("href", "/ml/assets/a?version=output-version");
    expect(screen.queryByRole("button", { name: "Publish" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Edit draft" })).not.toBeInTheDocument();
  });
  it.each([
    { status: "running", outputVersionId: "v", canPublish: false },
    { status: "running", outputVersionId: "other", canPublish: true },
    { status: "succeeded", outputVersionId: "v", canPublish: true },
  ])("applies publication control for a $status run targeting $outputVersionId", async ({ status, outputVersionId, canPublish }) => {
    mocks.workflowLinks.mockResolvedValue({
      releaseCandidate: null,
      dataOperations: [{ id: "run", operation: "unzip", status, sourceVersionId: "source-version", outputVersionId }],
    });
    mount(<AssetDetail assetId="a" />);
    await screen.findByRole("link", { name: "Output version" });
    expect(!!screen.queryByRole("button", { name: "Publish" })).toBe(canPublish);
    expect(!!screen.queryByRole("button", { name: "Edit draft" })).toBe(canPublish);
  });
  it("loads every file page before saving a draft", async () => {
    const file = { id: "f1", relativePath: "one.json", role: "data", sizeBytes: null, sha256: null, contentType: "", verificationStatus: "pending" };
    mocks.files.mockImplementation(async (_ws: string, _id: string, _v: string, cursor: string) => cursor ? { items: [{ ...file, id: "f2", relativePath: "two.json" }], nextCursor: "" } : { items: [file], nextCursor: "second" });
    mocks.save.mockResolvedValue(detail.version);
    mount(<AssetDetail assetId="a" />);
    fireEvent.click(await screen.findByRole("button", { name: "Edit draft" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByDisplayValue("two.json")).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Save draft" }));
    await waitFor(() => expect(mocks.save).toHaveBeenCalledWith("ws", "a", expect.objectContaining({ revision: 2, files: expect.arrayContaining([expect.objectContaining({ relativePath: "one.json" }), expect.objectContaining({ relativePath: "two.json" })]) }), "v"));
  });
  it("shows an explicit retry when a list request fails", async () => {
    mocks.list.mockRejectedValue(new Error("unavailable"));
    mount(<AssetsPage />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Asset operation failed");
    expect(screen.getByRole("button", { name: "Retry" })).toBeVisible();
  });
});

describe("asset transfer page wiring", () => {
  it("exposes private-storage setup when disabled and hides upload on published versions", async () => {
    mount(<AssetDetail assetId="a" />);
    expect(await screen.findByText(/Asset storage is not enabled/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Upload file" })).not.toBeInTheDocument();
  });
  it("uploads a selected file and leaves its verified result visible", async () => {
    mocks.storage.mockResolvedValue({ enabled: true, maxFileBytes: 100 });
    const intent = { id: "upload", state: "uploading", sizeBytes: 3, expiresAt: "2026-12-01T00:00:00Z" };
    mocks.prepare.mockResolvedValue(intent);
    mocks.run.mockImplementation(async p => { p.onProgress({ phase: "complete", bytes: 3, total: 3 }); return { ...intent, state: "complete" }; });
    mount(<AssetDetail assetId="a" />);
    fireEvent.click(await screen.findByRole("button", { name: "Upload file" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog).toHaveTextContent("shared with all workspace members");
    const file = new File(["abc"], "data.json");
    fireEvent.change(within(dialog).getByLabelText("Local file"), { target: { files: [file] } });
    expect(within(dialog).getByLabelText("Relative path")).toHaveValue("data.json");
    fireEvent.click(within(dialog).getByRole("button", { name: "Start upload" }));
    expect(await within(dialog).findByText("Upload verified")).toBeVisible();
    expect(mocks.prepare).toHaveBeenCalledWith(expect.objectContaining({ wsId: "ws", detail, file, relativePath: "data.json", role: "data" }));
    expect(mocks.run).toHaveBeenCalledWith(expect.objectContaining({ upload: intent, file }));
    expect(dialog).toBeVisible();
  });
  it("keeps the selected file and dialog after a transfer error", async () => {
    mocks.storage.mockResolvedValue({ enabled: true, maxFileBytes: 100 });
    mocks.prepare.mockRejectedValue(new ApiError("Conflict", 409, "Conflict"));
    mount(<AssetDetail assetId="a" />);
    fireEvent.click(await screen.findByRole("button", { name: "Upload file" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Local file"), { target: { files: [new File(["abc"], "data.json")] } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Start upload" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("This version changed");
    expect(within(dialog).getByLabelText("Relative path")).toHaveValue("data.json");
    expect(dialog).toBeVisible();
  });
  it("requires reselecting a file for a server-listed upload and awaits cancellation", async () => {
    mocks.storage.mockResolvedValue({ enabled: true, maxFileBytes: 100 });
    const intent = { id: "resumable", state: "uploading", sizeBytes: 3, expiresAt: "2026-12-01T00:00:00Z" };
    mocks.uploads.mockResolvedValue({ items: [intent], nextCursor: "" });
    let finish: (() => void) | undefined;
    mocks.cancelUpload.mockImplementation(() => new Promise<void>(resolve => { finish = resolve; }));
    mount(<AssetDetail assetId="a" />);
    fireEvent.click(await screen.findByRole("button", { name: "Upload file" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("button", { name: "Select to resume" }));
    expect(within(dialog).getByRole("button", { name: "Resume" })).toBeDisabled();
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel upload" }));
    await waitFor(() => expect(mocks.cancelUpload).toHaveBeenCalledWith("ws", "resumable"));
    expect(within(dialog).getByRole("button", { name: "Cancel upload" })).toBeDisabled();
    mocks.uploads.mockResolvedValue({ items: [], nextCursor: "" });
    finish!();
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Start upload" })).toBeVisible());
  });
  it("mints a grant only on click and sends it to the native download pipeline", async () => {
    mocks.files.mockResolvedValue({ items: [{ id: "f", relativePath: "weights.bin", role: "weights", sizeBytes: 3, sha256: "abc", contentType: "", verificationStatus: "verified", managed: true }], nextCursor: "" });
    mocks.mint.mockResolvedValue({ downloadPath: "/api/workspaces/ws/assets/a/versions/v/files/f/signed-content?sig=short" });
    mocks.download.mockResolvedValue(undefined);
    mount(<AssetDetail assetId="a" />);
    const button = await screen.findByRole("button", { name: "Download" });
    expect(mocks.mint).not.toHaveBeenCalled();
    fireEvent.click(button);
    await waitFor(() => expect(mocks.download).toHaveBeenCalledWith(expect.stringContaining("/signed-content?sig=short")));
    expect(mocks.mint).toHaveBeenCalledWith("ws", "a", "v", "f");
  });
});

it("previews an attachment before confirming its declaration and copy", async () => {
 mocks.storage.mockResolvedValue({ enabled: true, maxFileBytes: 100 });
 const file = { relativePath: "data.json", role: "data", sizeBytes: 3, sha256: "a".repeat(64), contentType: "application/json" };
 const preview = { file, previewToken: "preview.signature", attachmentId: "source", expiresAt: "2026-12-01T00:00:00Z" };
 mocks.previewImport.mockResolvedValue(preview);mocks.reserveDeclaration.mockResolvedValue({ id: "intent" });mocks.importAttachment.mockResolvedValue({ state: "complete" });
 mount(<AssetDetail assetId="a" />);
 fireEvent.click(await screen.findByRole("button", { name: "Import attachment" }));
 const dialog = await screen.findByRole("dialog");
 fireEvent.change(within(dialog).getByLabelText("Attachment ID"), { target: { value: "source" } });
 expect(within(dialog).queryByRole("button", { name: "Confirm and import" })).not.toBeInTheDocument();
 fireEvent.click(within(dialog).getByRole("button", { name: "Preview import" }));
 expect(await within(dialog).findByText("Import preview")).toBeVisible();
 expect(mocks.reserveDeclaration).not.toHaveBeenCalled();expect(mocks.importAttachment).not.toHaveBeenCalled();
 fireEvent.click(within(dialog).getByRole("button", { name: "Confirm and import" }));
 await waitFor(() => expect(within(dialog).getByRole("status")).toHaveTextContent("Upload verified"));
 expect(mocks.reserveDeclaration).toHaveBeenCalledWith(expect.objectContaining({ declaration: file, attachmentPreviewToken: "preview.signature", detail, wsId: "ws" }));
 expect(mocks.importAttachment).toHaveBeenCalledWith("ws", "intent", "preview.signature", expect.any(AbortSignal));
});
