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
