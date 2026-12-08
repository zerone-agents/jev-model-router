# Decision backends

This package owns typed decision requests and the Jev-compatible System One
adapter used by hosted Jev and local Laya services. It normalizes errors, model
version and usage while retaining backend-specific limits.

Native `choice` answers are validated and mapped to eligible model IDs. The
balanced template expresses routing preferences; the adapter constructs the
protocol and the independent model/effort questions. It does not request
free-form explanations.

`BuildState` projects conversation context for decisions without modifying the
generation request. It prioritizes the current query, its continuation and the
preceding question-and-answer group; older history uses remaining space. See
[decision context](../../docs/architecture.md#decision-context) for allocation,
truncation, tool-record boundaries and prompt interpretation.

The local Python service validates exact Laya input limits with inference.
The Router's serialized-byte heuristic is not an exact tokenizer count, and
confidence thresholds are not shared across uncalibrated backends.
