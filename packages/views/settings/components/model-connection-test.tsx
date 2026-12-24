"use client";

import { useEffect, useMemo, useRef, type ReactNode } from "react";
import { LoaderCircle } from "lucide-react";
import { useTestWorkspaceModel } from "@multica/core/workspace/mutations";
import type { ModelConnectionInput, ModelConnectionResult } from "@multica/core/types/workspace-model";
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "../../i18n";

interface ModelConnectionTestProps {
  wsId: string;
  modelId?: string;
  config: ModelConnectionInput;
  apiKey?: string;
  disabled?: boolean;
  name?: string;
  actions?: ReactNode;
}

export function ModelConnectionTest({
  wsId,
  modelId,
  config,
  apiKey,
  disabled = false,
  name,
  actions,
}: ModelConnectionTestProps) {
  const { t } = useT("settings");
  const test = useTestWorkspaceModel(wsId);
  const abort = useRef<AbortController | null>(null);
  const input = useMemo(
    () => ({
      base_url: config.base_url,
      model: config.model,
      capabilities: config.capabilities,
      ...(apiKey !== undefined ? { api_key: apiKey } : {}),
    }),
    [config, apiKey],
  );
  const { reset } = test;
  useEffect(() => {
    reset();
    return () => {
      abort.current?.abort();
    };
  }, [wsId, modelId, input, reset]);

  // A result belongs only to the exact draft tested, even before effect cleanup.
  const current = test.variables?.input === input;
  const pending = current && test.isPending;
  const result = current ? test.data : undefined;
  const failed = current && (test.isError || (test.isSuccess && !test.data));

  function failureMessage(code: string) {
    switch (code) {
      case "model_authentication_failed":
        return t(($) => $.models.connection.auth_failed);
      case "model_not_found":
        return t(($) => $.models.connection.model_not_found);
      case "model_request_rejected":
        return t(($) => $.models.connection.request_rejected);
      case "model_quota_exceeded":
      case "model_rate_limited":
        return t(($) => $.models.connection.rate_limited);
      case "model_step_cancelled":
        return t(($) => $.models.connection.timeout);
      case "model_transport_error":
        return t(($) => $.models.connection.transport_failed);
      case "model_tool_call_failed":
      case "model_tool_result_failed":
        return t(($) => $.models.connection.tools_failed);
      case "model_runtime_unavailable":
      case "model_runtime_error":
        return t(($) => $.models.connection.runtime_failed);
      case "model_image_input_failed":
        return t(($) => $.models.connection.images_failed);
      case "model_request_too_large":
        return t(($) => $.models.connection.request_too_large);
      default:
        return t(($) => $.models.connection.failed);
    }
  }
  function stageName(stage: ModelConnectionResult["stage"]) {
    switch (stage) {
      case "runtime": return t(($) => $.models.connection.runtime);
      case "text": return t(($) => $.models.connection.text);
      case "tool_call": return t(($) => $.models.connection.tool_call);
      case "tool_result": return t(($) => $.models.connection.tool_result);
      case "image_input": return t(($) => $.models.connection.image_input);
      case "image_result": return t(($) => $.models.connection.image_result);
      default: return t(($) => $.models.connection.test);
    }
  }

  return (
    <div className="w-full min-w-0 space-y-2">
      <div className="flex flex-wrap items-start gap-2">
        <Button
          type="button"
          variant="outline"
          disabled={
            disabled || pending || !input.base_url.trim() || !input.model.trim()
          }
          aria-busy={pending}
          className="relative shrink-0"
          aria-label={
            name ? `${t(($) => $.models.connection.test)} ${name}` : t(($) => $.models.connection.test)
          }
          onClick={() => {
            abort.current?.abort();
            const controller = new AbortController();
            abort.current = controller;
            test.mutate({ id: modelId, input, signal: controller.signal });
          }}
        >
          <span className="grid grid-cols-[1rem_auto] items-center gap-2">
            <LoaderCircle aria-hidden="true" className={pending ? "animate-spin" : "invisible"} />
            <span className="grid">
              <span className={`col-start-1 row-start-1 ${pending ? "invisible" : ""}`} aria-hidden={pending}>{t(($) => $.models.connection.test)}</span>
              <span className={`col-start-1 row-start-1 ${pending ? "" : "invisible"}`} aria-hidden={!pending}>{t(($) => $.models.connection.testing)}</span>
            </span>
          </span>
        </Button>
        {actions}
      </div>
      <div className="h-24 min-w-0 overflow-y-auto break-words [overflow-wrap:anywhere]" data-slot="model-connection-result" tabIndex={pending || result || failed ? 0 : undefined}>
        {pending && (
          <p role="status" className="text-caption text-muted-foreground">
            {t(($) => $.models.connection.wait)}
          </p>
        )}
        {result && (
          <p
            role={result.ok ? "status" : "alert"}
            className={`text-caption ${result.ok ? "text-muted-foreground" : "text-destructive"}`}
          >
            {result.ok
              ? t(($) => $.models.connection.success, { ms: result.duration_ms })
              : t(($) => $.models.connection.failure_detail, {
                  stage: stageName(result.stage),
                  message: failureMessage(result.code),
                  ms: result.duration_ms,
                })}
          </p>
        )}
        {result?.checks && (
          <ul className="text-caption text-muted-foreground">
            {result.checks.map((check, index) => (
              <li key={`${check.stage}-${index}`}>
                {t(($) => $.models.connection.check_detail, { stage: stageName(check.stage), result: check.ok ? t(($) => $.models.connection.passed) : t(($) => $.models.connection.not_passed), ms: check.duration_ms })}
              </li>
            ))}
          </ul>
        )}
        {failed && (
          <p role="alert" className="max-w-sm text-caption text-destructive">
            {t(($) => $.models.connection.failed)}
          </p>
        )}
      </div>
    </div>
  );
}
