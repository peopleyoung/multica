"use client";

import { useInfiniteQuery } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "../../../i18n";

export function AgentToolInvocationAudit({ agentId }: { agentId: string }) {
  const { t } = useT("agents");
  const audit = useInfiniteQuery({
    queryKey: ["agent-tool-invocation-audit", agentId],
    queryFn: ({ pageParam }) => api.listAgentToolInvocationAudit(agentId, pageParam),
    initialPageParam: "",
    getNextPageParam: page => page.nextCursor || undefined,
  });
  const entries = audit.data?.pages.flatMap(page => page.items) ?? [];

  return <section className="space-y-3 border-t pt-4" aria-labelledby="agent-tool-audit-title">
    <h3 id="agent-tool-audit-title" className="text-body font-medium">{t($ => $.tab_body.extensions.audit.title)}</h3>
    {audit.isPending && <p role="status" className="text-caption text-muted-foreground">{t($ => $.tab_body.extensions.audit.loading)}</p>}
    {audit.isError && <p role="alert" className="text-caption text-destructive">{t($ => $.tab_body.extensions.audit.load_failed)}</p>}
    {audit.isSuccess && entries.length === 0 && <p className="text-caption text-muted-foreground">{t($ => $.tab_body.extensions.audit.empty)}</p>}
    {entries.length > 0 && <ol className="divide-y rounded-lg border">
      {entries.map(entry => <li key={entry.id} className="space-y-2 p-3">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-caption">
          <span className="font-medium">{entry.toolName}</span>
          <span>{t($ => $.tab_body.extensions.audit.outcome[entry.outcome])}</span>
          <time className="text-muted-foreground" dateTime={entry.createdAt}>{new Date(entry.createdAt).toLocaleString()}</time>
          <span className="text-muted-foreground">{t($ => $.tab_body.extensions.audit.duration, { duration: entry.durationMs })}</span>
        </div>
        {entry.errorCode && <p className="text-caption text-destructive">{t($ => $.tab_body.extensions.audit.error_code, { code: entry.errorCode })}</p>}
        <dl className="grid min-w-0 gap-x-4 gap-y-1 text-micro text-muted-foreground sm:grid-cols-2">
          <div className="min-w-0"><dt>{t($ => $.tab_body.extensions.audit.input_digest)}</dt><dd className="break-all font-mono">{entry.inputDigest}</dd></div>
          {entry.resultDigest && <div className="min-w-0"><dt>{t($ => $.tab_body.extensions.audit.result_digest)}</dt><dd className="break-all font-mono">{entry.resultDigest}</dd></div>}
        </dl>
      </li>)}
    </ol>}
    {audit.hasNextPage && <Button size="sm" variant="outline" disabled={audit.isFetchingNextPage} onClick={() => audit.fetchNextPage()}>
      {audit.isFetchingNextPage ? t($ => $.tab_body.extensions.audit.loading) : t($ => $.tab_body.extensions.audit.load_more)}
    </Button>}
  </section>;
}
