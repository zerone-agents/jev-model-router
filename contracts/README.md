# Management capability contracts

`management.json` and `schemas/` are the shared source for server validation and runtime discovery. `GET /admin/v1/schema`, `GET /admin/v1/schema/{capability}` and `POST /admin/v1/call/{capability}` require Settings credentials. The UI reuses these capabilities to inspect status, descriptions, prompts and routing records, and edit descriptions/prompts. Playground uses the separate Cookie-only streaming capability defined below.

## Minimum capabilities

| Goal | Result and effects |
| --- | --- |
| Discover capabilities | Return versions, descriptions, schemas, authentication, risk and availability |
| Read status | Return instance and dependency status without exposing credentials |
| List/read models and providers | Paginate and filter by permissions; return descriptions and capabilities |
| Update model/provider configuration | Validate and atomically publish a configuration version |
| Read/update routing prompts | Read the current version and save edits; provide one default balanced template |
| Inspect routing | Return selection without generation or session changes; may call the decision API |
| Test connectivity | Send a fixed minimal generation request to a specified model, including disabled models; accept no arbitrary conversation, never enable automatically, and disclose cost/data transmission |
| Query routing records | Return bounded paginated records, including a user-text summary of at most 500 Unicode characters, without full conversations or free-form decision reasons |

Initial management capabilities use trusted administrator `settings` credentials. `inference` provides model lists and generation for all enabled models in the instance. These roles separate operations, not mutually untrusted tenants.

Configuration changes replace resources and validate the complete configuration before publishing a global version. Saving does not initiate network checks. Writes carry `expected_version` and an idempotency key. Mutation, version increment and the idempotent result commit together. Successful receipts remain replayable for 24 hours across restarts. Replay lookup precedes version validation. Validation failures consume no key; corrected retries still check the version. Version and idempotency conflicts use `config_conflict` and `idempotency_conflict` respectively.

CLI `--help` works offline; `schema` discovers actual instance capabilities. Complex input supports JSON files or stdin. Results default to JSON, logs use stderr, and the CLI neither prompts interactively nor hides retries. CLI/HTTP and end-to-end tests cover these behaviors.

## Model ID constraints

`auto` is reserved for automatic routing and cannot identify an enabled or disabled generation model. Machine schemas and server validation reject creation or public-ID changes using it before any configuration/version mutation. This restriction does not apply to upstream model names. Schema, transaction and runtime tests cover the reserved name. Initial IDs are stable: put creates or fully replaces by ID, with no rename operation.

## Required contract metadata

- Stable capability ID, description, input/output JSON Schema, parameter constraints, required fields and examples.
- Authentication/scopes, effects, possible cost/data transmission, L0–L3 risk and approval responsibility.
- Synchronous/asynchronous result semantics, `operation_id`, stable error code, `retryable` and recovery guidance.
- Pagination and bounded output, write idempotency keys, expected configuration versions and conflict rules.

Risk reflects actual impact; configuration writes are not universally low risk. New data destinations, relaxed sensitive-data protections or permission changes require stricter execution boundaries than description edits. Define and disclose approval mechanisms before implementation; never fabricate approval handles.

Read-only schema/status operations do not call paid models. Route inspection is not a purely local, side-effect-free preview. Declare an asynchronous capability available only after status queries and terminal states are implemented.

## Response conventions

Management results contain `ok`, `data` or `error`, `warnings` and `meta`. Meta includes operation ID, timestamp and schema version. Initial management operations are synchronous, with no asynchronous event protocol. The CLI maps structured errors to stable nonzero exit codes documented in the contract.

These conventions apply only to management. `/v1/chat/completions` retains its JSON/SSE format, `/v1/messages` uses Anthropic JSON/SSE, and `/v1/models` retains its model-list format. Public model lists contain no provider credentials or management metadata.

Reference: [AgentUse 0.2.0 protocol](https://www.zerone.run/zh/protocol). This directory does not claim protocol certification.

## Request and output schemas

The call body is `{"input":{...},"expected_version":1,"idempotency_key":"operation-key"}`; reads require only input. A capability's input_schema validates input, while output_schema describes successful response data. Writes return version/resource. For models.test, data.ok reports the probe outcome; top-level ok reports management-operation completion. schemas/results.json defines errors and exit codes.

Risk is metadata for callers, not a built-in approval engine. Settings users are trusted administrators; clients act on user authorization. schema/status makes no upstream calls. route.inspect/models.test descriptions disclose cost and external transmission.

Each runtime capability includes `call.method`, `call.path`, complete `call.schema` and `call.protocol`. schemas/call.json defines the write envelope and validates the boundary; capability input_schema is embedded in call.schema.input. call.protocol documents global-version recovery, successful replay ordering/identity scope/24-hour expiry, failure without key consumption, and shared HTTP/CLI error mappings. Idempotency expiry and server calculations share results.json. Querying one capability schema is sufficient to learn complete call and retry rules.

Prompt lengths consistently use JSON Schema maxLength Unicode character counts, capped at 16384. Full-configuration saves reuse prompt.put validation. Jev serialized-byte budgets are independent: a valid saved prompt may still exceed the multi-candidate decision budget and return budget_exceeded.

Auto generation and `route.inspect` share decision context allocation whenever model or effort selection requires a decision call. The current user message, its continuation and the preceding question-and-answer group take priority over older history; short confirmations are interpreted against that exchange. The shared budget may truncate long text or omit optional groups while preserving tool associations. See [decision context](../docs/architecture.md#decision-context) for allocation and omission rules. This changes neither capability inputs nor the original generation request.

`providers.get` returns read-only endpoint and `api_key_masked`. Keys longer than eight characters expose only the first four plus `***`; shorter keys are fully masked, and unresolved keys return null. Full keys never enter management responses. Masked fields are not configuration inputs.

## Managed credentials

`providers.put` and `decision.put` accept exactly one of `api_key` and `secret_ref`. api_key is write-only, nonempty UTF-8, at most 16384 bytes and contains no CR/LF/NUL. Schema maxLength also limits characters; shared runtime validation enforces the stricter byte limit. Writes require a server master key. Credentials, resource configuration, global version and sanitized idempotent results commit together. Responses contain immutable `managed:<revision-id>` references. Provider details show masked prefixes; resolution failures return null and a `provider_credential_unavailable` warning. Provider references must belong to that provider; decision credentials bind to an independent decision-backend identity. References cannot cross these owners. Decision reads return only references, never plaintext.

Inline-key writes use a master-key-derived HMAC digest for idempotency. SQL, receipts and configuration snapshots store no plaintext. Missing or undecryptable keys return generic `config_missing`, without plaintext fallback. Provider rotation does not change credential revisions captured by in-flight requests. Historical ciphertext remains; deletion is neither physical erasure nor emergency revocation. The CLI rejects inline keys over non-loopback HTTP and does not follow redirects. Operators configure HTTPS reverse proxies.

## Provider proxy configuration

`providers.put` accepts nullable `proxy_url`. Create plus omission means direct;
replacement plus omission preserves the stored value; explicit `null` clears it.
Get/list/new write results return the canonical URL or null. Pre-upgrade
idempotency receipts may omit the field until expiry. Retry the original payload,
not a canonicalized readback: equivalent URLs and null/omission remain distinct
idempotency inputs. Proxy changes and inline key rotation commit atomically.

Supported forms are `http://host:port` and `socks5://host:port`, at most 4096
Unicode characters, with an explicit port in 1–65535. Bracket IPv6 literals.
Scheme/DNS host case and port spelling normalize; a root slash is removed.
Empty strings, userinfo, query/fragment, other paths, whitespace/control
characters and environment substitutions fail with generic `invalid_request`.
Proxy authentication and HTTPS proxy URLs are not supported.

Every generation and `models.test` path uses the provider transport. The API
endpoint stays unchanged; destination DNS is delegated to the proxy. A proxy
failure never retries that target directly. It can affect observed health and
trigger the existing Auto fallback to a different eligible target. Explicit
selection and probes do not switch models. Decision configuration has no proxy
field. Generation ignores `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY` and `NO_PROXY`.

Proxy edits isolate cached clients and health observations for new snapshots,
while existing requests retain their old snapshot. They preserve context
calibration; endpoint/protocol edits still invalidate it. Saving configuration
performs no connectivity test and does not change model enablement. Use the
[Agent configuration workflow](../docs/configuration.md#provider-egress-proxy)
to verify readback, probes and actual JSON/SSE separately.

## Dashboard session authentication

`schemas/session.json` defines authentication endpoints, lifetime, capacity, cookies and browser-origin requirements, published under `call.protocol.session`. Authentication endpoints are not configuration capabilities and consume neither versions nor idempotency keys. The CLI retains Settings Bearer authentication. Ordinary management accepts Cookie only when Authorization is absent; a valid cookie cannot override an invalid Bearer. Inference APIs require inference credentials. Chat and models retain Bearer; `/v1/messages` also accepts `x-api-key`, with both credentials required to be valid and share an identity/role if supplied together. Cookies grant no inference permission on these /v1 endpoints; Playground is the explicit exception below.

Login exchanges Settings Bearer plus an empty JSON object for an HttpOnly cookie and expires_at/csrf_token. Status restores CSRF; logout revokes only its request session. Cookie POST requests validate exact Origin, JSON and session-bound CSRF; GET requires X-Jev-Session: 1. Responses disable caching. Only successful login writes cookies. Status, logout and errors never clear them, preventing late responses from deleting another tab's new session. CSRF mismatches require explicit recovery and a new operation decision, never automatic replay. `session_limit` maps to HTTP 429 / CLI 6 with retryable=false.

## Model-list ordering

`models.list` defaults to ascending ID. `sort: "enabled_first"` places enabled models first, then disabled models, each group sorted by ID. Sorting precedes pagination. Keep sort unchanged and pass next_cursor unchanged across pages. A zero-based `offset` also permits direct navigation, but cannot be combined with a nonempty cursor. Responses include `total`. Dashboard defaults to 20 rows, offers 10/50/100 and uses enabled-first sorting. Configuration changes refresh the list from page one.

`models.list` supports live `query` filtering: case-insensitive, trimmed literal substring matching against model ID, description, provider/upstream names, location and visible status/capability labels. `language` is `en` by default or `zh`, selecting label wording. Filtering precedes sorting/pagination; total counts matches. Query changes restart at page one.

## Reasoning controls and model capabilities

Chat also accepts OpenAI's optional `store` boolean: `false` is accepted and ignored
(stateless routing never requests provider-side storage), while `store: true` fails
with HTTP 400 `unsupported_request` and `error_field: "store"`. All other undeclared
top-level fields remain rejected.

`chat.json` and `route.inspect` validate formats and values of `chat_template_kwargs.enable_thinking` and `reasoning_effort`, rejecting unknown template fields. With an explicit model, valid controls use the provider's configured thinking encoding without requiring matching capability declarations; see [provider thinking configuration](#provider-thinking-configuration). Native Anthropic maps thinking/effort through normalization rules and rejects combinations that cannot be preserved; see the [compatibility matrix](../docs/compatibility.md#openai-clients-with-native-anthropic-upstream-50). The upstream decides model support. Explicit failures do not remove parameters, downgrade effort or switch models.

### Provider thinking configuration

`providers.put` accepts `thinking_format` for OpenAI-compatible upstreams.
Omission or `chat_template_kwargs` uses the nested thinking switch; `top_level`
sends the same boolean as `enable_thinking`. Omission on replacement resets to
the nested encoding, so preserve the field when updating other provider settings.

`always_on` is an administrator declaration that every model served by this
provider always reasons. It requires `protocol: openai` (or omitted protocol).
Enabled thinking is implicit: the adapter sends no thinking switch and retains
any positive `reasoning_effort`. Omitted effort remains omitted, preserving the
upstream default. Disabled thinking and `reasoning_effort: none` are rejected
before generation; neither is silently changed to enabled thinking. The policy
also applies when native Messages adaptive thinking is converted to Chat.
No vendor, endpoint or model name automatically enables this behavior.

The shared check applies to inspection and generation. Provider get/list/put
results expose the configured mode; replacement writes retain credentials using
the existing opaque `secret_ref`. Saving the declaration does not prove that all
upstream models satisfy it; validate the intended models through JSON and SSE.

For Auto, `capabilities.reasoning` supplies the supported levels used for automatic effort adaptation. Auto rejects manual effort, disabled thinking and fixed budgets before external calls; enabled/adaptive thinking remains subject to adapter support. See [Automatic task effort](#automatic-task-effort) for derivation, singleton behavior and upgrade rules. Chat JSON/SSE preserves textual reasoning_content and permits assistant-history replay. Google thought signatures use the narrow extension below; other signed/encrypted Chat reasoning formats remain unsupported.

## Google thought signatures in Chat

Chat JSON/SSE and `route.inspect` accept
`extra_content.google.thought_signature` on assistant messages and assistant
`tool_calls[]`. The signature is an opaque, nonempty string of at most 1048576
Unicode characters; the existing total request-body limit also applies. Other
extension keys, null values and signatures on non-assistant messages are rejected.
This is part of the shared Chat history schema published by CLI discovery.

OpenAI-compatible generation preserves each signature at its original message or
tool-call position, including signature-only SSE deltas. Clients must retain it
when assembling deltas and replaying history. The Router does not decode,
regenerate, copy between parallel calls or manufacture signatures. Invalid or
unsupported upstream extension shapes fail explicitly rather than being dropped.
A signature delta commits the stream, preventing Auto from combining it with a
second model's output.

For OpenAI-compatible streams that omit `tool_calls[].index`, the provider
adapter assigns stable indexes by call ID within each choice. Explicit indexes
are preserved and reserved before missing indexes in the same frame are assigned.
Argument fragments and opaque signatures stay on their original call. A fragment
without both ID and index can continue only one existing call; conflicting IDs,
index changes, or ambiguous continuations fail with `upstream_error` rather than
merging tools. Identity state is limited to 65536 calls and 16 MiB of ID bytes per
stream. A later explicit index that conflicts with an already emitted assigned
index fails rather than rewriting earlier output. This recovery also precedes
unsigned Chat-to-Messages conversion; its
signature rejection rules remain unchanged. No model allowlist or configuration
flag is required, and upstream finish reasons are unchanged.

Chat-to-native-Anthropic rejects signed Google history before generation.
Messages conversion rejects Google-signed OpenAI responses because its native
signature fields are not equivalent. Use Chat Completions with a stable explicit
model for these continuations; Auto provides no signature affinity or authenticity
validation. Model capability declarations still apply, including `tools`.
The text-only Playground contract does not expose or replay Google signature
metadata; use Chat Completions when exact signed continuation is required.

Signatures are excluded from Jev selection and ordinary routing records, and
redacted from public error details, including unlabelled echoes of known request
or stream signatures. When the diagnostic redaction budget is exceeded, public
error text is omitted while generation input remains intact. The full request
still reaches the configured local privacy classifier. Capacity estimation counts signature bytes, and signed
inputs skip pure-text calibration with `unknown_input`. Encrypted original
requests in failure capture retain signatures for exact replay; safe projected
captures omit them.

## Routing-record pagination and retention

`records.list` returns records, total and next_cursor. The default limit is 50, maximum 200. It supports zero-based offset or the existing cursor; nonempty cursor and nonzero offset cannot be mixed. Results follow reverse insertion order. Each query's count and rows share a database snapshot, but new writes/cleanup between pages may change contents; cross-request snapshots are not promised. UI defaults to 20 rows, offers 10/50/100 and page numbers, and returns to the last valid page after cleanup removes later pages.

`decision_ms` covers selection only: validation, filtering and any decision call. It excludes generation time; generation_ms is no longer emitted.

`request_summary` locates the latest user query locally by scanning messages backward. It skips non-user messages and user messages containing only complete `<system-reminder>...</system-reminder>` blocks and/or `tool_result` blocks, allowing surrounding whitespace. This preserves the query across SDK reminders and Messages tool continuations without including tool-result content.

For the selected user message, extraction removes complete blocks delimited by the exact reminder tags (including nested blocks), collapses whitespace and limits the text to 500 Unicode characters without another model call. Unmatched opening tags and their following text remain literal. An image-containing user message with no remaining text stops the search and omits the summary; it never substitutes an older query. Empty text and unrecognized content without visible text likewise stop the search. If all user messages are skippable, the summary is omitted. Image addresses, tool payloads and other conversation text are excluded. This projection changes neither generation nor decision input. Existing stored summaries remain unchanged, including older records with shorter or missing summaries.

Default retention is seven days and 100000 records, evicting the oldest by insertion order. Startup configuration controls both; see configuration.md.

Optional `route.inspect.context_estimate` returns semantic_bytes_v1 components and total input/output reserve. The context_estimate_fallback path means all eligible auto candidates exceeded estimated capacity and the largest-context fallback was used; it does not establish exact capacity. One largest candidate skips model selection but may still require an effort decision; ties send only those candidates to Jev once. The path remains context_estimate_fallback, retaining complete candidate_ids and decision usage.

Explicit-model route.inspect skips context estimation, omits context_estimate and sets context_exact=false to mean uncounted. It still validates request format, enabled state and capabilities.

### Record storage status

`status.get.record_storage` contains separate `writes` and `maintenance`
observations. Each has `degraded` and optional `last_success_at`,
`last_failure_at` and `last_failure_reason`. Times are UTC completion times;
unobserved success/failure fields are omitted. Failure reasons are limited to
`timeout`, `cancelled`, `sqlite_busy` and `storage_error`. The `sqlite_busy` reason
covers SQLite BUSY and LOCKED results, including extended codes. Raw database errors, filesystem paths,
request bodies and credentials are excluded.

`records_degraded` and its warning mirror `record_storage.writes.degraded` from
the same snapshot. A failed routing-record write remains degraded until restart,
even after later successful writes, because the missing record is not recovered.
`record_storage.maintenance` covers expiry cleanup for routing records and failure
captures. Its failure emits `record_maintenance_degraded` without asserting record
loss. The next successful cleanup clears only maintenance degradation and retains
its last failure details. All observations reset on process restart; they are not
an audit log. `failure_capture_degraded` continues to describe failed-capture
write persistence separately.

Runtime discovery publishes the complete diagnostic schema. Older instances may
omit `record_storage`; consumers must keep the legacy `records_degraded` behavior
and treat missing diagnostics as unavailable. The dashboard shows distinct write
and retention notices. See [operational checks](../docs/configuration.md#record-storage-diagnostics).

## Context calibration

Settings callers can discover `calibration.list`, `calibration.get` and
`calibration.reset`. Page with `limit` (1 to 100, default 50) and the returned
`next_cursor` until empty. Counts deduplicate Queries across overlapping
scopes. Detail uses `model_id` and separates Chat and native Messages. Each
leaf reports source, state, factor, evidence and validation when available.
`node_queries` lists L1 model, L2 profile and L3 bucket counts in order.
`epoch` fences in-flight feedback across Settings edits. The activation
generation identifies an effective policy within a binding.

Reset accepts `model_id`, optionally `profile` and then `length_bucket`. It
spans both estimators. Supply the write envelope with current version and a
fresh key. Receipt replay is safe after new observations. The configuration
version and manual factor stay unchanged. When restore is incomplete, a new
reset returns `storage_error` without committing a receipt. Resolve the storage
problem and restart before retrying. Check readback before issuing
another reset. `status.get.dynamic_calibration` reports runtime health.

Auto capacity checks can include `source`, `profile`, `length_bucket`, `level`,
`generation` and `sample_count`. A validated tools policy may apply even when
manual coverage excludes tools. Generation records expose optional
`attempts[].context_usage`. Absent actual input means unknown. Explicit
feedback carries `feedback_only` and cannot exclude a candidate.


`models.put` accepts optional `context_calibration` with integer `factor_bps`
(10000–40000) and an evidence `binding`. Read `providers.get` and `models.get`
first. Bind the provider ID, upstream name, provider API prefix without trailing
slashes, effective protocol, estimator version and `text_only` coverage.
`semantic_bytes_v1` describes Chat input; `native_messages_bytes_v1` describes
native Messages input. Evidence for one estimator does not activate the other.
Only explicitly write a factor after the independent acceptance gates in
[context calibration](../docs/context-calibration.md) pass.

Omitting calibration on a model replacement preserves existing evidence only
when its target binding is unchanged; `null` clears it. Explicitly supplied stale
bindings or retired estimator versions fail without a version increment. Changing
a model's provider/upstream clears omitted calibration. Provider endpoint or
protocol edits clear all affected models in the same versioned transaction.
Credential rotation, descriptions and other unrelated edits preserve it.
Previously persisted estimator versions remain readable but inactive; reactivation
requires a write with evidence for the current estimator.

`route.inspect.capacity_checks` explains every candidate that reached capacity
screening, including excluded candidates. It shows base/adjusted input, output
reserve, total, configured/applied factor and outcome. The selected
`context_estimate` remains the base estimate. Output reserve is added once, after
ceil-rounded, saturated integer scaling of heuristic input. Exact counts and
explicit selection bypass calibration; explicit inspection omits capacity checks.
`no_candidates` management errors also include available capacity checks.
Chat, Messages and `route.inspect` errors and failed inference records may
include `candidate_exclusions`. Each entry identifies an enabled model, its
first rejection reason and an optional safe field name. See `records.list`
for reason codes. At most 200 entries are returned. More set
`candidate_exclusions_truncated` to true.

Images, tool definitions, historical calls/results, tool choice and structured
output bypass manual calibration for the entire request. Inspection reports
`input_outside_calibration_coverage` and `uncovered_inputs`. Native cache or opaque
thinking and unclassified input also use the base estimate. Pure text, text blocks,
and code/JSON pasted as text are covered. Both inference and inspection use the
same planner; generation input remains complete.

An `excluded` outcome with `context_limit_exceeded` means ordinary admission
failed. `heuristic_fallback` keeps that reason: when all eligible candidates
exceed only heuristic capacity, the largest window remains callable. This is not
a hard capacity guarantee. Exact overflow cannot be reinstated by that fallback.

## Anthropic Messages inference contract

`schemas/messages.json` defines POST /v1/messages input; provider performs shared validation and target checks. Native Anthropic targets retain thinking budgets, signatures/redacted content, tool-result is_error, cache, sampling and metadata. OpenAI candidates reject combinations that cannot be preserved. max_tokens is required, from 16 to 10000000; enabled budget_tokens must be at least 1024 and below max_tokens. Native bodies change only model, while complete requests are estimated separately; decision projections omit sensitive native content. The version is fixed to 2023-06-01 and beta is rejected. See the [native Messages contract](../docs/compatibility.md#native-messages-clients-with-native-anthropic-upstream-51).

This entry uses a separate Anthropic error envelope, including top-level type:error, error.type/message and request_id on authentication failures. request-id equals X-Request-ID. See [compatibility documentation](../docs/compatibility.md#anthropic-messages-issue-23) for 400/401/403/404/405/413/422/429/500/502/503/504/529 mappings and streaming failures. Messages does not use the management envelope; sanitized upstream details appear in error.diagnostic.upstream_error.

Generation providers accept `protocol: "openai" | "anthropic" | "openai_responses"`. Omitted protocol defaults to `openai`, including replacement writes; preserve it when editing an Anthropic or OpenAI Responses provider. Reads return the effective protocol. Existing stored rows need no migration or version increment. `base_url` is the API prefix (for example `https://api.anthropic.com/v1` or `https://api.openai.com/v1`).

## OpenAI Responses inference contract (PR-1)

`POST /v1/responses` accepts inference Bearer credentials, returns `X-Request-ID`, enforces `MaxBodyBytes`, and supports native stateless passthrough (JSON and SSE) to `protocol: "openai_responses"` upstreams.

- **Forced statelessness**: Outbound requests to `openai_responses` upstreams always set `"store": false`, even when the client omits `store`. Only `model` (rewritten to `upstream_name` on request, external model `ID` on response/SSE `model` and `response.model`) and `store: false` are modified.
- **Local rejections (0 upstream calls)**:
  - Duplicate JSON keys or invalid JSON return HTTP `400` (`invalid_request`).
  - `store: true`, non-empty `previous_response_id`, `conversation`, `input` containing `item_reference`, and `background: true` return HTTP `422` (`unsupported_request`).
  - Stateful routes (`GET/DELETE /v1/responses/{id}`, `POST /v1/responses/{id}/cancel`, `GET /v1/responses/{id}/input_items`) return HTTP `501` (`unsupported_request`).
- **Protocol matrix (PR-2)**:
  - `POST /v1/responses` → `openai_responses`: native stateless passthrough (JSON + SSE).
  - `POST /v1/responses` → `openai` (Chat): strict lossless conversion (JSON + SSE); requires explicit `strict` (`true`/`false`) on `function` tools, rejects non-`function` tools, rejects request-side `reasoning.summary`, maps upstream Chat `reasoning_content` (JSON and SSE deltas) to standard Responses `reasoning` output items (`id: "rs_..."`, `summary: [{type: "summary_text", text: ...}]`) with strict lifecycle events before `message`/`function_call`, rejects late streamed `reasoning_content` after assistant content or tool calls (`502 upstream_error` if uncommitted, or committed `HTTP 200` SSE `event: error` with `code: "upstream_error"` and no `response.completed`/`response.failed`), allows replaying those `summary_text` `reasoning` items when followed by an `assistant` message or `function_call` (rejecting unattached trailing/interleaved `reasoning` summaries, `encrypted_content`, and raw `reasoning.content` with `422 unsupported_request`), allows self-contained historical `message.id` on replay (while still rejecting `item_reference`), converts tool result blocks (`input_text` ↔ `text`), and rejects ambiguous concurrent `developer` + `system`/`instructions`.
  - `POST /v1/chat/completions` → `openai_responses`: strict lossless conversion (JSON + SSE); forces outbound `"store": false`, explicitly writes `"strict": false` when omitted, rejects `n > 1`, non-empty `stop`, `logprobs`/`top_logprobs`, `chat_template_kwargs`, `extra_content` thought signatures, and `message.name`; preserves `developer` natively; reconciles streamed tool argument deltas against `done`/`completed`, preserves `call_id` as Chat `tool_calls[].id`, repairs missing tool indexes via `toolCallIndexes`, and sorts `output` by `output_index`.
  - `POST /v1/responses` → `anthropic` (Messages): **P2 PR-1 enabled**; strict lossless conversion (JSON + SSE) without relying on Bifrost's lossy helpers; requires explicit `strict: false` on `function` tools (rejects omitted `strict` or `strict: true`), rejects non-`function` tools, rejects `reasoning`, `text.format` other than `text`, and ambiguous concurrent `developer` + `system`/`instructions`; omitted `max_output_tokens` defaults to `4096` (aligned with planning reserve, distinct from explicit `4096`); maps `refusal` to `incomplete(content_filter)` (failing if no text can be preserved); converts Anthropic usage as `input_tokens = input + cache_read + cache_creation` with `input_tokens_details.cached_tokens = cache_read`; merges `message_start` + `message_delta` SSE usage without double-counting; only finalizes `{}` for confirmed empty tool input objects (truncated JSON fails); rejects `thinking`/`redacted_thinking`/`server_tool_use`/`pause_turn`/trailing frames after `message_stop`; isolates cross-protocol `reuse` hit/publish/`query_id` inheritance without disabling P1 native reuse.
  - `POST /v1/messages` → `openai_responses` (Responses): **P2 PR-2 enabled**; full 3×3 protocol matrix is now open. Strict lossless conversion (JSON + SSE) without relying on Bifrost's lossy helpers; forces outbound `"store": false`; `/v1/messages` tool schema omits `strict` (outbound to `openai_responses` explicitly writes `"strict": false`; explicit `strict: true` or `strict: false` is rejected at the HTTP schema layer with `400 invalid_request_error` and never downgraded); keeps `/v1/messages` error mapping (`400 invalid_request_error` for explicit unsupported requests and `anthropic-beta`, excluded under `auto` with `422 no_candidates` if no eligible candidate remains); rejects `thinking`/`redacted_thinking`/`cache_control`/`server_tool_use`/`document`/`stop_sequences`/`top_k`/`is_error: true`, unknown metadata keys, and Responses `refusal`/`reasoning`/built-in outputs; maps `call_id` to `tool_use.id`; converts usage as `input_tokens = total - cached_tokens` with `cache_read_input_tokens = cached_tokens` (rejecting conflicts including `in_progress` vs terminal, regressions, `cached > input`, and explicit `null` for `usage`/`input_tokens_details`/subfields); SSE locks response `id` and event↔`status` alignment, tracks and reconciles text by `(item_id, content_index)`, guards tool identity (`item_id`, `call_id`, `name`, `output_index`, and initial `arguments`), bidirectionally checks terminal tool sets (no missing/duplicate tools), buffers interleaved fragments within bounds, forbids deltas after `content_block_stop`, requires prior `output_item.added` before reconciling tool arguments on `completed`/`incomplete`, rejects duplicate keys on every frame, and waits for clean EOF before emitting `message_delta`/`message_stop`; isolates cross-protocol `reuse` hit/publish/`query_id` inheritance while preserving native reuse.
- **Output-side validation**: Unconvertible output items, built-in tool output items, `encrypted_content`, `reasoning_text` body, `reasoning.summary` on `Chat -> Responses`, and `extra_content` thought signatures are rejected (`502 upstream_error` if uncommitted without fallback, in-stream error if committed). On `Responses -> Chat`, upstream `reasoning_content` is mapped to a Responses `reasoning` item with `summary_text`.
- **Streaming & reuse**: Leading lifecycle events (`response.created`, `response.in_progress`) are buffered until semantic output arrives so pre-commit fallback exposes one `response.id` and monotonic `sequence_number`. Committed stream failures emit an in-stream `error` event without a success terminal. Native Responses tool continuation reuse is enabled under an isolated `"responses"` protocol domain for strict unique trailing `function_call` + `function_call_output` pairs (`output` required, linking `query_id` only on live hit), and calibration extracts terminal-only `input_tokens` / `cached_tokens` with explicit `0` and conflict checks.
- **Verification**: `go test -count=1 ./internal/routing/... ./internal/provider/... ./internal/management/... ./internal/transport/http/... ./internal/app/... ./contracts/...`; set `JEV_TEST_OPENAI_SDK=<node-project-with-openai>` to run the repeatable official OpenAI Node SDK regression test (`TestUnmodifiedOpenAISDK`).

## Playground browser generation

`schemas/playground.json` is the single source for dedicated endpoints, input, stream events, authentication and default limits. It is published under call.protocol.playground, not an ordinary /call capability. GET /admin/v1/playground returns enabled state, effective limits and remaining session/instance/UTC-day quotas. POST /admin/v1/playground/completions accepts model, text user/assistant messages and stream:true; assistant messages may include protocol-required reasoning_content. Other fields are rejected; the server injects output limits.

Both endpoints accept only Dashboard Settings cookies. GET requires X-Jev-Session; POST requires JSON, exact Origin/Host and session-bound CSRF. Authorization cannot substitute for the cookie, and cookies gain no /v1 inference permissions. This is a restricted browser-generation exception for Settings; Settings Bearer and general management calls do not provide generation.

No upstream call occurs before admission. Accepted calls receive no cost/count refunds. Auto may reselect once under the fallback policy; both attempts share one admission lease and quota charge. POST uses the shared inference lifecycle instead of calling route.inspect before generation. Successful selection emits route immediately without waiting for the first upstream event. Later generation failures are SSE errors. Event order is route, delta, done/error; delta separates content and reasoning_content. Only normal termination after finish_reason emits done. EOF without a terminal event is interruption. This endpoint does not claim OpenAI SSE compatibility. Pre-header errors are JSON; in-stream failures are separate error events. Shared sanitization may expose provider error bodies as upstream_error details.

429 responses include playground_rate_limited, limit_scope, retry_after_seconds, reset_at when available, and Retry-After. Instance UTC daily quotas persist; concurrency is single-process. configuration.md lists all defaults. Routing displays contain only actual execution metadata, never generated Jev explanations.

Playground JSON/SSE errors provide stage (request/routing/generation), Router request_id and available upstream_status/allowlisted upstream_code. Summaries retain stable classifications. Optional upstream_error contains body (sanitized JSON or plain text), truncated and an available upstream request_id distinct from the Router ID. Public Chat/Messages JSON/SSE exposes the same details through error.diagnostic.upstream_error. Unknown provider codes may remain in details without becoming Router classifications.

Jev failures retain the same details, use routing stage in Playground, and emit neither a successful route nor generation calls. Nested JSON strings and JSON fragments with explanatory prefixes/suffixes are decoded and recursively sanitized. Malformed structures are omitted from their start to avoid exposing request echoes with unknown boundaries. Authentication fields, API keys, passwords, cookies, structured request echoes and the current provider credential are masked. URL scheme matching is case-insensitive; userinfo, queries and fragments are removed. Details enter neither routing records nor browser storage. Internal SDK diagnostics and raw requests are not sources of error bodies. Inputs above 64 KiB omit the body and mark truncated; sanitized output above 16 KiB returns a truncated text fragment. If the complete input cannot be inspected safely, no partial original text is shown. HTML is displayed only as text. Missing upstream bodies and network/parsing errors retain generic errors. Read timeouts remain timeout.

## Decision endpoint

`decision.put` supports optional `path`, appended to `base_url`; omitted means `/v1/systemone`. For third-party Jev-compatible services, configure `base_url`, `path` and `model` according to their API documentation. This is a full replacement: omitting a previously configured path restores the default. Authentication remains Bearer via managed `api_key` or external `secret_ref`; request and Choice response schemas remain native Jev. Paths allow slash-separated alphanumeric, hyphen and underscore segments only, without query or fragment.

## Generation health

`models.list` items and `models.get.resource` include optional read-only `health`:
state (`unknown`, `healthy`, `isolated`), nullable success/failure/next-probe times,
and safe failure classification. Missing health plus `health_degraded` warns of
unavailable observation/storage, not an unknown healthy candidate. Runtime schemas
expand the shared `schemas/health.json`; configuration write schemas remain unchanged.

`models.test` permits disabled/isolated targets, sends a fixed paid request and
updates health without changing enabled/configuration version. Top-level `ok`
means the operation completed; `data.ok` is the probe result. `data.persisted=false`
means health storage is degraded. `health_probe_in_progress` (409/CLI 5) is retryable;
`health_unavailable` (503/CLI 6) prevents unsafe automatic admission.

Failed probes retain the existing `data.error` and add optional `data.diagnostic`:
stable `code` and `message`, available upstream HTTP status and allowlisted error
code, and sanitized `upstream_error` details under the same bounds as inference
errors. CLI discovery publishes these fields. The management operation ID identifies
the check; an upstream request ID, when available, belongs to the provider.
Check now renders these details as escaped text. They are response-only and never
stored in model health or browser storage. Older servers may omit the diagnostic.

Recognized `permission_denied_error` failures isolate immediately, as do existing
credential, billing and quota errors. An HTTP 403 alone, including the generic
`permission_error` type, does not establish a model-wide availability failure and
remains health-neutral. Content/request errors and client cancellation also remain
neutral. Isolation excludes Auto without disabling the model configuration;
complete explicit or probe success can restore health.

`route.inspect` returns `health_exclusions` for isolated auto candidates, including
in `no_candidates` error metadata. Exclusions are limited to 200 entries;
`health_exclusions_truncated=true` means further exclusions were omitted. Explicit inspection does not generate or recover.
The public Chat error can include these safe exclusions, never credential fingerprints.
Model lists remain enabled-model lists; explicitly selecting an isolated model is
allowed. The entire generation lifecycle shares one immutable credential snapshot
with its health identity and error redaction, across all supported entrypoints.


## Auto fallback

Enabled by default, Auto can make one additional selection and generation attempt after an eligible upstream failure, before any answer, reasoning, refusal or tool delta is forwarded. Failed model IDs are excluded from this request regardless of global isolation thresholds. A single remaining candidate skips model selection but may still require an effort decision; multiple remaining candidates return to Jev with a typed failure summary. Original input, configuration version and request ID are preserved. Explicit selection, decision failures, content/request errors, cancellation and downstream writes never trigger fallback.

Both attempts share a 180-second default total budget. Its internal cancellation cause is health-neutral; genuine independent generation-stage timeouts still count toward health. Cancellation is best effort and both attempts may incur charges. status.get exposes auto_fallback {enabled,max_retries,timeout_seconds}. records.list exposes optional attempts containing only safe execution metadata; old records remain readable.

Final errors retain their original protocol status and add diagnostic.attempts (at most two entries; combined diagnostics at most 32 KiB). fallback_exhausted means no eligible backup (HTTP 503 / CLI 6). Successful compatible responses contain only the final model and its reported usage. Detailed upstream bodies are sanitized and response-only, never persisted. Playground emits retry before replanning and route after each successful plan; one final done/error terminates the request. Inspect and health probes never execute fallback.

Response writes use the earlier of the request deadline and the stream idle deadline. Client cancellation interrupts blocked writes. Terminal timeout errors are best effort on writable connections and do not receive a fresh idle interval after the total budget expires. Playground uses the same write boundary, including when the Auto deadline is earlier than its own limit.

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

## Automatic task effort

Models declare supported effort once in `capabilities.reasoning`, for example
`[{"reasoning_effort":"low"},{"reasoning_effort":"high"}]`. Auto derives unique
levels in minimal, low, medium, high, xhigh, max order; entries without effort,
`none`, and entries with `enable_thinking:false` do not enable automatic effort.
Anthropic adapters derive only low/medium/high/max, retaining all stored metadata.
Model names and connection tests do not establish supported levels.
`models.get` and `models.list` expose read-only `automatic_effort_levels` using the
same derivation as planning and readiness; strip it and `health` from replacement
writes. No separate enablement field exists.

Upgrade: existing persisted `auto_effort` is ignored and no longer returned.
New writes containing it are rejected; declare support in capabilities.reasoning.
Previously successful writes still replay their matching unexpired idempotency
receipts, including legacy payloads; replay does not apply the configuration again.
Existing reasoning declarations now enable Auto effort without an extra opt-in.
Models lacking declarations receive no injected effort; historical records and
unrelated configuration are unchanged.

Auto asks independent model and task-effort Choice questions in one Jev call.
The effort question judges the task, not the selected model or its allowed
levels. Resolve to the highest allowed level no greater than the answer; when
none exists, use the lowest allowed level. An unconfigured selected model gets
no injected parameter. Requested answers must be valid even if an unconfigured
model is chosen. A sole model with multiple levels asks effort only; a sole
model with one level applies it directly, and an unconfigured sole model bypasses
Jev. Both questions share existing request budgets and one invocation count.

Auto owns effort: a positive caller `reasoning_effort` (`minimal` through `max`)
is accepted as an upper bound on the automatic choice (so clients such as Pi can
send their default thinking level). `reasoning_effort: none`, native Messages
`output_config.effort`, disabled thinking and fixed thinking budgets still fail
with HTTP 400 `invalid_request` before external calls. Use an explicit model for
those controls; explicit requests retain their existing validation and forwarding.
Enabled/adaptive thinking without a fixed budget may coexist when the adapter
supports it. Historical thinking is not a new control. Automatic effort adds no
thinking switch. Each fallback attempt starts from the original request and
applies its own decision to a separate copy.

`route.inspect` remains Chat-format-only and returns optional `effective_effort`,
the final outgoing parameter, not measured computational effort. For Chat targeting
Anthropic, explicit none becomes thinking.disabled and therefore omits
effective_effort; the original caller control is still forwarded through conversion. Native Messages
fields are rejected, not converted into equivalent inspection inputs. Native
Messages is verified through full request execution and upstream captures.
Public successful inference response metadata is unchanged.
Dashboard edits preserve the model effort configuration. Configuration belongs to CLI/Agents.

Playground route events expose optional `effective_effort` for the current attempt. The dashboard shows configured automatic effort levels and the actual outgoing effort read-only. Missing effort is shown as not set, without inferring provider defaults. Configuration remains CLI/Agent-managed; successful public inference response metadata is unchanged.

Effort Choice criteria retain ascending strength order in serialized requests and order-preserving JSON formatting: minimal, low, medium, high, xhigh, max. The wire format remains a JSON object; meanings are defined by descriptions rather than object ordering.

Routing records expose optional `effective_effort` on the record and each generation attempt. The record retains the latest generation attempt value, including when a subsequent routing attempt fails. A later generation with no effort clears the previous value. Historical and unset values display as an em dash; no provider default is inferred. Attempt diagnostics carry the same optional field. Existing JSON record storage requires no table migration.

For the official Aliyun HTTPS maas.aliyuncs.com System One endpoint
(/compatible-mode/v1/systemone) using decision-model-preview, a valid
input_tokens count with omitted output_tokens is complete usage. Output is
normalized to zero because this interface does not separately report output
usage. Explicit null, negative or malformed counts remain invalid; other
decision endpoints still require both counts.


## Local Laya decision backend

Use the existing `decision.put` fields with `base_url: http://laya:8090`,
`path: /v1/systemone`, `model: laya-multilingual` and
`secret_ref: env:DECISION_API_KEY`. Version checks, idempotent replay and credential
handling are unchanged. No Laya-specific management resource is introduced.

`status.get.healthy_models` counts enabled models with observed healthy status; it is omitted when health data is unavailable. Unknown and isolated models are not counted. Configuration readiness from `status.get` is not model liveness. Verify
`decision.get` readback and perform a Chat-format Auto `route.inspect` to exercise
the configured backend. Native Messages must be verified through `/v1/messages`;
inspection remains Chat-only. The legacy `jev_choice` reason means typed-decider
selection and does not identify which backend was called.

Laya returns choice answers for one or two independent questions. Input usage is
the sum of unpadded positions processed for evaluated questions; deterministic
singleton answers consume zero model positions. Non-generative output usage is
zero. The service refuses inputs that would lose instructions, descriptions or
state under its pinned encoder. Errors retain routing-stage diagnostics, HTTP
status and upstream code, including `input_too_large`, `overloaded` and
`model_unavailable`. These are errors, never successful default selections.

## Local decision backends

Decider and D3 expose the same `/v1/systemone` choice subset as Laya. Use the
existing versioned `decision.put` capability with the service alias and a dedicated
`env:DECISION_API_KEY` reference. One or two independent questions are accepted;
inputs that exceed the configured context fail explicitly. Readiness indicates
worker initialization, not routing quality. See the local decision service guide
for provisioning, resource and deployment boundaries.

Routing records may include `error_field` for rejected Chat fields. Only allowlisted protocol field names are retained; other names are represented as `unknown_field`. Request values and upstream error bodies are not stored in this field. Older records omit it.

Privacy routing configuration defaults to disabled. `privacy.get`/`privacy.put` manage enablement and `privacy.prompt.get`/`privacy.prompt.put` manage the classification prompt through the standard versioned Settings contract. Enabling requires an explicitly `local` decision service; location is administrator-declared rather than inferred from an address.

Each request is independently classified using its complete supported input. Sensitive and uncertain requests may use only declared local generation models; explicit cloud selection fails and Auto fallback remains local. Unsupported or oversized inputs and classification failures become uncertain. `route.inspect` performs its own classification and returns `privacy_outcome` and `privacy_decision_usage` when enabled. Records retain the existing request summary and can expose bounded privacy outcome, duration, restriction and failure metadata. Classification usage contributes once to the first attempt and the record total; an invoked adapter failure is incomplete, including a failure before network transmission. Explicit and single-candidate requests can therefore incur a decision invocation. Model classification is probabilistic and does not guarantee detection or continuity between requests.


### Privacy record queries

Use `records.list` with `{"privacy_only":true}` to retrieve only records with
privacy outcome, duration, restriction or failure metadata. Filtering happens
before pagination and counting, so `total`, offsets and cursors refer to the
same subset. Omit the flag or use `false` to retain the full routing history.
Historical privacy records remain queryable when privacy routing is disabled.
The dashboard shows Privacy prompt and Privacy records only when
`privacy.get.enabled` is true, and formats record times in the browser timezone.

## Failure capture

Terminal failures from authenticated Chat, Messages and Playground generation
may have a retained diagnostic capture. Successful requests discard captured
evidence, including earlier failed attempts when fallback succeeds.
`records.list` reports `failure_capture_available` while capture evidence
remains available.

`records.capture.list`, `records.capture.get` and `records.capture.delete`
require Settings Bearer authentication. List is independent of routing records.
Its optional `before` cursor uses the preceding response's `next_before`;
zero denotes the first page in input and the end in output. Get and delete
accept a Request ID. Get returns `not_found` for missing or expired captures.
Delete is retry-safe and does not alter configuration versions or ordinary
routing records. Capture HTTP responses use `Cache-Control: no-store`.

Capture evidence identifies downstream protocol and response status, plus
upstream exchanges by stage and attempt. SDK exchanges can indicate
`request_unavailable` or `response_unavailable` when evidence is missing.
A body projection marks omissions and truncation separately. SSE preserves
safe event order, the last complete frame projection and terminal evidence
even when earlier frames exceed the retention budget. Free text and
credentials are excluded from capture body projections.

Chat schema rejections may include a `chat_validation` object in the error
response and in failure capture evidence. It contains a bounded field path,
a validation rule and, where available, expected and actual JSON shapes.
Unknown field names are represented as `unknown_field`. The diagnostic does
not contain raw field values and survives request body truncation.

Failed inference capture detail can also include `original_requests`.
Decode each `bytes_base64` field to recover the exact received client bytes
or available outbound request bytes. Check the accompanying state before
replay. Outbound bodies carry stage and attempt; SDK-derived representations
without original bytes are unavailable. Authentication headers and raw
responses are excluded from these originals. Successful requests and
successful fallback leave no persisted originals.

The Router uses a separate owner-only key file beside SQLite
(`<database>.capture-key`). Keep it with the database when moving an instance
that needs to read existing encrypted captures. Capture expiry and deletion
remove the encrypted originals from normal retrieval.

## BigModel Chat thinking compatibility

For Chat requests targeting the official BigModel HTTPS Anthropic endpoint (`https://open.bigmodel.cn/api/anthropic/v1`), set `chat_unsigned_thinking: true` in `providers.put` to retain visible thinking and omit the signature when translating responses with tools. A model can override this policy using the same field in `models.put`. Preserve the field on replacements. When both fields are omitted, the existing GLM-5.3 and GLM-5.3 Flash compatibility remains active. This setting only applies to Chat conversion. Native Messages continues to preserve signatures. Validate a tool call and its tool-result continuation before enabling this policy for a new upstream.

## Tool continuation reuse

Auto recognizes an exact assistant tool turn followed immediately by all its results. Chat uses contiguous tool messages. Messages uses one user message containing only tool results. Result order may vary and results can indicate errors. Extra text, missing results or changed history requires ordinary selection. Tools can change between turns. For Chat assistant tool calls, absent, null and empty string content are equivalent. JSON argument objects ignore whitespace outside strings and key order. Number spelling, array order, text, reasoning and signatures remain bound to history. No new inference fields or headers are required. Explicit calls bypass reuse. Privacy classification still runs on each enabled request.

For Chat, a complete tool result followed immediately by exactly one `role:"user"` message is mixed input, whether that message carries a real new instruction or a mid-turn reminder or notification injected by the harness. Two or more trailing user messages after the tool result are classified as `new_input` instead (also `reuse.status` `not_applicable`, with reason `new_input`). The `mixed_input` request reports `reuse.status` `not_applicable` with reason `mixed_input` and `selection_call_saved:false`, and follows ordinary Auto selection rules rather than tool continuation reuse: with multiple eligible candidates it runs fresh selection inference (path `jev_choice`), while a single candidate or a case that needs no selection inference follows the existing direct path (for example path `single_candidate` with zero decision calls when no effort selection decision is required). Unlike a `miss/history_mismatch`, this lookup does not increment `status.get.reuse.misses`. Successful completion does not by itself guarantee continuation publication: if the response finishes with ordinary text and no tool calls, publication is `no_tool_calls` and no tool-continuation evidence is published; only output that satisfies publication conditions can make a later pure tool continuation reusable under the new evidence. Chat does not exempt trailing user messages by reminder text or prefixes because the request has no verifiable provenance for them, and ignoring a message that could contain a new instruction would merge a new task into the previous tool turn.

`route.inspect` checks Chat input with the current Inference scope without changing cache entries, LRU order or counters. It can incur decision cost. A hit reports age and remaining TTL in milliseconds. Routing records and attempts expose optional `reuse` with a bounded status, reason when applicable and `selection_call_saved`. Path `tool_continuation_reuse` identifies a hit. A fallback keeps the initial reuse result at request level, reports its own path and records `not_applicable/fallback` on the retry. Actual usage includes classification and fresh selection.

On successful Auto execution, `records.list` can return `reuse.publication` on the record and winning attempt. It describes the response available for the next turn, separately from the incoming lookup. On fallback the record retains its initial lookup. The failed attempt has no publication. Historical records, explicit requests and inspections may omit this field.

- `published` indicates accepted evidence. A subsequent lookup still checks history, expiry and eligibility. `ambiguous` indicates conflicting evidence.
- `no_tool_calls` indicates a non-tool finish. `invalid_tool_calls` indicates missing or invalid call data.
- `unsupported_input`, `unsupported_output` and `incomplete_output` distinguish rejected history, unsupported response structure and missing completion evidence.
- `output_limit`, `entry_limit`, `missing_target` and `stale` indicate exhausted reconstruction budget, oversized cache metadata, absent target identity and rejected cache writes after a clear, expiry or cache unavailability.

`status.get.reuse` reports process-local configuration, availability, entries including ambiguity markers, and cumulative counters. Divide hits by hits plus misses plus invalidations only for a positive denominator. Disabled, non-applicable, inspection and fallback lookups are excluded. Saved selections count only avoided multi-model decisions. A sole candidate can reuse effort without saving model selection.

Settings operation `reuse.clear` takes an empty object and returns `removed` and `generation`. It clears all local associations and rejects publication from older requests. It preserves counters and configuration. The catalog flags the side effect separately from versioned configuration writes. There is no SQL receipt or version precondition. Do not blindly retry an uncertain result as new associations could be lost.

### Query grouping for routing records

The default `records.list` response still pages individual Turns newest first. Use `{"group_by":"query"}` to page Queries by latest retained record. Each row is that Turn with a `query_id` and retained `turn_count`. Its timestamp, model and result describe the latest Turn. Pass `{"query_id":"..."}` separately to page the matching Turns in ascending record sequence. The two modes are mutually exclusive. Privacy filtering precedes grouping and totals. Use cursors only with the same filters and mode. Retention still applies per Turn.

The Router derives the Query ID from the first request ID. Only a uniquely linked, live Auto tool continuation inherits it. Cold, expired, ambiguous and legacy records stand alone. No inference header or input field is required.
