---
name: jev-router
description: Deploy, configure and inspect Jev Model Router. Use for Docker Compose setup, providers, model cards, routing preferences, connection tests, provider proxies, or automatic and explicit model selection.
license: Apache-2.0
metadata:
  protocols:
    - cli
---

# Jev Model Router

## Deploy

For an existing instance, skip deployment and use [remote CLI setup](../../docs/cli-installation.md#manage-a-remote-instance), then continue with Discover. For a new instance:

1. Obtain a checkout of `https://github.com/zerone-agents/jev-model-router` and verify `docker compose version` works. If this skill was installed separately, resolve repository-relative links against that checkout; use its matching revision for the documentation and Compose files.
2. Read [Docker Compose Quickstart](../../quickstart/README.md) before deployment. In the checkout's `quickstart/` directory, copy `.env.example` to `.env` only for a fresh setup. Provision distinct settings and inference tokens plus an encryption master key as described there; protect `.env` with mode 600 and back up the master key separately. Preserve existing configuration and volumes when reusing a deployment.
3. From `quickstart/`, run `docker compose up -d`, then `docker compose ps`. Confirm the `router` service is healthy. Keep the default loopback binding for local use; follow the quickstart's HTTPS and dashboard-origin instructions for remote access.
4. Run `docker compose exec -T router jev-router schema` and `docker compose exec -T router jev-router call status.get --json -` with `{}` on stdin. Both must succeed before configuration. Container health alone does not verify upstream models.
5. Continue with Configure and verify below. Inside Compose, prefix CLI commands with `docker compose exec -T router`; pass local JSON files through stdin with `--json -`. Configure providers and disabled model cards, test and enable models, then configure `decision.put` for multi-candidate automatic routing. Follow Managed credentials below when supplying API keys.

## Discover

Run `jev-router --help` and `jev-router --version` locally. Use `jev-router schema` against the target instance to discover available capabilities, then `jev-router schema <capability>` for its input, effects, role, examples and risk. Discovery requires the settings credential, resolved from the configured env/file reference. Keep credentials out of command arguments and output.

## Configure and verify

1. Read the relevant resource and version with `call <capability> --json <file|->`; simple reads also accept `--id`, `--cursor`, `--limit`.
2. Prepare a complete replacement resource using its runtime schema. Prefer write-only `api_key` with encrypted managed storage for both LLM providers and the decision backend, following the credential-handling rules below. Use server-resolved `secret_ref` when external secret management is required. Give models task-oriented descriptions and explicit capability declarations. External ID `auto` is reserved, including for disabled models.
3. Write with `--expected-version N --idempotency-key KEY`. On an unknown network outcome, retry the identical operation with the same key within 24 hours. A changed payload needs a new key; a version conflict needs a fresh read and a deliberate update.
4. Create models disabled, run `models.test` with only their ID, then enable through `models.put` if authorized. The fixed test checks basic connectivity with `Reply OK.` and 16 output tokens; it does not prove all declared capabilities.
5. Use `route.inspect` with a supported chat request to inspect selection. It generates no answer and changes no configuration; automatic model or effort selection can invoke the configured decision backend, which may be paid. Read back saved resources and report the observed version and operation ID.

Machine results go to stdout; diagnostics go to stderr. A top-level successful `models.test` operation can contain `data.ok=false`; inspect both levels. Distinguish saved configuration, successful connectivity and successful generation.

## Managed credentials

Prefer encrypted managed `api_key` configuration for both `providers.put` (LLM providers) and `decision.put`. Discover the target instance schema first. The operator provisions the encryption master key once; subsequent API key writes and rotations require no restart. External `env:` and `file:` references remain supported.

**Default: ask the user to execute credential configuration themselves in their own terminal.** Provide commands with placeholders and hidden input or a protected local JSON file/stdin. Do not ask the user to paste a key into the conversation. Assist with submitting an actual API key only when the user explicitly confirms that their environment is secure and has no leakage risk, and explicitly provides that key to the Agent for configuration. Possession of an earlier key alone does not satisfy this condition. Keep keys out of shell arguments, history, logs, output, committed files and diagnostics.

Supply exactly one of `api_key` or `secret_ref` over HTTPS (loopback HTTP permits local development and SSH tunnels). Use the version/idempotency workflow for writes and rotation. Responses return an opaque managed reference, never the plaintext key. Preserve the reference on metadata-only replacements. Provider references belong to their original provider; decision references belong to the decision backend. Never exchange references between those owners.

Read back the saved configuration. For LLM providers, inspect masked status and explicitly run `models.test`. For the decision backend, use `route.inspect` with multiple eligible candidates to exercise model selection; privacy-enabled inspection also invokes classification. Saving alone does not test connectivity. Immutable encrypted revisions preserve credentials for in-flight requests. Deletion is not emergency revocation. Master-key rotation requires a separate migration; see [deployment and recovery](../../docs/configuration.md#managed-provider-credentials).

## Configure provider egress

When a generation provider needs a proxy, read the
[provider egress workflow](../../docs/configuration.md#provider-egress-proxy)
and, for Compose, the [optional Mihomo setup](../../quickstart/README.md#optional-provider-egress-with-mihomo).
Ask the operator to configure subscription URLs and node credentials locally in
the private proxy configuration; keep those secrets out of chat and Router inputs.
The managed API-key rules above continue to apply.

1. Discover the deployed `providers.put` schema and require `proxy_url` support.
   Read the provider and current version. Preserve the complete resource and
   opaque credential reference; strip read-envelope metadata from the write.
2. Set an explicit `http://host:port` or `socks5://host:port` reachable from Router.
   In Compose, use `http://mihomo:7890`, keeping the provider API URL unchanged.
   Omission preserves an existing value; explicit null restores direct access.
3. Apply with expected version and idempotency key. Read back the full resource
   and compare proxy, endpoint, protocol, compatibility settings and credential
   reference. Saving must not be reported as a connectivity test.
4. With permission to call the upstream, run `models.test` on a disabled model
   or preserve the enablement of an existing model. Require both success flags.
   Enable only when authorized, then verify real JSON and SSE through the desired
   public protocol, including the terminal event. Record the observed outcome.

Generation ignores process proxy environment variables. Probes use the same
configured proxy; decision calls are unchanged. Failed targets never retry
through direct access, though Auto can choose another eligible model as a
separate attempt. Proxy changes preserve calibration and isolate new client and
health identities; in-flight requests continue with their original snapshot.

## Routing boundaries

Edit `prompt` to adjust preferences; the default is one balanced template. `auto` evaluates each request independently and may retry once with another eligible model after a retryable generation failure. Explicit selection uses an enabled external model ID, still obeys compatibility checks, and is not silently switched.

With privacy routing disabled, conversation text may go to the configured decision service. The model-selection projection excludes images, tool definitions, tool arguments and outputs; tool IDs, names and result associations remain. Opt-in privacy routing instead classifies the complete current request locally before routing. It does not guarantee classification accuracy or retain a cross-request local lock. ArbiterOS and privacy session locking remain future capabilities. Disabling a model affects new requests; it does not revoke an in-flight snapshot.


## Reasoning controls

Discover the current `models.put` and `route.inspect` schemas first. Chat requests support `chat_template_kwargs: {"enable_thinking": true|false}` and `reasoning_effort`; template kwargs cannot contain arbitrary provider overrides. SDK `thinking: {type: "enabled"}` becomes `chat_template_kwargs.enable_thinking=true` on the wire. Top-level `enable_thinking` is an alias; when both spellings are present, their booleans must agree.

For explicit models, valid thinking and effort controls use the configured provider encoding without requiring matching `capabilities.reasoning` declarations; the upstream determines support. Auto uses these declarations for automatic effort and rejects manual effort, disabled thinking and fixed budgets. Use an explicit model when you need these controls. See [Configure automatic effort](#configure-automatic-effort).

When an upstream rejects the thinking switch, discover `providers.put` and read
the [provider thinking workflow](../../docs/configuration.md#provider-thinking-mode).
Use `top_level` for boolean `enable_thinking`, or `chat_template_kwargs` for the
nested switch. Use `always_on` only for an OpenAI-compatible provider whose every
model always reasons. It preserves positive effort and the upstream default when
effort is omitted, accepts enabled thinking without sending a switch, and rejects
disabled thinking. Read, replace and read back the complete provider resource,
preserving its opaque credential reference and unrelated settings. Omission on
replacement resets to nested encoding. Verify the intended JSON/SSE client paths;
configuration success alone does not prove compatibility.

Validate the actual endpoint/model in JSON and SSE. Chat inspection shares generation checks; native Messages requires full execution checks. Output limits remain independent. Explicit controls are never silently dropped or downgraded, and explicit requests never switch models. Responses preserve text `reasoning_content`, including thinking-only SSE events; OpenAI-compatible history can replay this text. Native signed-tool responses have only the narrow BigModel exception below; encrypted reasoning remains unsupported.

When validating parallel tools, check distinct call IDs and indexes, execute each
tool result against its own ID, and replay signatures at their original call.
The Router automatically fills missing OpenAI-compatible stream indexes when
identity is unambiguous; conflicting or ambiguous fragments fail explicitly.
Follow the [streaming tool compatibility checks](../../docs/compatibility.md#google-openai-compatible-thought-signatures).
A successful routing record proves stream completion, not client-side tool
execution; capture the client stream during reproduction if tool execution fails.

## Anthropic Messages

Configure an official Anthropic SDK with the Router root base URL, inference API key, and `model: "auto"` or an enabled external model ID. `POST /v1/messages` requires `anthropic-version: 2023-06-01` and JSON, and accepts inference `x-api-key` or Bearer. Both headers together must authenticate the same identity and role; settings credentials and dashboard cookies do not authorize inference. Use `max_tokens` within 16–10000000.

Text/system, HTTPS or base64 images, ordinary tools and tool result continuation, JSON/SSE, sampling, structured JSON Schema output, `thinking: {type: "adaptive"|"disabled"}` and explicit `output_config.effort` are implemented for the published combinations. The current generator still uses an OpenAI-compatible upstream. `thinking.enabled.budget_tokens`, native signed/redacted thinking, cache control, server tools and beta features are rejected; do not silently change a caller's request to make it fit. Bifrost's replay marker is bookkeeping, not a Claude integrity signature.

SSE starts with unknown usage as `{}` and updates reported counts at the end; missing counts are never fabricated. This differs from strict Anthropic initial-usage requirements and has been tested with official SDK 0.52.0. A request with stop sequences fails if the upstream stop reason cannot identify whether/which sequence matched. SSE also has a 16 MiB decoded-frame total and 65536-frame limit; exceeding either fails explicitly without successful truncation. Errors use Anthropic shapes with Router `request-id`; midstream errors never emit a successful message_stop. Router does not retry; official SDK clients may retry by default, so set maxRetries/max_retries to 0 when proving a single upstream call. See [compatibility and limitations](../../docs/compatibility.md#anthropic-messages-issue-23) and [example](../../examples/anthropic-messages.mjs). This local SDK evidence does not establish compatibility with every deployment or model.

## OpenAI Responses API

Providers can be configured with `protocol: "openai_responses"` (with `base_url` as the API prefix such as `https://api.openai.com/v1`; `providers.get` reports the effective `/responses` endpoint). `models.test` and background recovery probes send a minimal stateless Responses request (`store: false`, `max_output_tokens`) instead of a Chat request.

In PR-1, `POST /v1/responses` supports native stateless passthrough (JSON and SSE) to `openai_responses` upstreams using Bearer inference authentication:

- Outbound requests always force `"store": false`. Only `model` and `store: false` are rewritten; responses and SSE events rewrite `model` / `response.model` back to the external model ID.
- Stateful fields (`store: true`, non-empty `previous_response_id`, `conversation`, `input` containing `item_reference`, `background: true`) fail locally with HTTP `422` (`unsupported_request`) and 0 upstream calls. Duplicate JSON keys fail with HTTP `400` (`invalid_request`).
- Stateful paths (`GET/DELETE /v1/responses/{id}`, `POST /v1/responses/{id}/cancel`, `GET /v1/responses/{id}/input_items`) return HTTP `501` (`unsupported_request`) with 0 upstream calls.
- Cross-protocol `Responses ⇄ Chat Completions` conversion (JSON + SSE) is enabled:
  - `POST /v1/responses` → `openai` (Chat): requires explicit `strict` (`true`/`false`) on `function` tools, rejects non-`function` tools and request-side `reasoning.summary`, maps upstream Chat `reasoning_content` (JSON and SSE deltas) to standard Responses `reasoning` output items (`id: "rs_..."`, `summary: [{type: "summary_text", text: ...}]`), rejects late streamed `reasoning_content` after assistant content or tool calls (`502 upstream_error` if uncommitted, or committed `HTTP 200` SSE `event: error` with `code: "upstream_error"` and no `response.completed`/`response.failed`), allows replaying those `summary_text` `reasoning` items when followed by an `assistant` message or `function_call` (rejecting unattached reasoning summaries, `encrypted_content`, and raw `reasoning.content` with `422 unsupported_request`), allows self-contained historical `message.id` on replay (still rejects `item_reference`), converts tool result blocks (`input_text` ↔ `text`), and rejects ambiguous concurrent `developer` + `system`/`instructions`.
  - `POST /v1/chat/completions` → `openai_responses`: forces outbound `"store": false`, explicitly emits `"strict": false` when omitted, rejects `n > 1`, non-empty `stop`, `logprobs`/`top_logprobs`, `chat_template_kwargs`, `extra_content` thought signatures, and `message.name`; preserves `developer` natively; reconciles streamed tool argument deltas and preserves `call_id` as Chat `tool_calls[].id`.
  - Output-side validation rejects unconvertible output items, `encrypted_content`, `reasoning_text` body, `reasoning.summary` on `Chat -> Responses`, and `extra_content` thought signatures instead of silently dropping them. On `Responses -> Chat`, upstream `reasoning_content` is mapped to Responses `reasoning` `summary_text`.
- `POST /v1/responses` → `anthropic` (Messages) is enabled in P2 PR-1 (JSON + SSE): strict lossless conversion requiring explicit `strict: false` on `function` tools, rejecting non-`function` tools, `reasoning`, non-`text` `text.format`, and ambiguous `developer` + `system`/`instructions`. Omitted `max_output_tokens` defaults to `4096` (aligned with planning reserve, distinct from explicit `4096`). `refusal` maps to `incomplete(content_filter)` when text can be preserved. Usage sums `input + cache_read + cache_creation` into `input_tokens` with `cached_tokens = cache_read` (SSE merges `message_start` and `message_delta` without double-counting). Cross-protocol reuse hit, publish, and `query_id` inheritance are isolated while preserving P1 native reuse.
- `POST /v1/messages` → `openai_responses` (Responses) is enabled in P2 PR-2 (JSON + SSE), completing the 3×3 protocol matrix: forces outbound `"store": false`, emits explicit `"strict": false` for `/v1/messages` tools (which omit `strict`; explicit `strict: true`/`false` is rejected at the HTTP schema layer with `400 invalid_request_error` and never downgraded), preserves `/v1/messages` error mapping (`400 invalid_request_error` for explicit unsupported requests and `anthropic-beta`; `422 no_candidates` when `auto` excludes all candidates), rejects `thinking`/`redacted_thinking`/`cache_control`/`server_tool_use`/`stop_sequences`/`top_k`/`is_error: true` and Responses `refusal`/`reasoning`, locks response `id` and event↔`status`, reconciles terminal text by `(item_id, content_index)`, checks terminal tool sets bidirectionally with `item_id`/`call_id`/`name`/`output_index`/initial-args guards, requires prior `output_item.added` for tool reconciliation on `completed`/`incomplete`, rejects duplicate keys and usage conflicts/nulls (including `in_progress` vs terminal and `usage: null` / `input_tokens_details: null`), and isolates cross-protocol reuse hit/publish/`query_id` inheritance. Responses tool continuation reuse is enabled under an isolated `"responses"` protocol domain (strict unique trailing `function_call` + `function_call_output` pairs), and calibration reads terminal-only `input_tokens` / `cached_tokens`.
- Verification: `go test -count=1 ./internal/routing/... ./internal/provider/... ./internal/management/... ./internal/transport/http/... ./internal/app/... ./contracts/...` and `JEV_TEST_OPENAI_SDK=<node-project-with-openai> go test -v -run TestUnmodifiedOpenAISDK ./internal/transport/http/...`.

## Human dashboard

When the user wants the management page, run `jev-router dashboard` against the running instance; use `--url` for an HTTP(S) root address or `--no-open` to return its URL without network access or a browser. It does not start the server. `serve` provides `/dashboard/` with embedded assets.

The user enters the settings credential in the browser. Never add it to a URL or browser-opening command. The page exchanges it once for a 7-day HttpOnly session; refresh and same-credential restart restore login. Logout revokes the request session. CLI continues to use Bearer credentials. Remote browser use requires HTTPS and a configured public `dashboard_origin`; consult [deployment and recovery](../../docs/configuration.md#dashboard-sessions). Runtime `call.protocol.session` describes the authentication endpoints; never silently retry a failed write or a stale-session logout. The UI reads status, models, prompt and records, and edits descriptions and the prompt. Continue to use runtime schema and CLI for other management operations.

### Decision budget

Startup `decision_max_bytes` (or `JEV_ROUTER_DECISION_MAX_BYTES`, env takes precedence) configures the serialized Jev request budget; restart to apply. Default: 32000 bytes, a conservative local heuristic informed by Jev's documented 32k-token state-plus-longest-question limit, not an official byte recommendation or exact tokenizer count. Larger values require upstream validation. Auto generation and `route.inspect` use the same projection whenever model or effort selection needs a decision call.

The latest user message, its current-turn continuation and the immediately preceding question-and-answer group share priority over older history. Short confirmations are interpreted against that preceding exchange by both model and effort instructions. Complete text stays intact when it fits; long text may retain only its beginning and end. Older groups use remaining space, with no separate history percentage cap. Consult [decision context](../../docs/architecture.md#decision-context) when diagnosing omitted history or truncated text, rather than assuming the last message alone determined selection.

Jev receives no tool definitions. Tool history contains only paired execution records (call IDs, tool names and result references), without arguments, outputs or accompanying execution-message text. Structural metadata can force an optional group to be omitted. The generation upstream receives the full original request.

## Routing records

For Auto `no_candidates`, check `error.candidate_exclusions` or the failed
`records.list` entry. If `candidate_exclusions_truncated` is true, only the
first 200 entries are available. For `adapter_incompatible` on `tools`,
compare Chat `route.inspect` before and after loading each MCP tool. The
Router preserves root `$schema` on function parameters. Keep validation
constraints intact when diagnosing an unsupported schema.

Discover `records.list` for paginated routing records. Use `offset` and `limit` for numbered pages, or continue with `next_cursor`; do not combine a nonempty cursor with a nonzero offset. `total` is the currently retained count; new writes and cleanup can change pages between calls. `decision_ms` measures selection only, not generation. `request_summary` retains at most 500 Unicode characters from the latest user query after reminder filtering and whitespace normalization, without an extra model call. It skips reminder-only and tool-result-only user messages, so Agent continuations retain the preceding query. Image-containing or unrecognized messages without visible text, and plain empty text, stop the search instead of borrowing an older query. Consult the [summary contract](../../contracts/README.md#routing-record-pagination-and-retention) when interpreting filtered or missing text. Existing records are not rewritten; older records may still have shorter or missing summaries. Records default to seven days and 100000 entries, discarding the oldest first. Configure `retention_days` / `JEV_ROUTER_RETENTION_DAYS` and `record_max_count` / `JEV_ROUTER_RECORD_MAX_COUNT`, then restart. Writes remain best effort, with degradation reported by `status.get`.

### Diagnose record storage

When storage warnings appear, discover `status.get` and call it with `{}` on stdin.
Read `record_storage.writes` and `record_storage.maintenance` separately, preserving
their last failure reason/time and last success time before a restart clears them.
Older servers may omit these diagnostics; report that limitation.

For `sqlite_busy`, check for competing SQLite readers and writers. After contention
ends, verify `records.list` and a newer `record_storage.writes.last_success_at`
after a test inference. A failed commit is never automatically replayed.
For `records_degraded`, treat the record history as potentially incomplete even
if recent writes succeed. For `record_maintenance_degraded`, investigate overdue
expiry cleanup rather than inferring lost routing records; verify recovery through
a later status with maintenance degradation cleared. Follow the
[storage diagnostic checks](../../docs/configuration.md#record-storage-diagnostics)
for timeouts, storage errors and independent maintenance settings. Finish by
reporting which operation failed, whether it has recovered, and any remaining
uncertainty about missing records. Reading records successfully is not proof that
every record was saved.

### Generation context estimate

Inspect exposes optional `context_estimate` with semantic_bytes_v1 component accounting, separate input and output reserve, and total. This is heuristic (`context_exact=false`), independent of Jev decision bytes. For OpenAI upstreams, unspecified output reserves 4096 locally without injecting a limit; native Anthropic targets send and reserve 65536. If every otherwise eligible auto candidate exceeds capacity only by inexact estimation, `context_estimate_fallback` retains all candidates with the largest context window: one is selected directly, while multiple ties go through one Jev decision; the path remains context_estimate_fallback. Capability checks remain enforced; explicit models skip local context estimation/admission entirely and never switch; capacity is delegated to the upstream. Explicit inspect omits context_estimate and leaves context_exact=false (not counted). Generation requests remain complete and upstream errors do not trigger retries.

### Calibrate model capacity

For near-limit Auto capacity errors, discover the calibration operations.
Read `status.get.dynamic_calibration`, page through `calibration.list` with
`next_cursor` as `cursor`, then call `calibration.get` with the model ID in
`model_id`. Compare the matching estimator, profile and length bucket against
`route.inspect.capacity_checks` for Chat. For Messages use a real generation
record. Compare `attempts[].context_usage` with actual generation usage and
keep decision tokens separate. Unknown counts provide no evidence.

Only reset when authorized. Call `calibration.reset` with `model_id` and
optionally `profile` or both `profile` and `length_bucket`. This clears the
selected scope across estimators and invalidates dependent coverage. Supply
the current version and one idempotency key. Replay the same envelope after
uncertainty. Read back affected groups and check that the manual configuration
remains intact. If `restore_degraded` is true, a new reset fails with
`storage_error`. Check storage and restart to restore evidence before retrying
the same operation. New observations can arrive immediately after reset.

For manual cold start, read [context calibration](../../docs/context-calibration.md)
before measuring or changing a factor. Discover `models.put`, `providers.get` and
`route.inspect`; only write calibration after the independent holdout gates pass.
Use the versioned CLI write/readback workflow, matching the actual provider,
upstream model, endpoint, protocol and estimator. Preserve evidence on unrelated
edits; use `context_calibration: null` for deliberate removal.

Inspect `capacity_checks` for admitted and excluded candidates. Compare base and
adjusted input separately from output reserve; read the calibration skip reason
and uncovered input categories. Treat `heuristic_fallback` separately from ordinary
admission. It can still invoke an estimated-overflow model. Exact counts and
explicit selection bypass calibration. Tools skip manual text calibration but can
use a validated dynamic tools factor. Images, structured output, native cache
markers and unclassified components use the whole-request base estimate.
Confirm both inspection and a real inference request. A configuration readback
alone does not prove calibration.

## Native Anthropic upstreams

Discover and preserve `Provider.protocol` on replacements: `openai` is the default; `anthropic` selects native Messages upstream for OpenAI Chat and Messages clients. Use an API-prefix base_url such as `https://api.anthropic.com/v1`; the adapter adds `/messages`. Read the derived endpoint with providers.get, and test connectivity before enabling a model. For OpenAI Chat clients, omitted max_tokens/max_completion_tokens becomes 65536 on native targets, including routing capacity reservation.

Native tools support default or enabled thinking on initial and continuation requests, with assistant reasoning_content replayed as unsigned thinking. True means adaptive; false or reasoning_effort=none means disabled. Low/medium/high/max effort remains exact; minimal/xhigh and conflicting controls are rejected. Upstream models may reject disabled thinking; do not force it for tools. Encrypted thinking remains unsupported. Inspect and generation reject fields the native adapter cannot preserve before selecting that candidate. Native `/v1/messages` clients can target native Anthropic upstream: preserve original thinking/signatures/redacted/cache and require max_tokens. Their native path does not apply the Chat signature conversion above. Auto has no signature affinity; use the same explicit model for stable replay. Check max_tokens before using tool arguments: a final streamed tool can be incomplete, and Router never repairs or executes it. Local mocked SDK tests do not establish real upstream compatibility. The two BigModel models passed 12 original Agent SDK examples through a local Router; see the [compatibility and validation scope](../../docs/compatibility.md).

For Chat requests targeting the official BigModel HTTPS Anthropic endpoint (`https://open.bigmodel.cn/api/anthropic/v1`), set `chat_unsigned_thinking: true` in `providers.put` to retain visible thinking and omit the signature when translating responses with tools. A model can override this policy using the same field in `models.put`. Preserve the field on replacements. When both fields are omitted, the existing GLM-5.3 and GLM-5.3 Flash compatibility remains active. This setting only applies to Chat conversion. Native Messages continues to preserve signatures. Validate a tool call and its tool-result continuation before enabling this policy for a new upstream.

### Browser Playground

Runtime discovery exposes `call.protocol.playground` for a browser-only, rate-limited text generation experience. Open the dashboard and use its Settings Cookie session; this is not a capability callable through `jev-router call`, and Settings Bearer does not grant generation access. Existing CLI/SDK inference remains unchanged.

Playground makes real decision/generation calls and can incur charges. Discover the effective limits through its authenticated status endpoint. Do not bypass exhausted Playground quotas by switching credentials, sessions, or endpoints. Do not automatically retry a generated request after cancellation, a 429, or a partial stream.


### Third-party Jev-compatible endpoints

For local D3 deployments and model-size switching, follow the [decision service guide](../../services/decision_common/README.md#d3-model-variants): select `D3_VARIANT` (default `nano`), provision its verified snapshot, then recreate the service. Configure the Router using the existing `decision.put` capability; the service does not download weights during inference.

Discover `decision.put` before configuring a third-party Jev-compatible service. Set `base_url`, `path` and `model` from that service's API documentation; no third-party provider is special-cased. The optional `path` defaults to the official `/v1/systemone`. Supported services must accept Bearer authentication and native Jev `state` / `questions` requests, returning Choice answers. Verify compatibility rather than assuming any decision API is interchangeable.

Prefer write-only `api_key`, following the credential-handling rules above; external `env:` or `file:` references remain supported. Preserve `path` on replacements unless intentionally resetting it to the official default. Use `route.inspect` with multiple eligible candidates to verify the decision backend; one candidate bypasses Jev. Never put a real key in documentation or committed examples.

### Inspect and recover generation health

Discover the instance schema before using health fields. `models.list` and
`models.get` expose observed health; `route.inspect` explains auto health exclusions,
including no-candidate failures. These reads do not generate test completions.
Unknown targets are eligible; isolated targets are excluded only from auto.

To check recovery, run `models.test` with the model ID. This sends fixed text to
the configured provider, may cost money, and updates health even for disabled
models; it never enables a model. Read `data.ok`, `health`, and `persisted` rather
than assuming top-level success means the provider succeeded. On failure, inspect
`data.diagnostic` for the upstream HTTP status, recognized error code and sanitized
provider explanation. Retain the management operation ID for correlation; it is
not an inference request ID. Older servers may only provide `data.error`.
Retry a busy probe
later. Explicit inference remains available for isolated models and can restore
health on complete success. Do not resubmit read-only `health` fields in models.put.

`permission_denied_error` is a recognized availability failure and isolates the
target from Auto immediately. Generic HTTP 403 or `permission_error` alone stays
health-neutral. Isolation does not set `enabled=false`; disable configuration only
when authorized. Correct access or subscription problems before checking recovery.

A `health_degraded` warning or absent health data means inspection/persistence is
unavailable, not that every model is healthy. Check instance storage. Back up the
whole SQLite database including its internal fingerprint key; do not delete the
key to reset isolation. Key rotation is not implemented.


## Inspect Auto fallback

Use `jev-router-cli schema status.get` and `jev-router-cli schema records.list` against the target instance before operating. `status.get` exposes effective `auto_fallback`; configuration uses the documented startup environment/file fields. Public Auto inference may perform one reselection after an eligible generation failure, so one request can incur two charges. Explicit model IDs do not switch.

Use the returned Router request ID to find its `records.list` entry and inspect `error_field` and `attempts`; `error_field` contains an allowlisted protocol field name or `unknown_field`, never its value. Only safe metadata is persisted. Error responses can include sanitized response-only attempt details. Do not infer zero cost from missing usage or automatically replay a failed request. `route.inspect` evaluates one selection and does not forecast fallback.

## Continue Google signed tool calls

Use Chat Completions for Google OpenAI-compatible thought signatures. Discover
`route.inspect` and confirm the model has `tools: true` before a tool exchange.
Keep `extra_content.google.thought_signature` on its original assistant message
or tool call; assemble SSE metadata as well as content and arguments. Replay the
complete assistant message followed by matching tool results. Choose the same
explicit model for continuation because Auto has no signature affinity.

Verify two real turns with the intended SDK before claiming compatibility: the
first must return a tool call with its signature, and the second must send that
signature unchanged and finish normally. A simple `models.test` does not verify
this. Use request IDs and encrypted original failure captures if continuation
fails. The [signature contract](../../contracts/README.md#google-thought-signatures-in-chat)
defines limits, diagnostics and the native Messages conversion exclusions.

## Decision usage in routing records

`records.list` exposes optional `decision_usage` on each record and attempt.
`input_tokens` and `output_tokens` sum known decision usage, including failed
decisions and Auto reselection. `complete=false` means one or more invoked
decisions failed or lack valid usage; the counts are only a lower bound, not a final cost.
`invocations` counts decision adapter calls, including local failures before
transmission, and is not a billable request count. With privacy disabled, explicit and sole-candidate paths that do not require automatic effort
selection report zero invocations and complete zero usage. When privacy is enabled, these paths can invoke the classifier. Historical records omit
this object: treat their decision cost as unknown, never zero.

These counts exclude generation usage. Use the actual inference request ID to
join records with generation results; a separate `route.inspect` call incurs
its own decision and cannot stand in for execution usage. Records remain best
effort; missing records or `records_degraded` prevent complete reconciliation.

## Configure automatic effort

Discover `models.get`, `models.put` and `route.inspect` on the target instance.
Read the current model and version. Preserve all writable replacement fields,
remove read-only `health` and `automatic_effort_levels`, and declare supported
levels in `capabilities.reasoning`, e.g.
`[{"reasoning_effort":"low"},{"reasoning_effort":"high"}]` after confirming upstream
support. Apply version/idempotency safeguards and read back the derived
`automatic_effort_levels`. These declarations automatically enable Auto effort;
there is no second enablement flag. Legacy `auto_effort` is ignored on load and
rejected on writes. The dashboard displays levels read-only.

Auto uses independent model and task-effort judgments in one Jev request.
Levels ascend minimal/low/medium/high/xhigh/max. The router uses the nearest
allowed level at or below the answer, or the lowest allowed level if no lower
one exists. Anthropic automatic configuration supports low/medium/high/max.
Models without usable effort declarations receive no injected effort. These labels do not measure
cross-model ability, token budget or price.

Verify `effective_effort` with Chat-format `route.inspect`, then use actual
inference to validate provider acceptance. Inspection is another decision call,
not a prediction guaranteed identical to a later decision. Native Messages
budgets, output_config and signed history cannot be inspected through this Chat
contract; verify them through full `/v1/messages` requests instead.

Explicit model IDs never add automatic effort or a model-selection call; enabled privacy classification can still invoke the decision service. Auto rejects manual
effort (Chat reasoning_effort or Messages output_config.effort), disabled thinking
and fixed thinking budgets with HTTP 400. Use an explicit model for these controls.
Enabled/adaptive thinking without a fixed budget remains subject to adapter support. A sole model with multiple
allowed levels still incurs an effort decision. A sole singleton applies its
only level directly. Auto fallback adapts each attempt independently.

Playground route events expose optional `effective_effort` for the current attempt. The dashboard shows configured automatic effort levels and the actual outgoing effort read-only. Missing effort is shown as not set, without inferring provider defaults. Configuration remains CLI/Agent-managed; successful public inference response metadata is unchanged.

Routing records expose optional `effective_effort` on the record and each generation attempt. The record retains the latest generation attempt value, including when a subsequent routing attempt fails. A later generation with no effort clears the previous value. Historical and unset values display as an em dash; no provider default is inferred. Attempt diagnostics carry the same optional field. Existing JSON record storage requires no table migration.


## Configure local Laya decisions

When asked to use local Laya, first read the optional Laya section in
[Compose Quickstart](../../quickstart/README.md) and the
[service guide](../../services/laya/README.md). Confirm image availability before
choosing prebuilt deployment; use the documented build override while publication
is pending. Preserve existing Router configuration, credentials and volumes.

1. Provision the pinned weights explicitly. Confirm service readiness after
   startup; a successful download alone is insufficient.
2. Discover `decision.put` and read `decision.get` plus the current configuration
   version. Use the Compose service address and allowlisted model alias from the
   service guide. Use the dedicated `env:DECISION_API_KEY` reference, with its value
   provided to both services through private deployment configuration.
3. Save with the current version and an idempotency key, then read back the entire
   decision resource. Report any unrelated configuration change as a failure.
4. Run Chat-format Auto `route.inspect`, then actual inference through the desired
   public protocol. For native Messages use `/v1/messages`; Chat inspection does
   not verify native signed thinking or budget fields. Inspect routing records
   for selected model, effort and failures.
5. Distinguish configuration readiness, service health, successful decisions and
   generation quality in the result. `jev_choice` is a legacy selection identifier,
   not proof that the hosted Jev model was used.

On `input_too_large`, report the relevant token limit; retain all candidate and
prompt content. The service head defaults to 512 tokens; operators can configure
`LAYA_HEAD_TOKENS` (1–8188) and restart, while retaining the total context and
per-option limits. Raising the budget requires workload validation. Do not silently
shorten descriptions, change the configured budget or switch to a cloud decider. On `overloaded`, wait for the active worker rather
than opening parallel retries. On `model_unavailable`, check service readiness and
provisioned artifacts; Settings and explicit model requests remain independent.
Local Laya selection does not establish sensitive-data protection or local generation.


For native macOS Laya deployment, operators may set `LAYA_DEVICE=mps` and restart;
CPU remains the default. Confirm authenticated metadata and readiness, then run
inspection. If MPS is unavailable, initialization fails without CPU fallback.
Linux Compose remains CPU-only and does not expose the Mac GPU.

## Configure local Decider or D3 decisions

Follow the same schema discovery, versioned `decision.put`, readback and
`route.inspect` sequence as local Laya. Consult
[local decision service deployment](../../services/decision_common/README.md)
for image availability, explicit weight provisioning and GPU configuration.
Compose exposes `http://decider:8090` or `http://d3:8090` only on its internal
network, with matching model aliases and `env:DECISION_API_KEY`. Do not infer
sensitive-session protection from use of a local decision model. Confirm readiness
and actual inference separately from a successful configuration write.

## Privacy routing configuration

Discover `privacy.get`, `privacy.put`, `privacy.prompt.get`, and `privacy.prompt.put` before use. Privacy defaults off and requires the decision service to be explicitly configured with `location: local` before enabling. Location is an administrator declaration, not network verification. Writes use the current version and an idempotency key.

Read `decision.get`, declare a verified local decision service using `decision.put`, and read it back. Then use `privacy.put` with `{"enabled":true}` and verify `privacy.get`. Customize the default prompt through `privacy.prompt.put` with `{"text":"..."}` and verify `privacy.prompt.get`. Mark eligible generation models `local` through `models.put`; the router trusts those declarations. If no compatible local model is available, sensitive or uncertain requests fail. Explicit cloud selections are rejected, not replaced. Auto fallback reuses the classification and remains local-only when restricted.

Test with synthetic, non-secret examples using inference and Chat-format `route.inspect`. Inspection performs its own classification and may consume local decision resources. Use `records.list` with `{"privacy_only":true}` for privacy outcome, restriction, duration, failure, and aggregate decision usage. The filter applies before pagination and total counting; omit it for all routing records. Historical privacy records remain queryable after disabling privacy routing. The existing request summary remains stored and may contain sensitive content. Each request is classified independently; if the caller drops prior context, it cannot inherit a local-only lock. Classifiers can produce false negatives, and unsupported or oversized inputs are treated as uncertain. Evaluate the selected model for the intended data before enabling cloud routing; the included [limited evaluation](../../evals/privacy-routing-evaluation.md) documents observed misses.

## Inspect failed request captures

Use a Settings Bearer credential and discover `records.capture.list`,
`records.capture.get`, and `records.capture.delete` through runtime schema.
The capture list remains available after ordinary routing records expire.
Pass a nonzero `next_before` back as `before` to continue listing. A
routing record with `failure_capture_available` also provides a Request ID.

Pass `{"request_id":"REQUEST_ID"}` as JSON input to get or delete. Redirect
the get response to a local file to export the structured evidence. Delete
is retry-safe and removes the capture while retaining the routing record.
An expired or deleted capture returns `not_found` on get.

Failure capture exports may include confidential original request bodies
under `original_requests`. Decode `bytes_base64` for byte-exact inspection
and check each body's state before using it. Treat exports as sensitive and
avoid printing or sharing original payloads unless authorized.

## Diagnose Auto tool continuations

Use Settings and inspect the current instance before considering a clear.

```sh
printf '{}' | jev-router call status.get --json -
jev-router call route.inspect --json continuation.json
printf '{"limit":10}' | jev-router call records.list --json -
```

Supply the full Chat history and all direct tool results in continuation.json. Inspection can call the decision service but never generates or warms the cache. For Messages check real request IDs in records. Compare the initial `reuse` with each attempt and the final path. A hit skips model and effort selection. Privacy classification and fallback may still incur calls. Check `selection_calls_saved` separately from hits. Shared credentials cannot distinguish identical histories from different users.

For a `not_found` miss, check the preceding response with flat `records.list` across query boundaries. Its `reuse.publication` explains whether it published a usable tool association. Check the winning attempt after fallback. For `history_mismatch`, compare the complete ordered history including reasoning and signatures. Avoid logging tool arguments or credentials. See the [publication outcomes](../../contracts/README.md#tool-continuation-reuse).

When asked to clear, run `printf '{}' | jev-router call reuse.clear --json -` once per intended replica. Check `removed`, `generation` and the subsequent status. This operation preserves configuration and counters. Avoid automatic retry after an uncertain outcome because it could erase new entries. Use explicit selection when signed history requires a stable model across restarts.

For a Query overview, call `records.list` with `{"group_by":"query","limit":20}`. Each row summarizes the latest retained Turn and includes `turn_count`. To inspect the full sequence, replace the grouping option with `{"query_id":"<returned ID>","limit":20}` and follow `next_cursor` until empty. Use the individual Turn's `request_id` for failure capture. Identical summaries alone never join two records.
