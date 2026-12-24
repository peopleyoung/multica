// @vitest-environment node
import { describe, expect, it } from "vitest";
import { annotationDocumentSchema, createAnnotationStore, emptyAnnotationDocument, isValidShape, rectanglePoints, type AnnotationDocument } from "./index";

function project(): AnnotationDocument {
  return {
    ...emptyAnnotationDocument("Vehicle"),
    images: [{ id: "image", name: "street.png", source: "data:image/png;base64,AAAA", width: 800, height: 600,
      shapes: [{ id: "box", type: "rectangle", labelId: "default", points: [{ x: 20, y: 30 }, { x: 120, y: 130 }] }],
    }],
  };
}

describe("annotation document boundary", () => {
  it("round-trips images, labels and original-pixel geometry through JSON", () => {
    const document = project();
    expect(annotationDocumentSchema.parse(JSON.parse(JSON.stringify(document)))).toEqual(document);
  });

  it.each([
    (doc: AnnotationDocument) => { doc.images[0]!.shapes[0]!.labelId = "missing"; },
    (doc: AnnotationDocument) => { doc.images[0]!.shapes[0]!.points[1]!.x = 801; },
    (doc: AnnotationDocument) => { doc.images[0]!.shapes[0]!.type = "polygon"; },
    (doc: AnnotationDocument) => { doc.images[0]!.source = "javascript:alert(1)"; },
    (doc: AnnotationDocument) => { doc.images[0]!.shapes.push({ ...doc.images[0]!.shapes[0]! }); },
    (doc: AnnotationDocument) => { doc.labels.push({ id: "other", name: "vehicle", color: "#4285f4" }); },
  ])("rejects invalid geometry, untrusted sources and ambiguous identifiers (%#)", mutate => {
    const document = project();
    mutate(document);
    expect(annotationDocumentSchema.safeParse(document).success).toBe(false);
  });
});

describe("annotation geometry", () => {
  it("normalizes rectangles drawn from bottom-right to top-left", () => {
    expect(rectanglePoints({ x: 150, y: 120 }, { x: 20, y: 10 })).toEqual([{ x: 20, y: 10 }, { x: 150, y: 120 }]);
  });
  it("rejects degenerate shapes while accepting polygons in either winding order", () => {
    const points = [{ x: 0, y: 0 }, { x: 40, y: 0 }, { x: 20, y: 20 }];
    expect(isValidShape({ type: "polygon", points }, 100, 100)).toBe(true);
    expect(isValidShape({ type: "polygon", points: points.toReversed() }, 100, 100)).toBe(true);
    expect(isValidShape({ type: "polygon", points: [{ x: 0, y: 0 }, { x: 1, y: 1 }, { x: 2, y: 2 }] }, 100, 100)).toBe(false);
    expect(isValidShape({ type: "rectangle", points: [{ x: 0, y: 0 }, { x: 0, y: 10 }] }, 100, 100)).toBe(false);
  });
});

describe("annotation editing history", () => {
  it("restores deleted annotations and clears redo after a divergent edit", () => {
    const initial = project();
    const store = createAnnotationStore(initial);
    store.getState().commit(doc => ({ ...doc, images: doc.images.map(image => ({ ...image, shapes: [] })) }));
    expect(store.getState().document.images[0]!.shapes).toHaveLength(0);
    store.getState().undo();
    expect(store.getState().document).toBe(initial);
    store.getState().redo();
    expect(store.getState().document.images[0]!.shapes).toHaveLength(0);
    store.getState().undo();
    store.getState().commit(doc => ({ ...doc, labels: [...doc.labels, { id: "person", name: "Person", color: "#4285f4" }] }));
    expect(store.getState().future).toHaveLength(0);
    expect(store.getState().document.images[0]!.shapes).toHaveLength(1);
  });

  it("isolates editor instances and discards history when restoring a saved draft", () => {
    const first = createAnnotationStore(project());
    const second = createAnnotationStore(emptyAnnotationDocument("Object"));
    first.getState().commit(doc => ({ ...doc, images: [] }));
    expect(second.getState().past).toHaveLength(0);
    expect(second.getState().document.labels[0]!.name).toBe("Object");
    first.getState().restore(project());
    expect(first.getState().past).toHaveLength(0);
    expect(first.getState().document.images).toHaveLength(1);
  });
});
