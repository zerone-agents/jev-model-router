# Bifrost dependency corrections

This directory records the narrow corrections applied to the sibling
`bifrost-core` source snapshot. The root Go module uses a relative `replace`,
so clean checkouts build without generating or modifying dependency files.
`upstream.json` pins the original module version, commit and checksums;
`proxy-context.patch` records every local source and test change. The snapshot
contains upstream production Go files, module files and the original license.
Upstream tests and documentation are omitted. Local regression tests are
included by the patch. Git whitespace checks exclude the exact upstream snapshot
and unified patch context; CI formats the patched Go files separately and
verifies every snapshot byte against the recorded source plus patch.

Build from a Git checkout: module-only downloads omit nested modules. CLI
Release assets and container images are built from a full Git checkout.

Tool function parameters retain the root JSON Schema dialect (`$schema`)
during decoding, deep copy and serialization. This preserves MCP tool
definitions through OpenAI and Anthropic preflight and generation.

The correction gives explicit HTTP CONNECT and SOCKS5 requests their own
context-aware connection acquisition. TCP, proxy negotiation and target TLS
share an absolute deadline bounded by the request, network timeout and a
30-second ceiling. HTTP CONNECT skips up to 10 informational responses before
a final 2xx response, sharing one cumulative 64 KiB header budget and the original
deadline. An unexpected 101 upgrade is rejected. Cancellation closes the socket.
TLS shutdown aborts the underlying connection before returning its concurrency slot, avoiding a blocked
`close_notify`. Proxy responses become a fixed connection error and never enter
upstream diagnostics.

Explicit proxy connections are closed after each response; they do not reuse a
connection pool. This adds connection/TLS overhead. Direct connections retain
the upstream pool and transport. Missing configured CA secrets still fail before
network access. Environment-derived proxies and WebSockets are outside this
correction and are not used by Router provider proxy configuration.

The Chat metadata correction retains message-level `extra_content` through
OpenAI request conversion and JSON response decoding, including assistant
messages whose only populated assistant field is metadata. Streaming also
forwards metadata-only deltas with absent or empty content. As with the
upstream tool-call and stream-delta fields, this metadata remains opaque JSON;
the Router owns its narrower public field validation. The dependency does not
interpret, combine, or rewrite signature values.

Tool-call decoding also retains whether the upstream supplied an `index`,
separately from its numeric value. The internal presence flag is never serialized
and does not change the existing wire schema. Router can therefore distinguish
omitted indexes from explicit zero when assembling streaming tool calls. The
dependency retains the existing null-as-zero behavior while marking null as
supplied; it does not infer call identities or move signatures between calls.

Reproduce the snapshot and run its focused regressions:

```sh
python3 scripts/verify-bifrost-snapshot.py
(cd third_party/bifrost-core && go test -race ./providers/utils ./providers/openai -count=1)
```

Dependency acceptance used loopback mocks: 24 cancellation/timeout cases,
8 JSON/SSE success controls and 22 TLS, rejection, trickle, streaming and
concurrency controls, all passing under the race detector. A separate completed
TLS handshake with deterministic write backpressure reproduced delayed closure
before the correction and passed afterward. CONNECT regressions cover mixed
informational responses, cumulative header and response-count limits, early
tunnel bytes, and cancellation after interim responses. Router protocol, state
and Agent workflow regressions also passed. These checks do not prove production proxy
availability or Google API connectivity. An isolated Compose acceptance also
verified Router through the pinned Mihomo image and a local fake outbound node,
including JSON/SSE and direct-provider availability during proxy outage.

Chat metadata regressions exercise conversion roundtrips, the real JSON
response decoder, and the real SSE reader using an in-memory HTTP transport.
They cover metadata-only messages and deltas, preservation of unknown nested
metadata and large JSON integers, and absence of invented metadata on ordinary
messages. These mock checks establish preservation, not upstream signature
authenticity or cross-model replay compatibility.

Tool-index regressions cover both JSON decoders, explicit zero and nonzero
indexes, omitted indexes, reused decode targets, invalid numeric values, and
actual SSE decoding of parallel calls and argument/signature fragments. They
verify that internal presence metadata survives parsing without leaking onto
the wire or altering opaque metadata.

To update, select an immutable upstream module version, regenerate the snapshot
and patch, and rerun the same transport and Router regressions. Remove the local
replacement only when an upstream version passes cancellation, socket release,
TLS and streaming checks. The newer version investigated during this work bounded
proxy handshakes at 30 seconds but did not propagate request cancellation into
connection acquisition, so a version bump alone was insufficient.
