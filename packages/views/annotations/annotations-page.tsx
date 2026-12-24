"use client";

import { useEffect, useRef, useState, type ChangeEvent } from "react";
import { useStore } from "zustand";
import { ChevronLeft, ChevronRight, Download, ImagePlus, Maximize, MousePointer2, Pentagon, Plus, Redo2, Save, ScanLine, Square, Trash2, Undo2, Upload, ZoomIn, ZoomOut } from "lucide-react";
import { annotationDocumentSchema, createAnnotationStore, emptyAnnotationDocument, LABEL_COLORS, type AnnotationDocument, type AnnotationImage, type AnnotationShape } from "@multica/core/annotations";
import { useAuthStore } from "@multica/core/auth";
import { useWorkspaceId } from "@multica/core/hooks";
import { createSafeId } from "@multica/core/utils";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { Tooltip, TooltipContent, TooltipTrigger } from "@multica/ui/components/ui/tooltip";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../i18n";
import { CollapsedNavTrigger } from "../layout/page-header";
import { AnnotationCanvas, type AnnotationTool } from "./annotation-canvas";
import { AnnotationTaskEditor } from "./annotation-task-editor";
import { readAnnotationDraft, writeAnnotationDraft } from "./draft-storage";
import { importAnnotationImage, MAX_PROJECT_BYTES } from "./image-import";
import { useOptionalNavigation } from "../navigation";

export function AnnotationsPage() {
  const wsId = useWorkspaceId();
  const userId = useAuthStore(state => state.user?.id);
  const taskId = useOptionalNavigation()?.searchParams.get("task");
  if (!userId || !wsId) return null;
  if (taskId) return <AnnotationTaskEditor key={`${wsId}:${taskId}`} workspaceId={wsId} taskId={taskId} />;
  const scope = JSON.stringify([userId, wsId]);
  return <AnnotationEditor key={scope} scope={scope} />;
}

function AnnotationEditor({ scope }: { scope: string }) {
  const { t } = useT("annotations");
  const [store] = useState(() => createAnnotationStore(emptyAnnotationDocument(t($ => $.default_label))));
  const document = useStore(store, state => state.document);
  const canUndo = useStore(store, state => state.past.length > 0);
  const canRedo = useStore(store, state => state.future.length > 0);
  const [ready, setReady] = useState(false);
  const [saved, setSaved] = useState<AnnotationDocument | null>(null);
  const [saveError, setSaveError] = useState(false);
  const [readError, setReadError] = useState(false);
  const [retry, setRetry] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [imageId, setImageId] = useState<string | null>(null);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [labelId, setLabelId] = useState("default");
  const [labelName, setLabelName] = useState("");
  const [tool, setTool] = useState<AnnotationTool>("select");
  const [zoom, setZoom] = useState(1);
  const [panel, setPanel] = useState<"objects" | "labels">("objects");
  const imagesInput = useRef<HTMLInputElement>(null);
  const projectInput = useRef<HTMLInputElement>(null);
  const image = document.images.find(item => item.id === imageId) ?? document.images[0];
  const currentIndex = image ? document.images.indexOf(image) : -1;
  const currentLabelId = document.labels.some(label => label.id === labelId) ? labelId : document.labels[0]!.id;
  const selected = image?.shapes.find(shape => shape.id === selectedId);
  const objectCount = document.images.reduce((count, item) => count + item.shapes.length, 0);

  useEffect(() => {
    let active = true;
    readAnnotationDraft(scope).then(draft => {
      if (!active) return;
      if (draft) store.getState().restore(draft);
      setSaved(store.getState().document);
      setReady(true);
    }).catch(() => { if (active) { setReadError(true); setReady(true); } });
    return () => { active = false; };
  }, [scope, store]);

  useEffect(() => {
    if (!ready || readError) return;
    let active = true;
    writeAnnotationDraft(scope, document).then(() => {
      if (active) { setSaved(document); setSaveError(false); }
    }).catch(() => { if (active) setSaveError(true); });
    return () => { active = false; };
  }, [scope, document, ready, readError, retry]);

  useEffect(() => {
    if (!ready || saved === document) return;
    const warn = (event: BeforeUnloadEvent) => { event.preventDefault(); event.returnValue = ""; };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [document, saved, ready]);

  function changeShape(shape: AnnotationShape) {
    if (!image) return;
    store.getState().commit(doc => ({ ...doc, images: doc.images.map(item => item.id !== image.id ? item : {
      ...item, shapes: item.shapes.some(item => item.id === shape.id) ? item.shapes.map(item => item.id === shape.id ? shape : item) : [...item.shapes, shape],
    }) }));
  }

  function removeSelected() {
    if (!image || !selected) return;
    store.getState().commit(doc => ({ ...doc, images: doc.images.map(item => item.id === image.id ? { ...item, shapes: item.shapes.filter(shape => shape.id !== selected.id) } : item) }));
    setSelectedId(null);
  }

  function chooseImage(id: string) { setImageId(id); setSelectedId(null); setZoom(1); }

  async function importImages(event: ChangeEvent<HTMLInputElement>) {
    const files = Array.from(event.target.files ?? []);
    event.target.value = "";
    if (!files.length) return;
    setError(""); setBusy(true);
    try {
      if (files.length + document.images.length > 100 || files.reduce((sum, file) => sum + file.size, 0) + document.images.reduce((sum, item) => sum + item.source.length * 0.75, 0) > 100 * 1024 * 1024) throw new Error("Image limit exceeded");
      const images: AnnotationImage[] = [];
      for (const file of files) images.push(await importAnnotationImage(file));
      store.getState().commit(doc => ({ ...doc, images: [...doc.images, ...images] }));
      chooseImage(images[0]!.id);
    } catch { setError(t($ => $.import_error)); }
    finally { setBusy(false); }
  }

  async function importProject(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file) return;
    setBusy(true); setError("");
    try {
      if (file.size > MAX_PROJECT_BYTES) throw new Error("Project too large");
      const next = annotationDocumentSchema.parse(JSON.parse(await file.text()));
      // Merge projects so importing never discards the current annotations.
      const labelIds = new Map<string, string>(next.labels.map(label => [label.id, createSafeId()]));
      store.getState().commit(doc => {
        const labels = [...doc.labels];
        for (const label of next.labels) {
          const existing = labels.find(item => item.name.toLocaleLowerCase() === label.name.toLocaleLowerCase());
          if (existing) labelIds.set(label.id, existing.id);
          else labels.push({ ...label, id: labelIds.get(label.id)! });
        }
        const images: AnnotationImage[] = next.images.map(item => ({
          ...item,
          id: createSafeId(),
          shapes: item.shapes.map(shape => ({ ...shape, id: createSafeId(), labelId: labelIds.get(shape.labelId)! })),
        }));
        if (images.length + doc.images.length > 100 || labels.length > 1000 || images.concat(doc.images).reduce((sum, item) => sum + item.source.length * 0.75, 0) > 100 * 1024 * 1024) throw new Error("Project limit exceeded");
        return { ...doc, labels, images: [...doc.images, ...images] };
      });
    } catch { setError(t($ => $.project_error)); }
    finally { setBusy(false); }
  }

  function exportProject() {
    const url = URL.createObjectURL(new Blob([JSON.stringify(document, null, 2)], { type: "application/json" }));
    const link = window.document.createElement("a");
    link.href = url; link.download = "multica-annotations.json"; link.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  function addLabel() {
    const name = labelName.trim();
    if (!name || document.labels.length >= 1000) return;
    const existing = document.labels.find(label => label.name.toLocaleLowerCase() === name.toLocaleLowerCase());
    if (existing) { setLabelId(existing.id); setLabelName(""); return; }
    const label = { id: createSafeId(), name, color: LABEL_COLORS[document.labels.length % LABEL_COLORS.length]! };
    store.getState().commit(doc => ({ ...doc, labels: [...doc.labels, label] }));
    setLabelId(label.id); setLabelName("");
  }

  const tools = [
    { key: "select", label: t($ => $.select), icon: MousePointer2, shortcut: "V" },
    { key: "rectangle", label: t($ => $.rectangle), icon: Square, shortcut: "R" },
    { key: "polygon", label: t($ => $.polygon), icon: Pentagon, shortcut: "P" },
  ] as const;

  if (!ready) return <p role="status" className="p-6 text-body">{t($ => $.loading)}</p>;

  return <section aria-label={t($ => $.title)} className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background text-foreground"
    onKeyDown={event => {
      if (event.target instanceof HTMLElement && (event.target.closest("input, textarea, select, button, [contenteditable=true]"))) return;
      if (event.ctrlKey || event.metaKey) {
        if (event.key.toLowerCase() === "z") { event.preventDefault(); if (event.shiftKey) store.getState().redo(); else store.getState().undo(); }
        return;
      }
      if (event.key === "Delete" || event.key === "Backspace") { event.preventDefault(); removeSelected(); }
      if (event.key.toLowerCase() === "v") setTool("select");
      if (event.key.toLowerCase() === "r") setTool("rectangle");
      if (event.key.toLowerCase() === "p") setTool("polygon");
      if (event.key === "Escape") { setSelectedId(null); setTool("select"); }
    }}>
    <header className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-b px-4 py-3">
      <div className="flex min-w-0 items-center gap-2"><CollapsedNavTrigger /><ScanLine className="size-4 text-muted-foreground" /><h1 className="text-title-sm font-medium">{t($ => $.title)}</h1>
        <span role="status" className={cn("text-caption", saveError || readError ? "text-destructive" : "text-muted-foreground")}>{readError ? t($ => $.read_error) : saveError ? t($ => $.save_error) : saved === document ? t($ => $.saved) : t($ => $.saving)}</span>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" disabled={busy} onClick={() => projectInput.current?.click()}><Upload />{t($ => $.import_project)}</Button>
        <Button size="sm" variant="outline" disabled={!document.images.length || busy} onClick={exportProject}><Download />{t($ => $.export)}</Button>
        {saveError && <Button size="sm" variant="outline" onClick={() => setRetry(value => value + 1)}><Save />{t($ => $.retry)}</Button>}
        <Button size="sm" disabled={busy} aria-busy={busy} onClick={() => imagesInput.current?.click()}><ImagePlus />{t($ => $.import_images)}</Button>
      </div>
    </header>
    <input ref={imagesInput} type="file" multiple accept="image/png,image/jpeg,image/webp" className="hidden" aria-label={t($ => $.import_images)} onChange={importImages} />
    <input ref={projectInput} type="file" accept="application/json,.json" className="hidden" aria-label={t($ => $.import_project)} onChange={importProject} />
    {error && <p role="alert" className="border-b px-4 py-2 text-body text-destructive">{error}</p>}
    <div className="flex shrink-0 flex-wrap items-center gap-3 border-b px-3 py-2">
      <div className="flex items-center gap-1">
        <IconButton label={t($ => $.undo)} disabled={!canUndo || busy} onClick={() => store.getState().undo()}><Undo2 /></IconButton>
        <IconButton label={t($ => $.redo)} disabled={!canRedo || busy} onClick={() => store.getState().redo()}><Redo2 /></IconButton>
      </div>
      <div className="order-last flex w-full min-w-0 items-center justify-center gap-2 md:order-none md:w-auto md:flex-1">
        <IconButton label={t($ => $.previous)} disabled={currentIndex <= 0 || busy} onClick={() => chooseImage(document.images[currentIndex - 1]!.id)}><ChevronLeft /></IconButton>
        <label className="min-w-0 max-w-72"><span className="sr-only">{t($ => $.image)}</span><select aria-label={t($ => $.image)} className="max-w-full truncate rounded-md border bg-background px-2 py-1 text-body" value={image?.id ?? ""} disabled={!image || busy} onChange={event => chooseImage(event.target.value)}>
          {!image && <option value="">{t($ => $.no_image)}</option>}
          {document.images.map((item, index) => <option key={item.id} value={item.id}>{index + 1}. {item.name}</option>)}
        </select></label>
        <span className="whitespace-nowrap text-caption text-muted-foreground">{t($ => $.image_count, { current: currentIndex + 1, total: document.images.length })}</span>
        <IconButton label={t($ => $.next)} disabled={currentIndex < 0 || currentIndex >= document.images.length - 1 || busy} onClick={() => chooseImage(document.images[currentIndex + 1]!.id)}><ChevronRight /></IconButton>
      </div>
      <div className="flex items-center gap-1">
        <IconButton label={t($ => $.zoom_out)} disabled={!image || zoom <= 0.25} onClick={() => setZoom(value => Math.max(0.25, value / 1.25))}><ZoomOut /></IconButton>
        <span className="w-12 text-center text-caption tabular-nums">{Math.round(zoom * 100)}%</span>
        <IconButton label={t($ => $.zoom_in)} disabled={!image || zoom >= 8} onClick={() => setZoom(value => Math.min(8, value * 1.25))}><ZoomIn /></IconButton>
        <IconButton label={t($ => $.fit)} disabled={!image} onClick={() => setZoom(1)}><Maximize /></IconButton>
      </div>
    </div>
    <div className="flex min-h-0 flex-1 flex-col overflow-auto md:flex-row md:overflow-hidden">
      <div role="toolbar" aria-label={t($ => $.tools)} className="flex shrink-0 gap-2 border-b p-2 md:flex-col md:border-r md:border-b-0">
        {tools.map(item => <IconButton key={item.key} label={`${item.label} (${item.shortcut})`} pressed={tool === item.key} disabled={!image || busy} onClick={() => setTool(item.key)}><item.icon /></IconButton>)}
      </div>
      {image ? <AnnotationCanvas key={`${image.id}:${tool}`} image={image} labels={document.labels} tool={tool} labelId={currentLabelId} selectedId={selectedId} zoom={zoom} onSelect={setSelectedId} onChange={changeShape} />
        : <div className="flex min-h-80 min-w-0 flex-1 flex-col items-center justify-center gap-4 bg-muted/30 p-6 text-center">
          <div className="rounded-xl border bg-background p-4"><ScanLine className="size-8 text-muted-foreground" /></div>
          <h2 className="text-title-sm font-medium">{t($ => $.empty_title)}</h2>
          <p className="max-w-sm text-body text-muted-foreground">{t($ => $.image_limits)}</p>
          <Button disabled={busy} onClick={() => imagesInput.current?.click()}><ImagePlus />{t($ => $.import_images)}</Button>
        </div>}
      <aside aria-label={t($ => $.inspector)} className="flex shrink-0 flex-col border-t bg-background md:w-72 md:overflow-auto md:border-t-0 md:border-l">
        <div className="flex gap-1 border-b p-2">
          <Button className="flex-1" size="sm" variant={panel === "objects" ? "secondary" : "ghost"} aria-pressed={panel === "objects"} onClick={() => setPanel("objects")}>{t($ => $.objects)}{image ? ` (${image.shapes.length})` : ""}</Button>
          <Button className="flex-1" size="sm" variant={panel === "labels" ? "secondary" : "ghost"} aria-pressed={panel === "labels"} onClick={() => setPanel("labels")}>{t($ => $.labels)}</Button>
        </div>
        <div className="space-y-4 p-3">
          <label className="block space-y-2 text-caption text-muted-foreground"><span>{t($ => $.active_label)}</span>
            <select aria-label={t($ => $.active_label)} className="w-full rounded-md border bg-background px-2 py-2 text-body text-foreground" value={currentLabelId} onChange={event => setLabelId(event.target.value)}>
              {document.labels.map(label => <option key={label.id} value={label.id}>{label.name}</option>)}
            </select>
          </label>
          {panel === "objects" ? <>
            {!image?.shapes.length && <p className="py-6 text-center text-body text-muted-foreground">{t($ => $.no_objects)}</p>}
            <ul className="space-y-2">{image?.shapes.map((shape, index) => {
              const label = document.labels.find(label => label.id === shape.labelId)!;
              return <li key={shape.id}><button type="button" aria-label={t($ => $.object_name, { name: label.name, index: index + 1 })} aria-pressed={selectedId === shape.id} onClick={() => { setSelectedId(shape.id); setTool("select"); }} className={cn("flex w-full items-center gap-2 rounded-lg border p-3 text-left text-body hover:bg-surface-hover", selectedId === shape.id && "border-brand bg-surface-selected hover:bg-surface-selected")}>
                <span className="size-2 shrink-0 rounded-full" style={{ backgroundColor: label.color }} /><span className="min-w-0 flex-1 truncate">{label.name}</span><span className="text-caption text-muted-foreground">{index + 1}</span>{shape.type === "rectangle" ? <Square className="size-3.5" /> : <Pentagon className="size-3.5" />}
              </button></li>;
            })}</ul>
            {selected && <div className="space-y-3 rounded-lg border p-3">
              <label className="block space-y-2 text-caption text-muted-foreground"><span>{t($ => $.object_label)}</span><select className="w-full rounded-md border bg-background px-2 py-1 text-body text-foreground" value={selected.labelId} onChange={event => changeShape({ ...selected, labelId: event.target.value })}>{document.labels.map(label => <option key={label.id} value={label.id}>{label.name}</option>)}</select></label>
              <Button size="sm" variant="outline" className="w-full text-destructive" onClick={removeSelected}><Trash2 />{t($ => $.delete_object)}</Button>
            </div>}
          </> : <>
            <form className="flex gap-2" onSubmit={event => { event.preventDefault(); addLabel(); }}><Input aria-label={t($ => $.label_name)} placeholder={t($ => $.label_placeholder)} value={labelName} maxLength={80} onChange={event => setLabelName(event.target.value)} /><Button type="submit" size="icon" variant="outline" aria-label={t($ => $.add_label)} disabled={!labelName.trim() || document.labels.length >= 1000}><Plus /></Button></form>
            <ul className="space-y-2">{document.labels.map(label => <li key={label.id} className="flex items-center gap-2 rounded-lg border p-3">
              <input type="color" className="size-6 shrink-0 cursor-pointer bg-transparent" aria-label={t($ => $.label_color, { name: label.name })} value={label.color} onChange={event => store.getState().commit(doc => ({ ...doc, labels: doc.labels.map(item => item.id === label.id ? { ...item, color: event.target.value } : item) }))} />
              <span className="min-w-0 flex-1 truncate text-body">{label.name}</span><span className="text-caption text-muted-foreground">{document.images.reduce((count, item) => count + item.shapes.filter(shape => shape.labelId === label.id).length, 0)}</span>
            </li>)}</ul>
          </>}
        </div>
        <p className="mt-auto px-3 py-4 text-caption text-muted-foreground">{t($ => $.local_notice)}</p>
      </aside>
    </div>
    <footer className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t px-4 py-2 text-caption text-muted-foreground">
      <span>{tool === "polygon" ? t($ => $.polygon_help) : tool === "rectangle" ? t($ => $.rectangle_help) : t($ => $.select_help)}</span>
      <span className="tabular-nums">{image ? `${image.width} × ${image.height} · ` : ""}{t($ => $.total_objects, { count: objectCount })}</span>
    </footer>
  </section>;
}

function IconButton({ label, pressed, children, ...props }: { label: string; pressed?: boolean; children: React.ReactNode } & React.ComponentProps<typeof Button>) {
  return <Tooltip><TooltipTrigger render={<Button variant={pressed ? "brand" : "ghost"} size="icon-sm" aria-label={label} aria-pressed={pressed} {...props} />}>{children}</TooltipTrigger><TooltipContent>{label}</TooltipContent></Tooltip>;
}
