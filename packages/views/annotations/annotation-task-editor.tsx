"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useStore } from "zustand";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Maximize, MousePointer2, Pentagon, ScanLine, Square, Trash2, Undo2, Redo2, ZoomIn, ZoomOut } from "lucide-react";
import { api, type AnnotationShape, type AnnotationTaskItem } from "@multica/core/api";
import { createAnnotationStore, type AnnotationDocument, type AnnotationImage } from "@multica/core/annotations";
import { Button } from "@multica/ui/components/ui/button";
import {
  AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle, AlertDialogTrigger,
} from "@multica/ui/components/ui/alert-dialog";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../i18n";
import { AnnotationCanvas, type AnnotationTool } from "./annotation-canvas";

export function AnnotationTaskEditor({ workspaceId, taskId }: { workspaceId: string; taskId: string }) {
  const { t } = useT("annotations");
  const queryClient = useQueryClient();
  const [cancelDialogOpen, setCancelDialogOpen] = useState(false);
  const [activeItem, setActiveItem] = useState<AnnotationTaskItem | null>(null);
  const taskQuery = useQuery({
    queryKey: ["annotation-task", workspaceId, taskId],
    queryFn: () => api.getAnnotationTask(workspaceId, taskId),
  });
  const claimMutation = useMutation({
    mutationFn: () => api.claimAnnotationTaskItem(workspaceId, taskId, task?.revision ?? 0),
    onSuccess: item => {
      setActiveItem(item);
      queryClient.setQueryData(["annotation-task-item", workspaceId, taskId], item);
    },
    onSettled: async () => queryClient.invalidateQueries({ queryKey: ["annotation-task", workspaceId, taskId] }),
  });
  const cancelMutation = useMutation({
    mutationFn: () => api.cancelAnnotationTask(workspaceId, taskId, task?.revision ?? 0),
    onSuccess: async cancelled => {
      queryClient.setQueryData(["annotation-task", workspaceId, taskId], cancelled);
      await queryClient.invalidateQueries({ queryKey: ["annotation-task-item", workspaceId, taskId] });
      setActiveItem(null);
      setCancelDialogOpen(false);
    },
  });
  const task = taskQuery.data;

  if (taskQuery.isPending) return <p role="status" className="p-6 text-body">{t($ => $.loading)}</p>;
  if (taskQuery.isError || !task) return <p role="alert" className="p-6 text-body text-destructive">{t($ => $.task_load_error)}</p>;

  return <section aria-label={t($ => $.title)} className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background text-foreground">
    <header className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-b px-4 py-3">
      <div className="flex min-w-0 items-center gap-2"><ScanLine className="size-4 text-muted-foreground" /><div className="min-w-0">
        <h1 className="truncate text-title-sm font-medium">{t($ => $.task_title)}</h1>
        <p className="text-caption text-muted-foreground">{task.counts.submitted} / {task.counts.total} · {task.status}</p>
      </div></div>
      <div className="flex items-center gap-2">
        {task.canReview && ["open", "in_progress", "submitted", "in_review", "changes_requested"].includes(task.status) && (
          <AlertDialog open={cancelDialogOpen} onOpenChange={setCancelDialogOpen}>
            <AlertDialogTrigger render={<Button size="sm" variant="destructive" disabled={cancelMutation.isPending} />}>{t($ => $.cancel_task)}</AlertDialogTrigger>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>{t($ => $.cancel_task_title)}</AlertDialogTitle>
                <AlertDialogDescription>{t($ => $.cancel_task_description)}</AlertDialogDescription>
              </AlertDialogHeader>
              {cancelMutation.isError && <p role="alert" className="text-body text-destructive">{t($ => $.cancel_task_error)}</p>}
              <AlertDialogFooter>
                <AlertDialogCancel disabled={cancelMutation.isPending}>{t($ => $.cancel_dialog_close)}</AlertDialogCancel>
                <Button variant="destructive" disabled={cancelMutation.isPending} aria-busy={cancelMutation.isPending} onClick={() => cancelMutation.mutate()}>
                  {cancelMutation.isPending ? t($ => $.cancelling_task) : t($ => $.confirm_cancel_task)}
                </Button>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        )}
        <Button size="sm" disabled={claimMutation.isPending || task.status === "submitted" || task.status === "in_review" || task.status === "accepted" || task.status === "cancelled" || task.status === "failed"}
          aria-busy={claimMutation.isPending} onClick={() => claimMutation.mutate()}>
          {claimMutation.isPending ? t($ => $.claiming) : t($ => $.claim_next)}
        </Button>
      </div>
    </header>
    {task.instructions && <p className="border-b px-4 py-2 text-body">{task.instructions}</p>}
    {task.status === "cancelled" && <p role="status" className="m-auto p-6 text-body">{t($ => $.task_cancelled)}</p>}
    {task.status === "failed" && <p role="status" className="m-auto p-6 text-body">{t($ => $.task_failed)}</p>}
    {claimMutation.isError && <p role="alert" className="border-b px-4 py-2 text-body text-destructive">{t($ => $.claim_error)}</p>}
    {activeItem && <TaskSampleEditor key={activeItem.id} workspaceId={workspaceId} taskId={taskId} item={activeItem} labels={task.labelSchema.labels} onSubmitted={() => setActiveItem(null)} />}
    {!activeItem && task.status === "submitted" && <p role="status" className="m-auto p-6 text-body">{t($ => $.task_complete)}</p>}
    {!activeItem && task.status === "in_review" && task.canReview && <AnnotationTaskReview workspaceId={workspaceId} taskId={taskId} taskRevision={task.revision} labels={task.labelSchema.labels} />}
    {!activeItem && task.status === "in_review" && !task.canReview && <p role="status" className="m-auto p-6 text-body">{t($ => $.task_in_review)}</p>}
    {!activeItem && task.status !== "submitted" && task.status !== "in_review" && task.status !== "cancelled" && task.status !== "failed" && <div className="m-auto max-w-md space-y-3 p-6 text-center">
      <h2 className="text-title-sm font-medium">{t($ => $.task_waiting_title)}</h2>
      <p className="text-body text-muted-foreground">{t($ => $.task_waiting_body)}</p>
    </div>}
  </section>;
}

function AnnotationTaskReview({ workspaceId, taskId, taskRevision, labels }: { workspaceId: string; taskId: string; taskRevision: number; labels: AnnotationDocument["labels"] }) {
  const { t } = useT("annotations");
  const queryClient = useQueryClient();
  const [beforeOrdinal, setBeforeOrdinal] = useState<number | undefined>();
  const [selected, setSelected] = useState<Record<string, number>>({});
  const [selectedItemId, setSelectedItemId] = useState<string | null>(null);
  const [reason, setReason] = useState("");
  const [error, setError] = useState(false);
  const itemsQuery = useQuery({
    queryKey: ["annotation-task-review-items", workspaceId, taskId, beforeOrdinal],
    queryFn: () => api.listAnnotationTaskReviewItems(workspaceId, taskId, beforeOrdinal),
  });
  const candidateQuery = useQuery({
    queryKey: ["annotation-task-release-candidate", workspaceId, taskId],
    queryFn: () => api.getAnnotationTaskReleaseCandidate(workspaceId, taskId),
  });
  const approveMutation = useMutation({
    mutationFn: () => {
      const candidate = candidateQuery.data?.candidate;
      if (!candidate) throw new Error("Release candidate is unavailable");
      return api.reviewAnnotationTaskReleaseCandidate(workspaceId, candidate.id, candidate.revision, "");
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ["annotation-task", workspaceId, taskId] });
      await queryClient.invalidateQueries({ queryKey: ["annotation-task-release-candidate", workspaceId, taskId] });
    },
  });
  const changesMutation = useMutation({
    mutationFn: () => api.requestAnnotationTaskChanges(workspaceId, taskId, {
      expectedRevision: taskRevision,
      reason,
      items: Object.entries(selected).map(([itemId, submissionRevision]) => ({ itemId, submissionRevision })),
    }),
    onSuccess: async () => {
      setError(false);
      await queryClient.invalidateQueries({ queryKey: ["annotation-task", workspaceId, taskId] });
      await queryClient.invalidateQueries({ queryKey: ["annotation-task-review-items", workspaceId, taskId] });
      await queryClient.invalidateQueries({ queryKey: ["annotation-task-release-candidate", workspaceId, taskId] });
    },
    onError: () => setError(true),
  });
  const page = itemsQuery.data;

  return <section className="mx-auto my-4 w-full max-w-3xl space-y-3 rounded-lg border p-4">
    <h2 className="text-title-sm font-medium">{t($ => $.review_title)}</h2>
    {candidateQuery.isError && <p role="alert" className="text-body text-destructive">{t($ => $.candidate_load_error)}</p>}
    {candidateQuery.data && <div className="rounded-md bg-muted/50 p-3 text-body">
      <p>{t($ => $.candidate_title)} · {candidateQuery.data.version.label}</p>
      <p className="break-all font-mono text-caption text-muted-foreground">{candidateQuery.data.candidate.manifestDigest}</p>
    </div>}
    {itemsQuery.isError && <p role="alert" className="text-body text-destructive">{t($ => $.review_load_error)}</p>}
    {page && page.items.length === 0 && <p className="text-body text-muted-foreground">{t($ => $.review_empty)}</p>}
    {page && page.items.length > 0 && <ul className="max-h-64 space-y-2 overflow-y-auto">
      {page.items.map(item => <li key={item.itemId}>
        <div className="flex items-center gap-3 rounded-md border p-3 text-body">
          <input aria-label={t($ => $.review_select, { path: item.relativePath })} type="checkbox" checked={selected[item.itemId] === item.submissionRevision} onChange={event => setSelected(current => {
              const next = { ...current };
              if (event.target.checked) next[item.itemId] = item.submissionRevision;
              else delete next[item.itemId];
              return next;
            })} />
          <span className="min-w-0 flex-1 truncate" title={item.relativePath}>{item.relativePath}</span>
          <span className="text-caption text-muted-foreground">{t($ => $.review_revision, { revision: item.submissionRevision })}</span>
          <Button size="sm" variant="ghost" onClick={() => setSelectedItemId(item.itemId)}>{t($ => $.review_view)}</Button>
        </div>
      </li>)}
    </ul>}
    {selectedItemId && <AnnotationTaskReviewPreview key={selectedItemId} workspaceId={workspaceId} taskId={taskId} itemId={selectedItemId} labels={labels} />}
    {page?.nextBeforeOrdinal !== undefined && <Button size="sm" variant="outline" disabled={itemsQuery.isFetching} onClick={() => setBeforeOrdinal(page.nextBeforeOrdinal)}>{t($ => $.review_load_more)}</Button>}
    <label className="block space-y-1 text-caption text-muted-foreground">
      <span>{t($ => $.review_reason)}</span>
      <textarea className="min-h-20 w-full rounded-md border bg-background p-2 text-body text-foreground" maxLength={4000} value={reason} onChange={event => setReason(event.target.value)} />
    </label>
    {error && <p role="alert" className="text-body text-destructive">{t($ => $.review_request_error)}</p>}
    {approveMutation.isError && <p role="alert" className="text-body text-destructive">{t($ => $.candidate_approve_error)}</p>}
    <div className="flex justify-end gap-2">
      <Button size="sm" variant="outline" disabled={changesMutation.isPending || Object.keys(selected).length === 0 || reason.trim().length === 0} onClick={() => changesMutation.mutate()}>
        {changesMutation.isPending ? t($ => $.review_sending) : t($ => $.review_request_changes, { count: Object.keys(selected).length })}
      </Button>
      <Button size="sm" disabled={approveMutation.isPending || candidateQuery.data?.candidate.status !== "pending_review"} onClick={() => approveMutation.mutate()}>
        {approveMutation.isPending ? t($ => $.candidate_approving) : t($ => $.candidate_approve)}
      </Button>
    </div>
  </section>;
}

function AnnotationTaskReviewPreview({ workspaceId, taskId, itemId, labels }: {
  workspaceId: string;
  taskId: string;
  itemId: string;
  labels: AnnotationDocument["labels"];
}) {
  const { t } = useT("annotations");
  const itemQuery = useQuery({
    queryKey: ["annotation-task-review-item", workspaceId, taskId, itemId],
    queryFn: () => api.getAnnotationTaskItem(workspaceId, taskId, itemId),
  });
  const item = itemQuery.data;
  const [preview, setPreview] = useState<{ image: AnnotationImage; objectUrl: string } | null>(null);
  const [imageError, setImageError] = useState(false);

  useEffect(() => {
    if (!item?.submission) return;
    let active = true;
    let objectUrl = "";
    api.downloadAnnotationTaskImage(workspaceId, item).then(blob => new Promise<AnnotationImage>((resolve, reject) => {
      objectUrl = URL.createObjectURL(blob);
      const element = new Image();
      element.onload = () => {
        if (!element.naturalWidth || !element.naturalHeight || element.naturalWidth > 50000 || element.naturalHeight > 50000) {
          reject(new Error("Invalid image dimensions"));
          return;
        }
        resolve({ id: item.id, name: item.relativePath, source: objectUrl, width: element.naturalWidth, height: element.naturalHeight, shapes: item.submission!.annotations });
      };
      element.onerror = () => reject(new Error("Invalid image"));
      element.src = objectUrl;
    })).then(image => {
      if (active) setPreview({ image, objectUrl });
      else URL.revokeObjectURL(objectUrl);
    }).catch(() => { if (active) setImageError(true); });
    return () => { active = false; if (objectUrl) URL.revokeObjectURL(objectUrl); };
  }, [workspaceId, item]);

  useEffect(() => () => { if (preview?.objectUrl) URL.revokeObjectURL(preview.objectUrl); }, [preview?.objectUrl]);

  if (itemQuery.isPending) return <p role="status" className="p-3 text-body">{t($ => $.review_loading_sample)}</p>;
  if (itemQuery.isError || !item || !item.submission || imageError) return <p role="alert" className="p-3 text-body text-destructive">{t($ => $.review_sample_error)}</p>;
  if (!preview) return <p role="status" className="p-3 text-body">{t($ => $.review_loading_sample)}</p>;

  return <div className="flex min-h-96 min-w-0 flex-col overflow-hidden rounded-md border">
    <p className="truncate border-b px-3 py-2 text-body" title={item.relativePath}>{item.relativePath} · {t($ => $.review_revision, { revision: item.submission.revision })}</p>
    <div className="flex min-h-0 flex-1"><AnnotationCanvas image={preview.image} labels={labels} tool="select" labelId={labels[0]?.id ?? ""} selectedId={null} zoom={1} onSelect={() => undefined} onChange={() => undefined} readOnly /></div>
  </div>;
}

function TaskSampleEditor({ workspaceId, taskId, item, labels, onSubmitted }: {
  workspaceId: string;
  taskId: string;
  item: AnnotationTaskItem;
  labels: AnnotationDocument["labels"];
  onSubmitted: () => void;
}) {
  const { t } = useT("annotations");
  const queryClient = useQueryClient();
  const [documentBase] = useState<AnnotationDocument>(() => ({ format: "multica-annotations", version: 1, labels, images: [] }));
  const [store] = useState(() => createAnnotationStore(documentBase));
  const document = useStore(store, state => state.document);
  const canUndo = useStore(store, state => state.past.length > 0);
  const canRedo = useStore(store, state => state.future.length > 0);
  const [image, setImage] = useState<AnnotationImage | null>(null);
  const [imageError, setImageError] = useState(false);
  const [tool, setTool] = useState<AnnotationTool>("select");
  const [labelId, setLabelId] = useState(labels[0]?.id ?? "");
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [zoom, setZoom] = useState(1);
  const [saveStatus, setSaveStatus] = useState<"saved" | "saving" | "error">("saved");
  const [submitError, setSubmitError] = useState(false);
  const [submitted, setSubmitted] = useState(item.status === "submitted");
  const [submitting, setSubmitting] = useState(false);
  const draftRevision = useRef(item.draftRevision);
  const lastSaved = useRef(JSON.stringify(item.draft));
  const latestShapes = useRef<AnnotationShape[]>(item.draft);
  const saveQueue = useRef<Promise<void>>(Promise.resolve());

  useEffect(() => {
    let active = true;
    let objectUrl = "";
    api.downloadAnnotationTaskImage(workspaceId, item).then(blob => new Promise<AnnotationImage>((resolve, reject) => {
      objectUrl = URL.createObjectURL(blob);
      const element = new Image();
      element.onload = () => {
        if (!element.naturalWidth || !element.naturalHeight || element.naturalWidth > 50000 || element.naturalHeight > 50000) {
          reject(new Error("Invalid image dimensions"));
          return;
        }
        resolve({ id: item.id, name: item.relativePath, source: objectUrl, width: element.naturalWidth, height: element.naturalHeight, shapes: item.draft });
      };
      element.onerror = () => reject(new Error("Invalid image"));
      element.src = objectUrl;
    })).then(next => {
      if (!active) return;
      setImage(next);
      store.getState().restore({ ...documentBase, images: [next] });
    }).catch(() => { if (active) setImageError(true); });
    return () => { active = false; if (objectUrl) URL.revokeObjectURL(objectUrl); };
  }, [workspaceId, item, documentBase, store]);

  const shapes = useMemo(() => document.images[0]?.shapes ?? [], [document.images]);
  const selectedShape = shapes.find(shape => shape.id === selectedId);
  latestShapes.current = shapes;

  const queueSave = useCallback((snapshot: AnnotationShape[]) => {
    const serialized = JSON.stringify(snapshot);
    const next = saveQueue.current.catch(() => undefined).then(async () => {
      if (serialized === lastSaved.current) return;
      setSaveStatus("saving");
      const result = await api.saveAnnotationTaskDraft(workspaceId, taskId, item.id, draftRevision.current, snapshot);
      draftRevision.current = result.draftRevision;
      lastSaved.current = serialized;
      setSaveStatus(JSON.stringify(latestShapes.current) === serialized ? "saved" : "saving");
      queryClient.setQueryData(["annotation-task-item", workspaceId, taskId], result);
    }).catch(error => {
      setSaveStatus("error");
      throw error;
    });
    saveQueue.current = next;
    return next;
  }, [workspaceId, taskId, item.id, queryClient]);

  useEffect(() => {
    if (!image || item.status !== "claimed" || submitted || submitting || JSON.stringify(shapes) === lastSaved.current) return;
    const timer = window.setTimeout(() => { void queueSave(shapes).catch(() => undefined); }, 600);
    return () => window.clearTimeout(timer);
  }, [image, item.status, shapes, submitted, submitting, queueSave]);

  const submitMutation = useMutation({
    mutationFn: async () => {
      setSubmitting(true);
      await queueSave(latestShapes.current);
      return api.submitAnnotationTaskItem(workspaceId, taskId, item.id, draftRevision.current);
    },
    onSuccess: async result => {
      setSubmitted(true);
      setSubmitting(false);
      setSubmitError(false);
      queryClient.setQueryData(["annotation-task-item", workspaceId, taskId], result);
      await queryClient.invalidateQueries({ queryKey: ["annotation-task", workspaceId, taskId] });
      onSubmitted();
    },
    onError: () => { setSubmitting(false); setSubmitError(true); },
  });

  function updateShape(shape: AnnotationShape) {
    if (!image || item.status !== "claimed") return;
    store.getState().commit(current => ({ ...current, images: current.images.map(entry => entry.id === image.id ? {
      ...entry, shapes: entry.shapes.some(existing => existing.id === shape.id) ? entry.shapes.map(existing => existing.id === shape.id ? shape : existing) : [...entry.shapes, shape],
    } : entry) }));
  }

  const readOnly = submitted || item.status === "submitted";
  const activeTool = readOnly ? "select" : tool;
  const currentImage = document.images[0];

  return <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
    <div className="flex shrink-0 flex-wrap items-center gap-2 border-b px-3 py-2">
      <Button variant="ghost" size="icon-sm" aria-label={t($ => $.undo)} disabled={!canUndo || readOnly || submitting} onClick={() => store.getState().undo()}><Undo2 /></Button>
      <Button variant="ghost" size="icon-sm" aria-label={t($ => $.redo)} disabled={!canRedo || readOnly || submitting} onClick={() => store.getState().redo()}><Redo2 /></Button>
      <span className="min-w-0 flex-1 truncate text-body" title={item.relativePath}>{item.relativePath}</span>
      <Button variant="ghost" size="icon-sm" aria-label={t($ => $.zoom_out)} disabled={!image || zoom <= 0.25} onClick={() => setZoom(value => Math.max(0.25, value / 1.25))}><ZoomOut /></Button>
      <span className="w-12 text-center text-caption tabular-nums">{Math.round(zoom * 100)}%</span>
      <Button variant="ghost" size="icon-sm" aria-label={t($ => $.zoom_in)} disabled={!image || zoom >= 8} onClick={() => setZoom(value => Math.min(8, value * 1.25))}><ZoomIn /></Button>
      <Button variant="ghost" size="icon-sm" aria-label={t($ => $.fit)} disabled={!image} onClick={() => setZoom(1)}><Maximize /></Button>
      <span role="status" className={cn("text-caption", saveStatus === "error" ? "text-destructive" : "text-muted-foreground")}>
        {readOnly ? t($ => $.submitted) : saveStatus === "saving" ? t($ => $.saving) : saveStatus === "error" ? t($ => $.save_error) : t($ => $.saved_cloud)}
      </span>
      {!readOnly && saveStatus === "error" && <Button size="sm" variant="outline" onClick={() => { void queueSave(latestShapes.current).catch(() => undefined); }}>{t($ => $.retry)}</Button>}
      {!readOnly && <Button size="sm" disabled={submitMutation.isPending || saveStatus === "error" || !image} aria-busy={submitMutation.isPending} onClick={() => submitMutation.mutate()}>{t($ => $.submit_sample)}</Button>}
    </div>
    {(imageError || submitError) && <p role="alert" className="border-b px-4 py-2 text-body text-destructive">{imageError ? t($ => $.task_image_error) : t($ => $.submit_error)}</p>}
    <div className="flex min-h-0 flex-1 flex-col overflow-auto md:flex-row md:overflow-hidden">
      <div role="toolbar" aria-label={t($ => $.tools)} className="flex shrink-0 gap-2 border-b p-2 md:flex-col md:border-r md:border-b-0">
        {[{ key: "select", label: t($ => $.select), icon: MousePointer2 }, { key: "rectangle", label: t($ => $.rectangle), icon: Square }, { key: "polygon", label: t($ => $.polygon), icon: Pentagon }].map(option => <Button key={option.key} size="icon-sm" variant={activeTool === option.key ? "brand" : "ghost"} aria-label={option.label} aria-pressed={activeTool === option.key} disabled={readOnly || submitting || !image} onClick={() => setTool(option.key as AnnotationTool)}><option.icon /></Button>)}
      </div>
      {image && currentImage ? <div className={cn("flex min-h-0 min-w-0 flex-1", (readOnly || submitting) && "pointer-events-none opacity-95")}><AnnotationCanvas key={image.id} image={currentImage} labels={labels} tool={activeTool} labelId={labelId} selectedId={selectedId} zoom={zoom} onSelect={setSelectedId} onChange={updateShape} /></div>
        : <p role="status" className="m-auto p-6 text-body">{t($ => $.loading)}</p>}
      <aside aria-label={t($ => $.inspector)} className="flex shrink-0 flex-col gap-3 border-t p-3 md:w-72 md:overflow-auto md:border-t-0 md:border-l">
        <label className="space-y-2 text-caption text-muted-foreground"><span>{t($ => $.active_label)}</span><select className="w-full rounded-md border bg-background px-2 py-2 text-body text-foreground" value={labelId} disabled={readOnly || submitting} onChange={event => setLabelId(event.target.value)}>{labels.map(label => <option key={label.id} value={label.id}>{label.name}</option>)}</select></label>
        <h2 className="text-title-sm font-medium">{t($ => $.objects)} · {shapes.length}</h2>
        {shapes.length === 0 && <p className="py-4 text-center text-body text-muted-foreground">{t($ => $.no_objects)}</p>}
        <ul className="space-y-2">{shapes.map((shape, index) => {
          const label = labels.find(entry => entry.id === shape.labelId);
          return <li key={shape.id}><button type="button" aria-pressed={selectedId === shape.id} onClick={() => { setSelectedId(shape.id); setTool("select"); }} className={cn("flex w-full items-center gap-2 rounded-lg border p-3 text-left text-body hover:bg-surface-hover", selectedId === shape.id && "border-brand bg-surface-selected hover:bg-surface-selected")}><span className="size-2 rounded-full" style={{ backgroundColor: label?.color }} /><span className="min-w-0 flex-1 truncate">{label?.name ?? shape.labelId}</span><span className="text-caption text-muted-foreground">{index + 1}</span></button></li>;
        })}</ul>
        {selectedShape && !readOnly && <Button size="sm" variant="outline" className="text-destructive" disabled={submitting} onClick={() => {
          store.getState().commit(current => ({ ...current, images: current.images.map(entry => entry.id === image?.id ? { ...entry, shapes: entry.shapes.filter(shape => shape.id !== selectedShape.id) } : entry) }));
          setSelectedId(null);
        }}><Trash2 />{t($ => $.delete_object)}</Button>}
      </aside>
    </div>
  </div>;
}
