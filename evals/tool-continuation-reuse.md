# Tool continuation reuse acceptance

The local [#39](https://github.com/zerone-agents/jev-model-router/issues/39) run used a Router based on `1e4b80c`, Go 1.27.0 and Apple M4 on macOS arm64. Synthetic HTTP services supplied deterministic model decisions, privacy classifications and tool calls. No paid models, production traffic or client transcripts were used.

## Decision traffic

Each cell below represents ten generations with two eligible models and two reasoning levels. Each fresh selector request asked both questions. The fixture counted inbound requests independently of Router telemetry. All six paths per row passed across JSON and SSE on Chat, native Messages and Messages translated to OpenAI.

| Reuse | Privacy | Model and effort calls | Classifier calls | Total |
| --- | --- | ---: | ---: | ---: |
| Off | Off | 10 | 0 | 10 |
| On | Off | 1 | 0 | 1 |
| Off | On | 10 | 10 | 20 |
| On | On | 1 | 10 | 11 |

Separate local client checks used Zerone Agent SDK 4.2.9 OpenAI and Anthropic providers, OpenAI Node 7.82.1 and Anthropic TypeScript SDK 0.52.0. Each of the four clients completed a ten-turn JSON loop and a ten-turn streaming loop with one selection and nine hits. The harness replayed standard assistant calls and successful tool results. This measures the SDK provider boundary, excluding full agent orchestration, history compaction and external tools.

## History cost and loopback latency

Nominal K uses 1,024 units of four ASCII bytes each. These are synthetic size labels without provider tokenization. The table shows median fingerprint plus lookup time over five benchmark runs and median latency in milliseconds over 20 measured requests after two warmups. Each latency series started with a successful streamed tool call, then replayed one continuation. The 512K HTTP history used two messages to respect the per-message limit. First byte includes the Router and loopback transport.

| Size | HTTP bytes | Miss ms | Hit ms | Hit allocated MiB/op | First byte off / on ms | Complete off / on ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 32K | 131320 | 0.257 | 0.258 | 0.76 | 17.03 / 7.80 | 17.60 / 8.33 |
| 128K | 524536 | 0.989 | 0.995 | 3.01 | 57.59 / 27.95 | 58.47 / 28.81 |
| 256K | 1048824 | 1.874 | 1.873 | 6.01 | 111.25 / 54.69 | 112.42 / 55.79 |
| 512K | 2097429 | 3.710 | 3.760 | 12.01 | 219.91 / 111.26 | 221.65 / 113.08 |

The combined benchmark process used 7.44 s user CPU, 0.62 s system CPU and 39.3 MiB peak RSS. This includes the runtime, transient history allocations and churn tests. The retained heap delta after GC was about 10.9 MiB at 10,922 slots with a configured limit of 100,000 and maximum retained string bytes per slot. The default 10,000-slot cache took a median 374 ns per replacement under sequential churn. Local timing differences include selection input preparation. They cannot predict provider latency, task quality, hit rate or monetary savings in production.

## Reproduce the deterministic checks

```sh
go test -race ./internal/reuse ./internal/routing -count=1
go test ./tests/e2e -run 'ToolLoopTraffic|Reuse|ConflictingPublications|TerminalPublication' -count=1 -v
go test ./internal/reuse -run TestChurnBound -bench . -benchmem -benchtime=100ms -count=5 -v
```

The repository tests use native Go HTTP fixtures. The external SDK runs and first-byte measurements were separate local checks.
