# Bifrost proxy transport correction

This directory records the narrow correction applied to the sibling
`bifrost-core` source snapshot. The root Go module uses a relative `replace`,
so clean checkouts build without generating or modifying dependency files.
`upstream.json` pins the original module version, commit and checksums;
`proxy-context.patch` records every local source and test change. The snapshot
contains upstream production Go files, module files and the original license.
Upstream tests and documentation are omitted. Local regression tests are
included by the patch. Git whitespace checks exclude the exact upstream snapshot
and unified patch context; CI formats the five patched Go files separately and
verifies every snapshot byte against the recorded source plus patch.

Build from a Git checkout: module-only downloads omit nested modules. CLI
Release assets and container images are built from a full Git checkout.

The correction gives explicit HTTP CONNECT and SOCKS5 requests their own
context-aware connection acquisition. TCP, proxy negotiation and target TLS
share an absolute deadline bounded by the request, network timeout and a
30-second ceiling. HTTP CONNECT skips up to 10 informational responses before
a final 2xx response, sharing one cumulative 64 KiB header budget and the original
deadline. An unexpected 101 upgrade is rejected. Cancellation closes the socket.
TLS shutdown aborts the underlying connection before returning its concurrency slot, avoiding a blocked
`close_notify`. Proxy responses become a fixed connection error and never enter
upstream diagnostics. Existing protocol conversion and response parsing remain
unchanged.

Explicit proxy connections are closed after each response; they do not reuse a
connection pool. This adds connection/TLS overhead. Direct connections retain
the upstream pool and transport. Missing configured CA secrets still fail before
network access. Environment-derived proxies and WebSockets are outside this
correction and are not used by Router provider proxy configuration.

Reproduce the snapshot and run its focused regressions:

```sh
python3 scripts/verify-bifrost-snapshot.py
(cd third_party/bifrost-core && go test -race ./providers/utils -count=1)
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

To update, select an immutable upstream module version, regenerate the snapshot
and patch, and rerun the same transport and Router regressions. Remove the local
replacement only when an upstream version passes cancellation, socket release,
TLS and streaming checks. The newer version investigated during this work bounded
proxy handshakes at 30 seconds but did not propagate request cancellation into
connection acquisition, so a version bump alone was insufficient.
