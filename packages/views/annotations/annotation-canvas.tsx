"use client";

import { useEffect, useRef, useState, type PointerEvent } from "react";
import { isValidShape, rectanglePoints, type AnnotationImage, type AnnotationLabel, type AnnotationShape, type Point } from "@multica/core/annotations";
import { createSafeId } from "@multica/core/utils";
import { useT } from "../i18n";

export type AnnotationTool = "select" | "rectangle" | "polygon";

interface CanvasProps {
  image: AnnotationImage;
  labels: AnnotationLabel[];
  tool: AnnotationTool;
  labelId: string;
  selectedId: string | null;
  zoom: number;
  onSelect: (id: string | null) => void;
  onChange: (shape: AnnotationShape) => void;
  readOnly?: boolean;
}

type Drag = { start: Point; original: AnnotationShape; vertex?: number };

export function AnnotationCanvas({ image, labels, tool, labelId, selectedId, zoom, onSelect, onChange, readOnly = false }: CanvasProps) {
  const { t } = useT("annotations");
  const viewport = useRef<HTMLDivElement>(null);
  const svg = useRef<SVGSVGElement>(null);
  const [fit, setFit] = useState(1);
  const [points, setPoints] = useState<Point[]>([]);
  const [cursor, setCursor] = useState<Point | null>(null);
  const [drag, setDrag] = useState<Drag | null>(null);
  const [preview, setPreview] = useState<AnnotationShape | null>(null);
  const [imageError, setImageError] = useState(false);
  const scale = fit * zoom;

  useEffect(() => {
    const element = viewport.current;
    if (!element) return;
    const observer = new ResizeObserver(() => {
      setFit(Math.max(0.001, Math.min((element.clientWidth - 48) / image.width, (element.clientHeight - 48) / image.height, 1)));
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, [image.width, image.height]);

  function pointAt(event: { clientX: number; clientY: number }): Point | null {
    const matrix = svg.current?.getScreenCTM();
    if (!matrix) return null;
    const point = new DOMPoint(event.clientX, event.clientY).matrixTransform(matrix.inverse());
    return { x: Math.max(0, Math.min(image.width, point.x)), y: Math.max(0, Math.min(image.height, point.y)) };
  }

  function cancel() { setPoints([]); setPreview(null); setDrag(null); setCursor(null); }

  function finishPolygon() {
    const shape: AnnotationShape = { id: createSafeId(), labelId, type: "polygon", points };
    if (isValidShape(shape, image.width, image.height)) { onChange(shape); onSelect(shape.id); cancel(); }
  }

  function pointerDown(event: PointerEvent<SVGSVGElement>) {
    if (readOnly || event.button !== 0 || imageError) return;
    svg.current?.focus();
    const point = pointAt(event);
    if (!point) return;
    if (tool === "rectangle") {
      const original: AnnotationShape = { id: createSafeId(), labelId, type: "rectangle", points: [point, point] };
      setDrag({ start: point, original });
      setPreview(original);
      event.currentTarget.setPointerCapture(event.pointerId);
    } else if (tool === "select") { onSelect(null); }
  }

  function startMove(event: PointerEvent<SVGElement>, shape: AnnotationShape, vertex?: number) {
    if (readOnly || tool !== "select" || event.button !== 0) return;
    event.stopPropagation();
    svg.current?.focus();
    const point = pointAt(event);
    if (!point) return;
    onSelect(shape.id);
    setDrag({ start: point, original: shape, vertex });
    setPreview(shape);
    svg.current?.setPointerCapture(event.pointerId);
  }

  function pointerMove(event: PointerEvent<SVGSVGElement>) {
    const point = pointAt(event);
    if (!point) return;
    setCursor(point);
    if (!drag) return;
    if (tool === "rectangle") {
      setPreview({ ...drag.original, points: rectanglePoints(drag.start, point) });
    } else if (drag.vertex !== undefined) {
      const nextPoints = drag.original.points.map((original, index) => index === drag.vertex ? point : original);
      setPreview({ ...drag.original, points: drag.original.type === "rectangle" ? rectanglePoints(nextPoints[0]!, nextPoints[1]!) : nextPoints });
    } else {
      const xs = drag.original.points.map(p => p.x);
      const ys = drag.original.points.map(p => p.y);
      const dx = Math.max(-Math.min(...xs), Math.min(image.width - Math.max(...xs), point.x - drag.start.x));
      const dy = Math.max(-Math.min(...ys), Math.min(image.height - Math.max(...ys), point.y - drag.start.y));
      setPreview({ ...drag.original, points: drag.original.points.map(p => ({ x: p.x + dx, y: p.y + dy })) });
    }
  }

  return <div ref={viewport} className="relative min-h-64 min-w-0 flex-1 overflow-auto bg-muted/50">
    {imageError && <p role="alert" className="absolute inset-x-4 top-4 z-10 rounded-lg bg-background p-3 text-body text-destructive">{t($ => $.image_error)}</p>}
    <div className="flex min-h-full min-w-full items-center justify-center p-6" style={{ width: image.width * scale + 48, height: image.height * scale + 48 }}>
      <svg ref={svg} role={readOnly ? "img" : "application"} aria-label={t($ => $.canvas)} tabIndex={readOnly ? undefined : 0}
        className="shrink-0 touch-none bg-background shadow-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
        style={{ cursor: tool === "select" ? "default" : "crosshair" }}
        width={image.width * scale} height={image.height * scale} viewBox={`0 0 ${image.width} ${image.height}`}
        onPointerDown={pointerDown} onPointerMove={pointerMove}
        onPointerUp={event => {
          if (drag && preview && isValidShape(preview, image.width, image.height) && (tool === "rectangle" || preview.points.some((point, index) => point.x !== drag.original.points[index]?.x || point.y !== drag.original.points[index]?.y))) { onChange(preview); onSelect(preview.id); }
          setDrag(null); setPreview(null);
          if (event.currentTarget.hasPointerCapture(event.pointerId)) event.currentTarget.releasePointerCapture(event.pointerId);
        }}
        onPointerCancel={cancel}
        onClick={event => {
          if (readOnly || tool !== "polygon" || event.detail > 1 || imageError) return;
          const point = pointAt(event);
          if (point) setPoints(previous => [...previous, point]);
        }}
        onDoubleClick={() => { if (!readOnly && tool === "polygon") finishPolygon(); }}
        onKeyDown={event => {
          if (readOnly) return;
          if (event.key === "Escape") { if (points.length || drag) event.stopPropagation(); cancel(); }
          if (event.key === "Enter" && tool === "polygon") { event.preventDefault(); finishPolygon(); }
        }}>
        <image href={image.source} width={image.width} height={image.height} onError={() => setImageError(true)} />
        {image.shapes.concat(preview && !image.shapes.some(shape => shape.id === preview.id) ? [preview] : []).map(original => {
          const shape = preview?.id === original.id ? preview : original;
          const label = labels.find(label => label.id === shape.labelId);
          const selected = selectedId === shape.id;
          const color = label?.color ?? "#4285f4";
          const first = shape.points[0]!;
          return <g key={shape.id} stroke={color} fill={color} fillOpacity={selected ? 0.2 : 0.08} strokeWidth={(selected ? 2.5 : 1.5) / scale}>
            {shape.type === "rectangle" ? <rect x={first.x} y={first.y} width={shape.points[1]!.x - first.x} height={shape.points[1]!.y - first.y} onPointerDown={event => startMove(event, shape)} />
              : <polygon points={shape.points.map(p => `${p.x},${p.y}`).join(" ")} onPointerDown={event => startMove(event, shape)} />}
            <text fillOpacity={1} stroke="none" style={{ fontSize: "var(--text-caption)" }} transform={`translate(${first.x},${Math.max(14 / scale, first.y - 5 / scale)}) scale(${1 / scale})`} pointerEvents="none">{label?.name}</text>
            {selected && tool === "select" && shape.points.map((point, index) => <circle key={index} cx={point.x} cy={point.y} r={4 / scale} fill="var(--background)" fillOpacity={1} onPointerDown={event => startMove(event, shape, index)} />)}
          </g>;
        })}
        {points.length > 0 && <g fill="none" stroke={labels.find(label => label.id === labelId)?.color} strokeWidth={2 / scale}>
          <polyline points={[...points, ...(cursor ? [cursor] : [])].map(p => `${p.x},${p.y}`).join(" ")} />
          {points.map((point, index) => <circle key={index} cx={point.x} cy={point.y} r={4 / scale} onClick={event => { if (index === 0) { event.stopPropagation(); finishPolygon(); } }} />)}
        </g>}
      </svg>
    </div>
  </div>;
}
