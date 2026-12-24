import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AnnotationDocument } from "@multica/core/annotations";
import { renderWithI18n } from "../test/i18n";
import { AnnotationsPage } from "./annotations-page";

const { identity, readDraft, writeDraft } = vi.hoisted(() => ({
  identity: { user: { id: "user-1" }, workspace: "ws-1" },
  readDraft: vi.fn(), writeDraft: vi.fn(),
}));

vi.mock("@multica/core/auth", () => ({
  useAuthStore: Object.assign((selector: (state: typeof identity) => unknown) => selector(identity), { getState: () => identity }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => identity.workspace }));
vi.mock("./draft-storage", () => ({ readAnnotationDraft: readDraft, writeAnnotationDraft: writeDraft }));

function draft(): AnnotationDocument {
  return { format: "multica-annotations", version: 1,
    labels: [{ id: "vehicle", name: "Vehicle", color: "#4285f4" }, { id: "person", name: "Person", color: "#34a853" }],
    images: [{ id: "street", name: "street.png", width: 800, height: 600, source: "data:image/png;base64,AAAA",
      shapes: [{ id: "box", labelId: "vehicle", type: "rectangle", points: [{ x: 10, y: 20 }, { x: 100, y: 200 }] }],
    }],
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  identity.workspace = "ws-1";
  readDraft.mockResolvedValue(draft());
  writeDraft.mockResolvedValue(undefined);
});
afterEach(cleanup);

describe("workspace annotation editor", () => {
  it("restores a draft, relabels and deletes an object, and connects undo to the editor", async () => {
    renderWithI18n(<AnnotationsPage />);
    await screen.findByRole("button", { name: "Objects (1)" });
    fireEvent.click(screen.getByRole("button", { name: "Vehicle 1" }));
    fireEvent.change(screen.getByLabelText("Object label"), { target: { value: "person" } });
    await screen.findByRole("button", { name: "Person 1" });
    fireEvent.click(screen.getByRole("button", { name: "Delete object" }));
    expect(screen.getByText("No objects on this image")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    expect(screen.getByRole("button", { name: "Person 1" })).toBeInTheDocument();
    await waitFor(() => expect(writeDraft).toHaveBeenLastCalledWith(JSON.stringify(["user-1", "ws-1"]), expect.objectContaining({ images: [expect.objectContaining({ shapes: [expect.objectContaining({ labelId: "person" })] })] })));
  });

  it("renders Chinese labels and retries a failed local save without discarding edits", async () => {
    writeDraft.mockRejectedValueOnce(new Error("Quota exceeded"));
    renderWithI18n(<AnnotationsPage />, { locale: "zh-Hans" });
    await screen.findByText("无法保存草稿");
    expect(screen.getByRole("heading", { name: "标注" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "重新保存" }));
    await screen.findByText("已保存到当前设备");
    expect(screen.getByRole("button", { name: "对象 (1)" })).toBeInTheDocument();
  });

  it("imports a project on HTTP when the browser does not expose randomUUID", async () => {
    vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) });
    try {
      readDraft.mockResolvedValue(null);
      renderWithI18n(<AnnotationsPage />);
      const input = await screen.findByLabelText("Import JSON");
      const contents = JSON.stringify(draft());
      const file = new File([contents], "annotations.json", { type: "application/json" });
      fireEvent.change(input, { target: { files: [file] } });
      expect(await screen.findByRole("button", { name: "Vehicle 1" })).toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("preserves an unreadable stored draft and offers export instead of overwriting it", async () => {
    readDraft.mockRejectedValueOnce(new Error("Invalid stored document"));
    renderWithI18n(<AnnotationsPage />);
    await screen.findByText("Unable to open saved draft. Export changes before leaving.");
    expect(writeDraft).not.toHaveBeenCalled();
  });

  it("opens a fresh editor when switching workspaces", async () => {
    const view = renderWithI18n(<AnnotationsPage />);
    await screen.findByRole("button", { name: "Objects (1)" });
    readDraft.mockResolvedValueOnce(null);
    identity.workspace = "ws-2";
    view.rerender(<AnnotationsPage />);
    await screen.findByRole("heading", { name: "Image annotation" });
    expect(readDraft).toHaveBeenLastCalledWith(JSON.stringify(["user-1", "ws-2"]));
    expect(screen.queryByRole("button", { name: "Vehicle 1" })).not.toBeInTheDocument();
  });
});
