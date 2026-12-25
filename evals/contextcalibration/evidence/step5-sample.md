# Step 5 partial calibration run

The operator ended collection during development and accepted the existing
sample size for integration testing. There were 89 verified Chat Completions
responses from the existing Step Plan subscription (16 pilot, 48 compatibility,
25 priority tool cases). Calls were explicit, synthetic, with at most 32 output
tokens each. No deployment settings changed. The last wave had three outstanding
requests at cancellation. Usage and charges for those are unknown. Do not retry.

[Numeric observations](step5-sample.json) omit credentials, origins, request IDs
and text. IDs follow the batch fixture generator. The verified subset used
22,624,579 input and 1,294 output tokens. Subscription billing was not independently
audited. One Turn represents one synthetic Query. Error is absolute base input
error divided by actual input. P95 uses nearest rank.

| Partition | Queries | MAPE | P95 error | Low estimates |
| --- | ---: | ---: | ---: | ---: |
| Pilot | 16 | 21.25% | 36.75% | 0 |
| Compatibility | 48 | 21.09% | 36.73% | 0 |
| Long tools | 25 | 22.18% | 36.73% | 0 |
| All verified | 89 | 21.43% | 36.73% | 0 |

No validation or blind partition was opened. There is no measured improvement,
activation or live Auto admission result. No factor was promoted or seeded.
The earlier Step 3.7 Flash static experiment used different targets and splits.
The mock protocol checks and [synthetic replay](dynamic-replay.md) are separate.
