# Context calibration evidence collector

This opt-in command collects successful input usage for synthetic text. It makes
real paid calls with explicit model selection and never writes configuration.
Tests use local mock upstreams; CI makes no live calls.

Read [the activation gates](../../docs/context-calibration.md) first. Use the CLI
to verify model enablement, context window, provider endpoint/protocol and privacy
configuration. Explicit selection bypasses model choice; privacy classification
can still run when enabled. Create a private binding JSON file using the
`context_calibration.binding` schema. Recheck that binding after the run.

Provide `JEV_ROUTER_INFERENCE_TOKEN` through a secure local environment, then run:

```sh
go run ./evals/contextcalibration \
  --url https://router.example \
  --model configured-model-id \
  --binding /private/path/binding.json \
  --context-limit 256000 \
  --out docs/validation/context-calibration-run \
  --allow-paid
```

The output directory must be new. Artifact files use mode 0600. Keep this raw
run directory ignored; publish only reviewed synthetic usage summaries without
credentials, production conversations or request identifiers.

Before calling the model, the manifest fixes the grammar, calibration and holdout
seed partitions, sizing algorithm, simulated reserves and factor-selection rule.
It collects 16 calibration prompts across English, Chinese, code and mixed text,
then freezes the smallest factor covering all verified calibration input counts.
The factor cannot be below 10000 or above 40000 basis points. Missing calibration
usage or an unsupported factor stops the run without activation evidence.

After freezing, it generates 64 independent holdout prompts from reserved seeds.
Their sizes are derived only from calibration usage to approach the context
window. Every class has eight fitting-intent and eight overflow-intent cases.
The generator is synthetic; seed separation is not a natural-language benchmark
or evidence for distributions outside this grammar. A new experiment needs new
holdout seeds as well as a new directory; this command currently defines only
this current preregistered experiment (`synthetic_text_v2`, calibration seeds 2000–2015,
holdout seeds 20000–20063). Version 1 was aborted after a collector schema defect;
its observations are excluded from version 2.

Live calls request 32 output tokens. Successful `stop` or `length` completions
with present, positive integer `prompt_tokens` establish input counts. A length
termination measures processed input, not task quality. No retries or redirects
are allowed. Up to four requests run concurrently within each partition. Every
materialized request is locally schema-validated before the partition starts;
UTF-8-safe text blocks preserve the entire synthetic input within field limits. The collector records failed samples without interpreting provider
errors as counts; authentication errors stop collection. Each call has a
300-second timeout and a 1 MiB response limit.

Evaluation combines measured input with the preregistered simulated reserve:
8192 for fitting-intent cases and 40000 for overflow-intent cases. Classification
uses observed counts, not the intended label. Near-limit fitting requires a total
of at least 90% of the configured window. Actual ordinary screening calculations
come from the production planner. Report denominators, missing measurements and
all activation gates. `sole_candidate_fallback_simulations` reports the cases
where the heuristic fallback would retain the candidate; these are not actual
Auto calls. `live_auto_fallback_calls` is zero for this explicit-only experiment.

A passing report is a prerequisite, not an automatic activation. Recheck the live
binding and configuration version, deploy the implementation, then use an
explicit versioned Settings write and readback. A failing report leaves the
model uncalibrated.

## Dynamic replay protocol v1

Run `go run ./evals/contextcalibration replay` without credentials. Seed PCG(40,1)
independently per regime for 10000 matched Queries, with one to four Turns each.
Reserve the final half of the drift sequence for the changed distribution. Use
fixed 256000 windows with 8000 output reserve, 80% long inputs and two text/tool
profiles. Replay both full visibility and selected-only visibility. In the latter
a base-screened request reaches this target every tenth Query via explicit
selection, otherwise only when it fits under the base policy and the deterministic
selector chooses the target. Keep feedback off confirmed failures. A Query votes
once via nearest-rank P95. Before each block of 20 Queries, fit each candidate
to the preceding 200 visible Queries per scope. Start at 30 samples for upward
and 60 for downward. EWMA uses alpha 0.15 oldest to newest. Compare base, mean,
EWMA, nearest-rank P90 and P95 with fixed 5% downward uplift and ceiling bps.
Compare L3 alone with L3/L2/L1 pooling, permitting only upward inheritance.
These are counterfactual proposals. Score every proposal before production
validation gates to expose unsafe ones. Report the gated engine separately.
A Query counts at most once per failure class. MAPE averages within Query
before averaging across Queries. Error rates are fractions. An empty class has
no rate. Prioritize zero observed false admissions, fewer false exclusions,
lower MAPE, faster activation and lower runtime cost, in that order. This
simulation cannot authorize a production factor or replace sealed acceptance.

### Boundary follow-up v2

The first selected-only replay produced no activations in all eight regimes.
Every oversized synthetic request lost numeric usage. Preserve that control
with the original 8000-token reserve. In the follow-up, use only explicit
reserves from prior successful measurements in the same training window.
Freeze the largest accepted reserve before validation. Assign even SHA-256
first bytes to an overflow simulation at limit + 1 when that reserve is
reachable and measured input is at least 80% of the limit. Otherwise keep
the natural boundary. Count at most one boundary class per Query and retain
all natural failures. Report simulation counts separately. No measurement
can expand its own validation reserve range. No model request is sent.

### Reserve diversity sensitivity check

Keep all prior trials. Add a matched selected-only gated run per regime with
the reserve alternating across Queries between 8000 and 64000 (every fifth
Query uses 64000). Recompute reachability under the changed reserve. Compare
against a base control with exactly the same reserves. No target labels or
seed changes are permitted. Report adjusted count, simulated evidence and
false admissions separately from the fixed-reserve results.

### Drift follow-up

An upward factor remained active after the synthetic ratio fell from 1.20 to
0.85. Underestimation alarms alone missed the change. Test the existing
requirement to retain only reliable incumbents by suspending an upward factor
when at least 16 of 20 distinct recent Queries show overestimation beyond
20% and higher absolute error than base. Revalidate before reactivation.
Keep the original split and compare to the unmodified base. These are
development results, never blind acceptance.

## Dynamic batch collection

Use an isolated Router with dynamic learning and privacy calls disabled and
a verified, pinned explicit model. Confirm there are no additional billed
services, retries or fixed charges. Check target configuration via Settings
before and after each batch. Reserve a per-model ceiling out of the approved
total, using one currency for all allocations. Rates are conservative integer
microcurrency units per million tokens including the highest applicable tier.
The ceiling is in microcurrency units, cumulative for the entire run directory.
Use the same binding digest, rates, target and output directory on resume.

```sh
go run ./evals/contextcalibration batch --url http://127.0.0.1:18763 \
  --model example --protocol chat --binding verified-revision-digest \
  --context-limit 256000 --max-output 8192 --batch 1 \
  --out docs/validation/example --input-rate 1000000 --output-rate 3000000
```

Default mode pins a synthetic manifest and checks the selected batch with
no network requests. For paid execution supply the inference environment
variable above, an authorized `--ceiling` and `--allow-paid`. Use `messages`
for native Messages. Advance explicitly from batch 1 through 5. Supply the
frozen policy digest using `--freeze` before batch 5. Collect sequentially,
reserve the full input window plus 32 output tokens before every call and
stop on any uncertain result. A pending checkpoint without a verified result
requires reconciliation with the supplier. Do not remove it to force retries.
Never treat incomplete batches as passing. Raw fixture metadata is local.

An explicitly authorized unmetered subscription can use `--subscription`
instead of metered pricing and ceiling fields. It still requires
`--allow-paid` for network calls, an explicit target and the inference token.
The [partial Step 5 run](evidence/step5-sample.md) used explicit requests
with privacy off and dynamic learning absent. Keep its 89 verified Queries
separate from the earlier Step 3.7 results. After batch 3,
pin sizes for the validation and blind priority tools leaves from development
measurements only. Use median tokens per byte per class, target a measured
input around limit minus half the preregistered maximum reserve, and assign
alternating low/high reserve scenarios. Keep seeds, family membership,
partitions and all non-priority fixtures unchanged. Report insufficient
boundary evidence without replacing observations. A failed preflight or
unavailable supplier stops expansion until reconciled.

### Freeze and verify

After batch 4, run `go run ./evals/contextcalibration freeze DIR`. The command
does not read blind results. It binds the development and validation observations,
candidate ranking and per-leaf choices to a digest. Use that digest with
`--freeze` in batch 5. Afterward run `go run ./evals/contextcalibration accept DIR`
once. Review the local numeric file and use `go run ./evals/contextcalibration
reproduce FILE` for offline verification. The command never installs factors.

Score priority cases using 32 reserved output tokens for even IDs and the
verified maximum for odd IDs. All real calls retain the small 32-token cap.
Each synthetic Query has one Turn. Order validation alternatives by verified
false admissions, false exclusions and MAPE. Use stable order for ties.
Only the preregistered P95 rule may take over, and only if it matches or
beats the leader and independently passes the validation gates. Otherwise
the comparison remains at base. Report paired controls on identical
measurements. Wilson intervals use the corresponding overflow, fit or
all-Query denominator. Null means the rate cannot be estimated.

Collection defaults to one request at a time. Subscription jobs can opt
into bounded waves with `--workers` (1 to 4). The entire in-flight wave
must reconcile before the next begins. Metered jobs remain sequential.
