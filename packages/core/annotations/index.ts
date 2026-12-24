import { z } from "zod";
import { createStore } from "zustand/vanilla";

const pointSchema = z.object({ x: z.number().finite().nonnegative(), y: z.number().finite().nonnegative() });
const shapeSchema = z.object({
  id: z.string().min(1),
  labelId: z.string().min(1),
  type: z.enum(["rectangle", "polygon"]),
  points: z.array(pointSchema).min(2).max(10000),
});

export const annotationDocumentSchema = z.object({
  format: z.literal("multica-annotations"),
  version: z.literal(1),
  labels: z.array(z.object({ id: z.string().min(1), name: z.string().trim().min(1).max(80), color: z.string().regex(/^#[0-9a-f]{6}$/i) })).min(1).max(1000),
  images: z.array(z.object({
    id: z.string().min(1), name: z.string().min(1),
    width: z.number().int().positive().max(50000), height: z.number().int().positive().max(50000),
    source: z.string().regex(/^data:image\/(png|jpeg|webp);base64,[A-Za-z0-9+/]+=*$/),
    shapes: z.array(shapeSchema).max(10000),
  })).max(100),
}).superRefine((doc, ctx) => {
  const labels = new Set(doc.labels.map(label => label.id));
  const names = new Set(doc.labels.map(label => label.name.toLocaleLowerCase()));
  const imageIds = new Set(doc.images.map(image => image.id));
  const shapeIds = new Set<string>();
  if (labels.size !== doc.labels.length || names.size !== doc.labels.length || imageIds.size !== doc.images.length) {
    ctx.addIssue({ code: "custom", message: "Duplicate identifiers or labels" });
  }
  for (const image of doc.images) {
    for (const shape of image.shapes) {
      if (shapeIds.has(shape.id) || !labels.has(shape.labelId) || !isValidShape(shape, image.width, image.height)) {
        ctx.addIssue({ code: "custom", message: "Invalid annotation geometry or label" });
      }
      shapeIds.add(shape.id);
    }
  }
});

export type Point = z.infer<typeof pointSchema>;
export type AnnotationShape = z.infer<typeof shapeSchema>;
export type AnnotationDocument = z.infer<typeof annotationDocumentSchema>;
export type AnnotationImage = AnnotationDocument["images"][number];
export type AnnotationLabel = AnnotationDocument["labels"][number];

export const LABEL_COLORS = ["#34a853", "#4285f4", "#ea4335", "#fbbc04", "#a855f7", "#06b6d4"];

export function emptyAnnotationDocument(labelName: string): AnnotationDocument {
  return { format: "multica-annotations", version: 1, labels: [{ id: "default", name: labelName, color: LABEL_COLORS[0]! }], images: [] };
}

export function rectanglePoints(start: Point, end: Point): Point[] {
  return [{ x: Math.min(start.x, end.x), y: Math.min(start.y, end.y) }, { x: Math.max(start.x, end.x), y: Math.max(start.y, end.y) }];
}

export function isValidShape(shape: Pick<AnnotationShape, "type" | "points">, width: number, height: number): boolean {
  if (shape.points.some(p => !Number.isFinite(p.x) || !Number.isFinite(p.y) || p.x < 0 || p.y < 0 || p.x > width || p.y > height)) return false;
  if (shape.type === "rectangle") {
    if (shape.points.length !== 2) return false;
    const [a, b] = shape.points;
    return !!a && !!b && b.x - a.x >= 1 && b.y - a.y >= 1;
  }
  if (shape.points.length < 3) return false;
  const area = shape.points.reduce((sum, point, index, points) => {
    const next = points[(index + 1) % points.length]!;
    return sum + point.x * next.y - next.x * point.y;
  }, 0);
  return Math.abs(area) >= 2;
}

interface AnnotationState {
  document: AnnotationDocument;
  past: AnnotationDocument[];
  future: AnnotationDocument[];
  commit: (update: (document: AnnotationDocument) => AnnotationDocument) => void;
  restore: (document: AnnotationDocument) => void;
  undo: () => void;
  redo: () => void;
}

// Each editor instance owns its history; persisted drafts are scoped by account and workspace.
export function createAnnotationStore(document: AnnotationDocument) {
  return createStore<AnnotationState>((set) => ({
    document, past: [], future: [],
    commit: update => set(state => {
      const next = update(state.document);
      return next === state.document ? state : { document: next, past: [...state.past.slice(-49), state.document], future: [] };
    }),
    restore: next => set({ document: next, past: [], future: [] }),
    undo: () => set(state => {
      const previous = state.past.at(-1);
      return previous ? { document: previous, past: state.past.slice(0, -1), future: [state.document, ...state.future] } : state;
    }),
    redo: () => set(state => {
      const next = state.future[0];
      return next ? { document: next, past: [...state.past, state.document], future: state.future.slice(1) } : state;
    }),
  }));
}
