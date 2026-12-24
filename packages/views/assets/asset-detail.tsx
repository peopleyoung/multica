"use client";

import { useState } from "react";
import { Database } from "lucide-react";
import { useQuery, useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { assetDetailOptions, assetKeys, type AssetDetail as Detail } from "@multica/core/assets";
import { useAuthStore } from "@multica/core/auth";
import { useWorkspaceId } from "@multica/core/hooks";
import { useWorkspacePaths } from "@multica/core/paths";
import { memberListOptions } from "@multica/core/workspace/queries";
import { Button } from "@multica/ui/components/ui/button";
import { AlertDialog, AlertDialogTrigger, AlertDialogContent, AlertDialogHeader, AlertDialogTitle, AlertDialogDescription, AlertDialogFooter, AlertDialogCancel } from "@multica/ui/components/ui/alert-dialog";
import { CollectionPageHeader, CollectionPageState } from "../layout/collection-page";
import { AppLink, useNavigation } from "../navigation";
import { useT } from "../i18n";
import { AssetStatuses, useAssetLabels, useAssetError } from "./asset-controls";
import { AssetFormDialog } from "./asset-form";
import { AssetAttachmentImportDialog } from "./asset-attachment-import";
import { AssetUploadDialog, AssetDownloadButton } from "./asset-transfer";
import { AssetTrainingPanel } from "./asset-training";

export function AssetDetail({ assetId }: { assetId: string }) {
  const { t } = useT("assets");
  const wsId = useWorkspaceId();
  const nav = useNavigation();
  const result = useQuery(assetDetailOptions(wsId, assetId, nav.searchParams.get("version") ?? ""));
  if (result.isPending) return <p role="status" className="p-6">{t($ => $.loading)}</p>;
  if (result.isError || !result.data) return <CollectionPageState icon={Database} title={t($ => $.not_found)} role="alert" actions={<Button variant="outline" onClick={() => result.refetch()}>{t($ => $.retry)}</Button>} />;
  return <AssetDetailBody key={result.data.version.id} detail={result.data} />;
}
function AssetDetailBody({ detail }: { detail: Detail }) {
  const { t } = useT("assets");
  const label = useAssetLabels();
  const wsId = useWorkspaceId();
  const paths = useWorkspacePaths();
  const userId = useAuthStore(s => s.user?.id);
  const members = useQuery(memberListOptions(wsId));
  const role = members.data?.find(m => m.user_id === userId)?.role;
  const admin = role === "owner" || role === "admin";
  const { asset, version } = detail;
  const storage = useQuery({ queryKey: [...assetKeys.all(wsId), "storage"], queryFn: () => api.getAssetStorage(wsId) });
  const versions = useInfiniteQuery({ queryKey: [...assetKeys.all(wsId), asset.id, "versions"], initialPageParam: "",
    queryFn: ({ pageParam }) => api.listAssetVersions(wsId, asset.id, pageParam), getNextPageParam: page => page.nextCursor || undefined });
  const files = useInfiniteQuery({ queryKey: [...assetKeys.detail(wsId, asset.id, version.id), "files"], initialPageParam: "",
    queryFn: ({ pageParam }) => api.listAssetFiles(wsId, asset.id, version.id, pageParam), getNextPageParam: page => page.nextCursor || undefined });
  const workflowLinks = useQuery({
    queryKey: [...assetKeys.detail(wsId, asset.id, version.id), "workflow-links"],
    queryFn: () => api.getAssetWorkflowLinks(wsId, asset.id, version.id),
    enabled: asset.kind === "dataset",
  });
  const releaseCandidate = workflowLinks.data?.releaseCandidate?.candidate;
  const incompleteOutput = workflowLinks.data?.dataOperations.some(operation =>
    operation.outputVersionId === version.id && operation.status !== "succeeded"
  );
  const draft = version.publicationStatus === "draft" && !asset.archivedAt;
  const canEditDraft = draft && !releaseCandidate && !incompleteOutput;
  const canPublishDraft = draft && admin && !incompleteOutput && (!releaseCandidate || releaseCandidate.status === "approved");
  const metadata: [string, string | number | null][] = [
    [t($ => $.kind), label(asset.kind)], [t($ => $.owner), members.data?.find(m => m.user_id === asset.ownerId)?.name ?? asset.ownerId],
    [t($ => $.format), version.metadata.format], [t($ => $.task_type), version.metadata.taskType],
    ...(asset.kind === "dataset" ? [[t($ => $.sample_count), version.metadata.sampleCount], [t($ => $.class_names), version.metadata.classes.join(", ")], [t($ => $.split), version.metadata.split]] satisfies [string, string | number | null][] : []),
    ...(asset.kind === "model" ? [[t($ => $.framework), version.metadata.framework], [t($ => $.base_model), version.metadata.baseModel]] satisfies [string, string | number | null][] : []),
    [t($ => $.evaluation_context), version.metadata.evaluationContext],
    [t($ => $.manifest), version.manifestDigest], [t($ => $.verified_at), version.verifiedAt],
  ];
  return <div className="flex min-h-0 flex-1 flex-col">
    <CollectionPageHeader icon={Database} title={<span className="truncate">{asset.name}</span>} />
    <div className="flex-1 space-y-6 overflow-auto p-4 md:p-6">
      <AppLink href={paths.assets()} className="text-body text-muted-foreground underline underline-offset-4">{t($ => $.back)}</AppLink>
      <AssetStatuses version={version} archived={!!asset.archivedAt} />
      {!asset.archivedAt && <div className="flex flex-wrap gap-2">
      {canEditDraft && <AssetFormDialog detail={detail} />}
      <AssetFormDialog detail={detail} newVersion />
      {canPublishDraft && <AssetLifecycleAction detail={detail} action="publish" />}
      {admin && <AssetLifecycleAction detail={detail} action="archive" />}
    </div>}
      {!admin && <p className="text-caption text-muted-foreground">{t($ => $.admin_only)}</p>}
      {asset.description && <p className="whitespace-pre-wrap break-words text-body">{asset.description}</p>}
      <div className="flex flex-wrap gap-2 text-caption">{asset.tags.map(tag => <span key={tag}>#{tag}</span>)}
        {asset.projectId && <AppLink href={paths.projectDetail(asset.projectId)} className="underline">{t($ => $.project)}</AppLink>}
      </div>
      <section className="space-y-3"><h2 className="text-title-sm font-medium">{t($ => $.versions)} · {version.label}</h2>
        <div className="flex flex-wrap gap-2">{versions.data?.pages.flatMap(p => p.items).map(v => <AppLink key={v.id} href={paths.assetDetail(asset.id, v.id)} aria-current={v.id === version.id ? "page" : undefined} className="rounded-md border px-3 py-1 text-body hover:bg-surface-hover aria-[current=page]:bg-accent aria-[current=page]:font-medium">{v.label} · {label(v.publicationStatus)}</AppLink>)}</div>
        {versions.isPending && <p role="status">{t($ => $.loading)}</p>}
        {versions.isError && <p role="alert">{t($ => $.error)} <Button variant="outline" onClick={() => versions.refetch()}>{t($ => $.retry)}</Button></p>}
        {versions.hasNextPage && <Button variant="outline" disabled={versions.isFetchingNextPage} onClick={() => versions.fetchNextPage()}>{t($ => $.more)}</Button>}
      </section>
      <dl className="grid gap-4 text-body sm:grid-cols-2 lg:grid-cols-3">{metadata.map(([title, value]) => <div key={title} className="min-w-0"><dt className="text-caption text-muted-foreground">{title}</dt><dd className="mt-1 break-words">{value === null || value === "" ? t($ => $.unknown) : value}</dd></div>)}</dl>
      {Object.entries(version.metadata.metrics).length > 0 && <dl className="grid gap-4 text-body sm:grid-cols-3">{Object.entries(version.metadata.metrics).map(([key, value]) => <div key={key}><dt className="text-caption text-muted-foreground">{key}</dt><dd>{value}</dd></div>)}</dl>}
      <section className="space-y-2"><h2 className="text-title-sm font-medium">{t($ => $.source)}</h2><p className="whitespace-pre-wrap break-words text-body">{version.sourceSummary}</p></section>
      <section className="space-y-3"><h2 className="text-title-sm font-medium">{t($ => $.locations)}</h2>
        {detail.locations.length === 0 && <p className="text-body text-muted-foreground">{t($ => $.unknown)}</p>}
        {detail.locations.map(l => <div key={l.id} className="space-y-1 rounded-lg border p-3 text-body">
          {!l.sourceReferenceExists && <p className="text-destructive">{t($ => $.missing_source)}</p>}
          <p>{label(l.kind)} · {t($ => $.availability)}: {label(l.availability)}</p>
          <p className="break-all">{[l.node, l.path, l.referenceId].filter(Boolean).join(" · ")}</p>
          {l.description && <p className="whitespace-pre-wrap break-words">{l.description}</p>}
          <p className="text-caption text-muted-foreground">{t($ => $.checked_at)}: {l.checkedAt ?? t($ => $.unknown)}</p>
        </div>)}
      </section>
      <section className="space-y-3"><h2 className="text-title-sm font-medium">{t($ => $.relations)}</h2>
        {detail.relations.length === 0 && <p className="text-body text-muted-foreground">{t($ => $.none)}</p>}
        <ul className="space-y-2 text-body">{detail.relations.map(r => <li key={r.id}>{label(r.kind)}: <AppLink href={paths.assetDetail(r.sourceAssetId, r.sourceVersionId)} className="underline">{r.sourceName} · {r.sourceLabel}</AppLink></li>)}</ul>
      </section>
      {asset.kind === "dataset" && <section className="space-y-3">
        <h2 className="text-title-sm font-medium">{t($ => $.workflow)}</h2>
        {workflowLinks.isPending && <p role="status">{t($ => $.loading)}</p>}
        {workflowLinks.isError && <p role="alert">{t($ => $.error)} <Button variant="outline" onClick={() => workflowLinks.refetch()}>{t($ => $.retry)}</Button></p>}
        {workflowLinks.data?.releaseCandidate && <div className="space-y-1 rounded-lg border p-3 text-body">
          <p>{t($ => $.release_candidate)} · {label(workflowLinks.data.releaseCandidate.candidate.status)}</p>
          <div className="flex flex-wrap gap-3">
            <AppLink href={paths.assetDetail(asset.id, workflowLinks.data.releaseCandidate.version.id)} className="underline">{workflowLinks.data.releaseCandidate.version.label}</AppLink>
            <AppLink href={paths.annotationTask(workflowLinks.data.releaseCandidate.candidate.taskId)} className="underline">{t($ => $.open_annotation_task)}</AppLink>
          </div>
          <p className="break-all font-mono text-caption text-muted-foreground">{workflowLinks.data.releaseCandidate.candidate.manifestDigest ?? t($ => $.unknown)}</p>
        </div>}
        {workflowLinks.data?.dataOperations.map(operation => <div key={operation.id} className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border p-3 text-body">
          <span>{t($ => $.data_operation)} · {operation.operation}</span>
          <span>{label(operation.status)}</span>
          <span className="font-mono text-caption text-muted-foreground">{operation.id}</span>
          <AppLink href={paths.assetDetail(asset.id, operation.sourceVersionId)} className="underline">{t($ => $.workflow_source_version)}</AppLink>
          {operation.outputVersionId && <AppLink href={paths.assetDetail(asset.id, operation.outputVersionId)} className="underline">{t($ => $.output_version)}</AppLink>}
        </div>)}
      </section>}
      <AssetTrainingPanel detail={detail} admin={admin} userId={userId} />
      <section className="space-y-3"><div className="flex flex-wrap items-center gap-3"><h2 className="text-title-sm font-medium">{t($ => $.files)}</h2>
        {canEditDraft && storage.data?.enabled && <><AssetUploadDialog detail={detail} storage={storage.data} /><AssetAttachmentImportDialog detail={detail} storage={storage.data} /></>}</div>
        {canEditDraft && storage.isSuccess && !storage.data.enabled && <p className="text-caption text-muted-foreground">{t($ => $.storage_disabled)}</p>}
        {storage.isError && <p role="alert">{t($ => $.error)} <Button variant="outline" onClick={() => storage.refetch()}>{t($ => $.retry)}</Button></p>}
        {files.isPending && <p role="status">{t($ => $.loading)}</p>}
        {files.isError && <p role="alert">{t($ => $.error)} <Button variant="outline" onClick={() => files.refetch()}>{t($ => $.retry)}</Button></p>}
        {files.isSuccess && !files.data.pages.some(p => p.items.length) && <p className="text-body text-muted-foreground">{t($ => $.unknown)}</p>}
        {files.data?.pages.some(p => p.items.length) && <div className="overflow-x-auto rounded-lg border"><table className="w-full text-left text-body"><thead><tr className="border-b">{[t($ => $.relative_path), t($ => $.role), t($ => $.size), t($ => $.sha256), t($ => $.verification), t($ => $.download)].map(title => <th className="px-3 py-2 font-medium" key={title} scope="col">{title}</th>)}</tr></thead>
          <tbody>{files.data.pages.flatMap(p => p.items).map(f => <tr key={f.id} className="border-b last:border-0"><td className="max-w-80 break-all px-3 py-2">{f.relativePath}</td><td className="px-3 py-2">{f.role}</td><td className="px-3 py-2 tabular-nums">{f.sizeBytes ?? t($ => $.unknown)}</td><td className="max-w-64 break-all px-3 py-2 font-mono text-caption">{f.sha256 ?? t($ => $.unknown)}</td><td className="px-3 py-2">{label(f.verificationStatus)}</td><td className="px-3 py-2">{f.managed ? <AssetDownloadButton assetId={asset.id} versionId={version.id} fileId={f.id} /> : <span className="text-caption text-muted-foreground">{t($ => $.unmanaged)}</span>}</td></tr>)}</tbody>
        </table></div>}
        {files.hasNextPage && <Button variant="outline" disabled={files.isFetchingNextPage} onClick={() => files.fetchNextPage()}>{t($ => $.more)}</Button>}
      </section>
    </div>
  </div>;
}
function AssetLifecycleAction({ detail, action }: { detail: Detail; action: "publish" | "archive" }) {
  const { t } = useT("assets");
  const wsId = useWorkspaceId();
  const client = useQueryClient();
  const errorLabel = useAssetError();
  const [open, setOpen] = useState(false);
  const title = action === "publish" ? t($ => $.publish) : t($ => $.archive);
  const mutation = useMutation({ mutationFn: async () => {
    const result = action === "publish" ? await api.publishAssetVersion(wsId, detail.asset.id, detail.version.id, detail.version.revision) : await api.archiveAsset(wsId, detail.asset.id);
    if (!result) throw new Error("invalid response");
  }, onSuccess: async () => { await client.invalidateQueries({ queryKey: assetKeys.all(wsId) }); setOpen(false); } });
  return <AlertDialog open={open} onOpenChange={next => { if (!mutation.isPending) setOpen(next); }}>
    <AlertDialogTrigger render={<Button size="sm" variant="outline" />}>{title}</AlertDialogTrigger>
    <AlertDialogContent><AlertDialogHeader><AlertDialogTitle>{title}</AlertDialogTitle><AlertDialogDescription>{action === "publish" ? t($ => $.publish_help) : t($ => $.archive_help)}</AlertDialogDescription></AlertDialogHeader>
      {mutation.isError && <p role="alert" className="text-body text-destructive">{errorLabel(mutation.error)}</p>}
      <AlertDialogFooter><AlertDialogCancel disabled={mutation.isPending}>{t($ => $.cancel)}</AlertDialogCancel><Button disabled={mutation.isPending} aria-busy={mutation.isPending} onClick={() => mutation.mutate()}>{title}</Button></AlertDialogFooter>
    </AlertDialogContent>
  </AlertDialog>;
}
