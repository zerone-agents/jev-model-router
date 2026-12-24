# Context estimate calibration

Auto capacity screening can correct heuristic input estimates using a factor
validated for one configured model. It does not measure model intelligence or
cost. The first acceptance target is Step 3.7 Flash; routing logic contains no
provider or model name exceptions. Tracked by [Issue #40](https://github.com/zerone-agents/jev-model-router/issues/40).

## Automatic learning

Learning is on by default. Read runtime health and the effective policy with
Settings credentials. Substitute the configured ID and current version.

```sh
jev-router schema calibration.get
printf '%s' '{}' | jev-router call status.get --json -
printf '%s' '{"limit":20}' | jev-router call calibration.list --json -
printf '%s' '{"model_id":"example"}' | jev-router call calibration.get --json -
```

The shared planner checks trusted exact counts first. Otherwise it can apply
one validated dynamic factor, a matching manual text factor or the base
estimate, in that order. Never multiply factors together. Explicit targets
remain unscreened. The estimate in their generation record is feedback only.
The Dashboard shows each estimator separately and expanded Turns show each
attempt's estimated, adjusted and measured input.

Chat and native Messages have independent bindings. Tools anywhere in history
select the tools profile. Media, structured responses, unclassified input and
opaque signatures exclude the request. Only known complete inputs of at least
1024 estimated tokens qualify. Bucket boundaries are 8192, 65536 and 131072.
Output reserve is separate. Successful input usage includes disjoint cache
reads and writes once. Missing, partial and conflicting usage cannot train.

Each node keeps up to 200 independent Queries for 30 days. Each contributes
one nearest-rank P95 of actual-to-estimated Turn ratios. Unlinked requests
count separately. More than 1024 Turns invalidate a Query. Model and profile
proposals still need fresh validation at the destination bucket. The bucket
alone may relax admission against any incumbent, manual or base reference.
Use P95 across Queries and a single 5% safety uplift for reductions. Ignore
changes below 2%. Closed challengers require 20 new Queries to renew.

Ordinary validation needs 30 learning and 20 new validation Queries, with
10 fits and 10 overflows near the window. Relaxation needs 60 learning and
at least 40 validation Queries, including 30 fits and 30 overflows from
distinct Queries. Consequently the latter needs at least 60 validation
Queries. Boundary occupancy is 90 to 110 percent. A deterministic subset of
measured inputs above 80 percent can simulate a just-over-limit reserve
only within a previously observed explicit successful reserve. The service
requires lower mean absolute percentage error than base, at most 5 percent
underestimation, zero verified false admissions and at most 10 percent false
exclusions among fits. Missing evidence leaves the existing source in use.
Three consecutive severe underestimates, more than three low estimates in
20 Queries, two confirmed overflows or sustained excessive overestimation
can suspend an active policy. A newly admitted confirmed overflow fences it
immediately. Forced fallback does not count against that admission decision.

The local SQLite worker drains a 1024-entry queue every five seconds. Check
drop and degradation flags before interpreting coverage. Learning has a
64 MiB encoded budget, independent of record retention. The worker removes
expired evidence and evicts old evidence with dependent authorizations.
A changed target starts fresh. Credential, proxy and description edits retain
committed evidence. Capacity changes require revalidation. Unclean shutdown
invalidates pending validation and suspends relaxing policies.

To clear one bucket across both protocols, obtain authorization and use a
fresh key for this operation. Reuse the identical key and input on retry.

```sh
printf '%s' '{"model_id":"example","profile":"tools","length_bucket":"extra_long"}' |
  jev-router call calibration.reset --json - --expected-version "$VERSION" --idempotency-key "$KEY"
```

Omit the bucket to reset a profile or both selectors to reset the model.
Read back the detail and verify the reset scope. Manual configuration stays
intact. Real feedback may arrive before the next read.

## Configure manual calibration through the CLI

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

Only text input is covered by manual calibration, including text blocks and code/JSON pasted as text.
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
