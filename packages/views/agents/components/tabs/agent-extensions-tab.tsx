"use client";

import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import type { Agent, AgentCapabilityCandidate } from "@multica/core/types";
import {
  useAddAgentCapability,
  useDeleteAgentCapability,
  useSetAgentCapabilityEnabled,
  agentCapabilitiesOptions,
  workspaceCapabilityCatalogOptions,
} from "@multica/core/workspace";
import { useWorkspaceId } from "@multica/core/hooks";
import { Button } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { useT } from "../../../i18n";
import { AgentToolInvocationAudit } from "./agent-tool-invocation-audit";

interface AgentExtensionsTabProps {
  agent: Agent;
  canEdit: boolean;
}

function capabilityKey(candidate: AgentCapabilityCandidate): string {
  return `${candidate.provider}:${candidate.provider_id}:${candidate.capability_key}`;
}

function isStaleBinding(
  candidate: AgentCapabilityCandidate,
  binding: {
    provider_version: string;
    provider_digest: string;
    tools: string[];
    schema_digests: Record<string, string>;
  },
): boolean {
  if (
    candidate.provider_version !== binding.provider_version ||
    candidate.provider_digest !== binding.provider_digest
  ) {
    return true;
  }
  return binding.tools.some((name) => {
    const currentTool = candidate.tools.find((tool) => tool.name === name);
    const digestKey = candidate.provider === "plugin_hook" ? candidate.capability_key : name;
    return !currentTool || binding.schema_digests[digestKey] !== currentTool.schema_digest;
  });
}

export function AgentExtensionsTab({ agent, canEdit }: AgentExtensionsTabProps) {
  const { t } = useT("agents");
  const workspaceId = useWorkspaceId();
  const [draftTools, setDraftTools] = useState<Record<string, string[]>>({});
  const catalogQuery = useQuery(workspaceCapabilityCatalogOptions(workspaceId));
  const bindingsQuery = useQuery(agentCapabilitiesOptions(workspaceId, agent.id));
  const addBinding = useAddAgentCapability(workspaceId, agent.id);
  const setBindingEnabled = useSetAgentCapabilityEnabled(workspaceId, agent.id);
  const deleteBinding = useDeleteAgentCapability(workspaceId, agent.id);

  const candidates = useMemo(() => catalogQuery.data ?? [], [catalogQuery.data]);
  const bindings = useMemo(() => bindingsQuery.data ?? [], [bindingsQuery.data]);
  const bindingByKey = useMemo(() => {
    const map = new Map<string, (typeof bindings)[number]>();
    for (const binding of bindings) {
      map.set(
        `${binding.provider}:${binding.provider_id}:${binding.capability_key}`,
        binding,
      );
    }
    return map;
  }, [bindings]);

  const candidateKeys = useMemo(
    () => new Set(candidates.map(capabilityKey)),
    [candidates],
  );
  const staleBindings = bindings.filter(
    (binding) =>
      !candidateKeys.has(
        `${binding.provider}:${binding.provider_id}:${binding.capability_key}`,
      ),
  );
  const isMutating =
    addBinding.isPending ||
    setBindingEnabled.isPending ||
    deleteBinding.isPending;

  const selectedToolsFor = (
    candidate: AgentCapabilityCandidate,
    binding: (typeof bindings)[number] | undefined,
    stale: boolean,
  ) => {
    const key = capabilityKey(candidate);
    if (draftTools[key]) return draftTools[key];
    if (!binding) return [];
    return stale ? [] : binding.tools;
  };

  const missingRequiredToolsFor = (
    override?: {
      candidate: AgentCapabilityCandidate;
      selected: string[];
      enabled: boolean;
    },
  ) => {
    const required = new Set<string>();
    const enabled = new Set<string>();
    for (const candidate of candidates) {
      const binding = bindingByKey.get(capabilityKey(candidate));
      const stale = binding ? isStaleBinding(candidate, binding) : false;
      const isOverride = override?.candidate === candidate;
      const selected = isOverride
        ? override.selected
        : draftTools[capabilityKey(candidate)] ?? (stale ? [] : binding?.tools ?? []);
      const isEnabled = isOverride
        ? override.enabled
        : binding
          ? binding.enabled && !stale
          : candidate.provider !== "multica" && selected.length > 0;
      if (!isEnabled) continue;
      for (const tool of candidate.tools) {
        if (!selected.includes(tool.name)) continue;
        for (const dependency of tool.requires_tools ?? []) required.add(dependency);
        if (candidate.provider === "multica") enabled.add(tool.name);
      }
    }
    return [...required].filter((tool) => !enabled.has(tool));
  };

  const missingRequiredTools = missingRequiredToolsFor();

  const saveTools = (
    candidate: AgentCapabilityCandidate,
    tools: string[],
    enabled = true,
  ) => {
    if (
      candidate.provider !== "plugin_hook" &&
      candidate.provider !== "plugin_mcp" &&
      candidate.provider !== "multica"
    ) {
      return;
    }
    addBinding.mutate(
      {
        provider: candidate.provider,
        provider_id: candidate.provider_id,
        provider_version: candidate.provider_version,
        provider_digest: candidate.provider_digest,
        capability_key: candidate.capability_key,
        tools,
        schema_digests: Object.fromEntries(
          candidate.tools
            .filter((tool) => tools.includes(tool.name))
            .map((tool) => [
              candidate.provider === "plugin_hook" ? candidate.capability_key : tool.name,
              tool.schema_digest,
            ]),
        ),
        enabled,
        expected_revision: bindingByKey.get(capabilityKey(candidate))?.revision ?? 0,
      },
      {
        onSuccess: () => {
          setDraftTools((current) => {
            const next = { ...current };
            delete next[capabilityKey(candidate)];
            return next;
          });
        },
        onError: () => toast.error(t(($) => $.tab_body.extensions.save_failed_toast)),
      },
    );
  };

  const toggleTool = (
    candidate: AgentCapabilityCandidate,
    binding: (typeof bindings)[number] | undefined,
    stale: boolean,
    toolName: string,
    checked: boolean,
  ) => {
    const selected = selectedToolsFor(candidate, binding, stale);
    const nextTools = checked
      ? [...selected, toolName]
      : selected.filter((name) => name !== toolName);
    const uniqueTools = [...new Set(nextTools)];
    if (!binding || stale) {
      setDraftTools((current) => ({
        ...current,
        [capabilityKey(candidate)]: uniqueTools,
      }));
      return;
    }
    if (uniqueTools.length === 0) {
      deleteBinding.mutate({ bindingId: binding.id, expectedRevision: binding.revision }, {
        onError: () => toast.error(t(($) => $.tab_body.extensions.remove_failed_toast)),
      });
      return;
    }
    saveTools(candidate, uniqueTools, binding.enabled);
  };

  if (catalogQuery.isLoading || bindingsQuery.isLoading) {
    return <p className="text-caption text-muted-foreground">{t(($) => $.tab_body.extensions.loading)}</p>;
  }

  if (catalogQuery.isError || bindingsQuery.isError) {
    return <p role="alert" className="text-caption text-destructive">{t(($) => $.tab_body.extensions.load_failed)}</p>;
  }

  return (
    <div className="space-y-4">
      <p className="text-caption text-muted-foreground">
        {t(($) => $.tab_body.extensions.intro)}
      </p>
      {missingRequiredTools.length > 0 && (
        <p role="status" className="rounded-md bg-muted px-3 py-2 text-caption text-muted-foreground">
          {t(($) => $.tab_body.extensions.required_tools_missing, {
            tools: missingRequiredTools.join(", "),
          })}
        </p>
      )}

      {candidates.length === 0 && staleBindings.length === 0 ? (
        <p className="rounded-lg border border-dashed p-4 text-caption text-muted-foreground">
          {t(($) => $.tab_body.extensions.empty)}
        </p>
      ) : (
        <ul className="space-y-3">
          {candidates.map((candidate) => {
            const key = capabilityKey(candidate);
            const binding = bindingByKey.get(key);
            const stale = binding ? isStaleBinding(candidate, binding) : false;
            const selected = selectedToolsFor(candidate, binding, stale);
            const hasAllRequiredTools = selected.length > 0;

            return (
              <li key={key} className="space-y-3 rounded-lg border p-4">
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0">
                    <h3 className="text-body font-medium">{candidate.name}</h3>
                    {candidate.description && (
                      <p className="mt-1 text-caption text-muted-foreground">
                        {candidate.description}
                      </p>
                    )}
                    <p className="mt-1 text-micro text-muted-foreground">
                      {candidate.provider} · {candidate.provider_version}
                    </p>
                  </div>
                  {binding && (
                    <label className="flex items-center gap-2 text-caption">
                      <Checkbox
                        checked={binding.enabled}
                        disabled={
                          !canEdit || isMutating || (stale && !binding.enabled)
                        }
                        onCheckedChange={(value) =>
                          setBindingEnabled.mutate(
                            { bindingId: binding.id, enabled: value === true, expectedRevision: binding.revision },
                            {
                              onError: () =>
                                toast.error(t(($) => $.tab_body.extensions.save_failed_toast)),
                            },
                          )
                        }
                        aria-label={t(($) => $.tab_body.extensions.enabled_aria, {
                          name: candidate.name,
                        })}
                      />
                      {t(($) => binding.enabled
                        ? $.tab_body.extensions.enabled
                        : $.tab_body.extensions.disabled)}
                    </label>
                  )}
                </div>

                {stale && (
                  <p role="status" className="rounded-md bg-muted px-3 py-2 text-caption text-muted-foreground">
                    {t(($) => $.tab_body.extensions.stale)}
                  </p>
                )}

                {candidate.tools.length > 0 && (
                  <ul className="divide-y rounded-md border">
                    {candidate.tools.map((tool) => {
                      const checked = selected.includes(tool.name);
                      return (
                        <li key={tool.name} className="flex items-start gap-3 p-3">
                          <Checkbox
                            checked={checked}
                            disabled={!canEdit || isMutating}
                            onCheckedChange={(value) =>
                              toggleTool(candidate, binding, stale, tool.name, value === true)
                            }
                            aria-label={t(($) => $.tab_body.extensions.tool_toggle_aria, {
                              tool: tool.name,
                            })}
                          />
                          <div className="min-w-0">
                            <p className="break-all text-caption font-medium">{tool.name}</p>
                            <p className="break-all font-mono text-micro text-muted-foreground">
                              {tool.schema_digest}
                            </p>
                            {tool.description && (
                              <p className="mt-0.5 text-micro text-muted-foreground">
                                {tool.description}
                              </p>
                            )}
                            {tool.managed_assets?.map((contract) => (
                              <div key={`${contract.mode}-${contract.result}`} className="mt-2 space-y-1 text-micro text-muted-foreground">
                                <p>{t(($) => $.tab_body.extensions.managed_asset_contract, {
                                  mode: t(($) => $.tab_body.extensions[contract.mode]),
                                  result: t(($) => $.tab_body.extensions[contract.result]),
                                })}</p>
                                <p className="break-all font-mono">
                                  {Object.values(contract.arguments).filter(Boolean).join(" · ")}
                                </p>
                                {tool.required_scopes && tool.required_scopes.length > 0 && (
                                  <p>{t(($) => $.tab_body.extensions.required_scopes, {
                                    scopes: tool.required_scopes.join(", "),
                                  })}</p>
                                )}
                              </div>
                            ))}
                            {tool.requires_tools && tool.requires_tools.length > 0 && (
                              <p className="mt-1 text-micro text-muted-foreground">
                                {t(($) => $.tab_body.extensions.required_tools, {
                                  tools: tool.requires_tools.join(", "),
                                })}
                              </p>
                            )}
                          </div>
                        </li>
                      );
                    })}
                  </ul>
                )}

                <div className="flex flex-wrap gap-2">
                  {(!binding || stale) && (
                    <Button
                      type="button"
                      size="sm"
                      disabled={
                        !canEdit || isMutating || !hasAllRequiredTools ||
                        missingRequiredToolsFor({ candidate, selected, enabled: true }).length > 0
                      }
                      aria-busy={addBinding.isPending}
                      onClick={() => saveTools(candidate, selected, binding?.enabled ?? true)}
                    >
                      {t(($) => binding
                        ? $.tab_body.extensions.reauthorize
                        : $.tab_body.extensions.add)}
                    </Button>
                  )}
                  {binding && canEdit && (
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      disabled={isMutating}
                      aria-busy={deleteBinding.isPending}
                      onClick={() =>
                        deleteBinding.mutate({ bindingId: binding.id, expectedRevision: binding.revision }, {
                          onError: () =>
                            toast.error(t(($) => $.tab_body.extensions.remove_failed_toast)),
                        })
                      }
                    >
                      {t(($) => $.tab_body.extensions.remove)}
                    </Button>
                  )}
                </div>
              </li>
            );
          })}

          {staleBindings.map((binding) => (
            <li
              key={binding.id}
              className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-amber-500/30 p-4"
            >
              <div className="min-w-0">
                <h3 className="break-all text-body font-medium">{binding.capability_key}</h3>
                <p className="mt-1 text-caption text-muted-foreground">
                  {t(($) => $.tab_body.extensions.unavailable)}
                </p>
              </div>
              {canEdit && (
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={isMutating}
                  onClick={() =>
                    deleteBinding.mutate({ bindingId: binding.id, expectedRevision: binding.revision }, {
                      onError: () =>
                        toast.error(t(($) => $.tab_body.extensions.remove_failed_toast)),
                    })
                  }
                >
                  {t(($) => $.tab_body.extensions.remove)}
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}
      <AgentToolInvocationAudit agentId={agent.id} />
    </div>
  );
}
