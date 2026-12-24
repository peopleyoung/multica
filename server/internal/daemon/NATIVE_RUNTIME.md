# Built-in DeepSeek Harness

The `native` product provider runs the pinned official SDK from the managed
`harness-runtime` distribution. `pkg/harness` maps product permissions to
upstream configuration; `pkg/agent/harness.go` owns stdio/process lifecycle.
The daemon owns claims, concurrency, heartbeat and product message delivery.
There is no Multica model loop, checkpoint store, tool executor or job service.

Build the local CLI and its runtime with `make build`; `make up C=daemon`
packages the runtime before launching the daemon. Node is bundled. An explicit
absolute `MULTICA_HARNESS_DIR` overrides the CLI-adjacent distribution.
Installed agent CLIs and their account settings are never discovered.

Workspace model connection checks also require this complete distribution beside
the server binary (or `MULTICA_HARNESS_DIR`). They launch the same official SDK
profile and forward through `llm.Client.Forward` with the workspace quota/ledger.
Each check has a private temporary home, loopback gateway and a single harmless
MCP tool; files, shell, skills, business tools and retries are disabled. Provider
credentials remain in Go and never enter the child environment. Text, tool-result
continuation, and, when enabled, original and tool-result images are verified.
Each request is bounded to three minutes, with at most three requests without
images or five with images. Stage results are additive to the existing test API.
Passing verifies the configured protocol and output-budget parameter with small
synthetic input, not the provider's declared maximum context or upload throughput.

Upstream owns JSONL history under
`<workspaces>/.harness/<workspace>/<agent>/<scope>/sessions`. Resume requires
those local files and an existing upstream session ID. A missing session fails;
it never silently starts a fresh conversation. Launch profiles and credentials
are isolated in a private temporary home removed after process cleanup.

The task-scoped model gateway verifies the current daemon credential, runtime,
workspace membership, agent and claim generation on every request. It forwards
standard Chat Completions or Responses with a fixed model, quota admission and
no provider-side conversation storage. Supplier credentials remain on the API
server. Select the protocol and output budget supported by the actual upstream
route; a successful short text response does not establish tool compatibility.
The gateway does not negotiate protocols or clamp a configured output limit.
The gateway and admission transport share a 32 MiB request limit, including
inline images and history. Oversized payloads return HTTP 413 with
`X-Should-Retry: false` before quota reservation or upstream forwarding.
Known SDK model error codes produce fixed product diagnostics; provider error
messages and unknown codes are never copied into task results. Multica business
operations use a separate task `mat_` credential and ordinary APIs through
run-scoped MCP tools.

Harness attachment input requests return inline images and up to 64 KiB of
text. Archives and other binary documents are referenced by ID. The workspace
download tool reauthorizes the current claim and streams the original file
(up to 100 MiB) into a new workspace file when writes are enabled. Interrupted
downloads remove partial output. Preannotation is limited to its assigned crop.

Ordinary model requests use the official adapter's 4 MiB base64 image budget.
Its `image/offload` events replace the oldest occurrences with text containing
their read-only attachment paths; normalized originals, text and tool results
remain in official storage. The decisions survive resume, and reading an old
image introduces a new occurrence. Pixel dimensions and per-image encoding
targets retain the upstream defaults. Submission-only preannotation retains the
upstream image budget because it cannot re-read omitted input. Provider retries
are bounded to one after the initial attempt; connection probes still use zero.
The shared HTTP client bounds connection/upload after admission with
`MULTICA_LLM_UPLOAD_TIMEOUT` (default `60s`, positive durations up to `5m`). This
applies to deployment and workspace models. Increase it for measured slow upload
links; it does not repair transport failures. The timer disarms when the complete
request is written. It does not shorten reasoning or streaming. An incomplete
upload returns a fixed OpenAI-shaped HTTP
408 `model_upload_timeout` error and `X-Should-Retry: false`; the official retry
policy may still make its single retry. No business tool or whole task is replayed.
HTTP transport failures before a response return a fixed HTTP 502
`model_transport_error`; transport deadlines and upstream HTTP 408 return a fixed
HTTP 408 `model_request_timeout`. Provider 408 bodies are not forwarded because
some gateways label body-read timeouts as `invalid_request_error`. The official
adapter retains its one-retry ceiling, so a transient disconnect can recover
without replaying a task. Actual request validation and provider HTTP 400 remain
request errors. Gateway diagnostics record only task/request IDs, request bytes,
stage and typed transport categories, never raw transport or provider messages.

Issue field and status updates use `PUT /api/issues/{id}` with the changed
fields in the JSON body. The delivery prompt and business tool description
include a complete call example. The MCP host rejects a missing, null, empty or
non-object issue update body before HTTP and returns a fixed correction hint.
It never supplies guessed fields. Business tool failures expose the HTTP status
and, for 405, only known method names from `Allow`; they never expose response error
bodies, arbitrary header values or transport error strings. Writes are not
converted to another method or retried automatically.

For a comment-triggered task, replies on its issue require `body.parent_id`
equal to the trigger or a coalesced comment ID. The prompt gives the current
example; the host rejects an uncovered or missing parent locally without
rewriting it. Downloads create relative parent directories through `os.Root`
and preserve existing files with exclusive creation.

Assigned native skills and supporting files are materialized in
`<workdir>/.multica/skills` using the existing sidecar ownership/cleanup rules.
The official skill tool scans that directory. A missing MCP resource catalog
does not establish that a skill's external API is unavailable.

The official shell scrubs ambient credentials and accepts only `DSH_*` registry
keys. The lifecycle plugin explicitly supplies selected agent `custom_env`
values as the JSON object `DSH_MULTICA_ENV`; values never enter the profile.
Python skill scripts load it with
`os.environ.update(json.loads(os.environ.get("DSH_MULTICA_ENV", "{}")))`.
Managed `DSH_*`, `MULTICA_*` and `NODE_OPTIONS` cannot be selected. The model
gateway key remains outside shell; preannotation gets no business environment.

`write_files` and `shell` are the only agent permissions; runtime owner limits
bound both. Official file/shell sandbox policy enforces the chosen file mode.
This is not tenant isolation or a separate OS identity. Subagents, schedules,
plugin installation, user profile merges and interactive approvals are disabled.
Preannotation additionally removes file, skill and business tools, exposing only
its schema-validated result submission tool and original input images.

Success requires the current official completed outcome, SDK wait response and
matching successful persistence flush. Exit code zero alone is insufficient.
Cancelled processes are shut down and then their full process group/Job Object
is stopped. Supplement delivery requires an SDK receipt; uncertain input is not
replayed automatically. Background shell jobs remain owned by the current run.

For a local fake-model SDK test, set `MULTICA_TEST_HARNESS_DIR` to a built runtime
and run `go test ./pkg/agent -run TestHarnessDistribution -count=1 -v` from
`server`. This uses no real provider account. Default tests use fake peers.

Cutover and backup requirements are documented in
[the implementation guide](../../../docs/engineering/deepseek-harness-runtime.zh.md).
