# Synthetic replay development results

Two deterministic runs of the README replay protocol produced identical JSONL.
The eight regimes contain 10000 matched Query IDs each. Counts below compare
the fixed base policy to the gated learning engine in the selected-only
variable-reserve sensitivity check. Admission counts include cold start.
No paid measurements or live deployment evidence are included.

| Regime | Adjusted Queries | Base false admissions | Gated false admissions | Base false exclusions | Gated false exclusions |
| --- | ---: | ---: | ---: | ---: | ---: |
| accurate | 0 | 0 | 0 | 0 | 0 |
| high | 7360 | 2706 | 255 | 0 | 4 |
| low | 0 | 0 | 0 | 3753 | 3753 |
| variable | 0 | 2337 | 2337 | 446 | 446 |
| drift | 3466 | 1378 | 255 | 1405 | 1443 |
| profile | 3694 | 1605 | 153 | 907 | 909 |
| length | 7545 | 2096 | 137 | 0 | 1 |
| outliers | 0 | 131 | 131 | 0 | 0 |

The fixed-reserve selected-only control never activated. When all successful
requests fit with the same reserve, no larger proven reserve was available
to create a simulated overflow. Variable reserves allowed some upward
activations. The low-ratio workload still lacked sufficient near-limit
evidence. After drift, the original upward policy increased false exclusions
from 1405 to 2708. The sustained-overestimation check reduced that count to
1443. This still exceeds baseline and does not meet the release targets.
Do not promote a supplier policy from synthetic replay alone.
