# Context estimate calibration

Auto capacity screening can correct heuristic input estimates using a factor
validated for one configured model. It does not measure model intelligence or
cost. The first acceptance target is Step 3.7 Flash; routing logic contains no
provider or model name exceptions. Tracked by [Issue #40](https://github.com/zerone-agents/jev-model-router/issues/40).

## Configure through the CLI

1. Discover `models.put`, `models.get`, `providers.get` and `route.inspect` on the
   running instance. Read the model, provider and configuration version.
2. Obtain accepted evidence as described below. Prepare a model replacement,
   preserving existing fields and stripping read-only health/effort metadata.
   Add the following object with the actual binding and accepted factor:

   ```json
   {
     "context_calibration": {
       "factor_bps": 12500,
       "binding": {
         "provider_id": "example",
         "upstream_name": "example-model",
         "endpoint": "https://provider.example/v1",
         "protocol": "openai",
         "estimator_version": "semantic_bytes_v1",
         "coverage": "text_only"
       }
     }
   }
   ```

   The factor above is illustrative, not a recommendation. `12500` means 1.25x
   input. The endpoint is the provider API prefix without trailing slashes.
3. Write the complete model with `jev-router call models.put --json model.json --expected-version VERSION --idempotency-key UNIQUE_KEY`, using the instance
   configuration or `--url`. Read it back with `models.get`.
4. Run `route.inspect` using a representative complete Chat request. Check both
   excluded and admitted entries in `capacity_checks`, then validate inference.
   Native Messages uses `native_messages_bytes_v1` and must have independently
   accepted evidence for that estimator; Chat inspection does not simulate it.

Omitted calibration survives unrelated model edits. `null` removes it. Target
identity changes invalidate it atomically; explicit stale evidence is rejected.
A stored retired estimator version stays readable and inactive until a fresh
Settings write supplies current evidence. See the [machine contract](../contracts/README.md#context-calibration).

## Evidence and activation gates

Register synthetic calibration and independent holdout seed partitions, content
grammar and sizing rules before collecting usage. Materialize near-window prompt
lengths using only calibration counts, before reading holdout outcomes. Include English, Chinese, code and mixed text. Only complete successful
responses with present, positive integer input usage establish a reference count;
generic upstream errors or missing usage establish none. Keep credentials and
raw local run artifacts outside Git. The opt-in [collector](../evals/contextcalibration/README.md)
implements the first synthetic experiment using the production estimator and planner.

Choose and freeze the factor from calibration data alone. Holdout is acceptance,
not tuning: use at least 30 verified near-limit fitting cases and 30 verified
overflow cases. Trusted input usage plus a preregistered simulated output reserve
can establish overflow without sending knowingly oversized generation requests.
Report independent prompt counts if multiple scenarios reuse a measured input.

Activation requires all of the following:

- Input underestimation: at most 5% of verified independent holdout inputs.
- Ordinary admission of verified overflow: zero cases.
- False exclusion of verified fitting cases: at most 10%.
- Required sample counts are met; publish counts with all denominators.

A failed gate or insufficient evidence leaves calibration inactive. Revisions
must use calibration data and a fresh holdout. Activation is an explicit versioned
Settings write after the feature is deployed; accepted behavior ships directly.

## Boundaries and regression coverage

Only text input is covered, including text blocks and code/JSON pasted as text.
Images, tool definitions, calls/results anywhere in history, tool choice,
structured output and unclassified content bypass the factor for the whole
request. Inspection identifies skipped categories. Native cache and opaque
thinking are also outside the first evidence scope.

Exact counts and explicit model selection are unchanged. Integer arithmetic
rounds scaled input upward and saturates on overflow; output reserve is added
once afterward. A synthetic fixture with 248088 base total is excluded from a
256000 window after correction while a larger candidate remains eligible.
A trusted 260000 input count excludes a 256000 candidate before decision,
including when it is the only candidate or other candidates overflow heuristically.

Largest-window heuristic fallback remains possible when all candidates exceed
estimated capacity. Report such calls and their outcomes separately; the factor
is not a hard capacity guarantee. Generation always receives the complete input.

## Recorded acceptance

The [2026-11-30 Step 3.7 Flash experiment](../evals/contextcalibration/2026-11-30-step-3.7-flash.md)
completed 16 calibration and 64 holdout measurements. The 1.00x frozen factor
failed the false-exclusion gate (24/32); no production factor was enabled.
