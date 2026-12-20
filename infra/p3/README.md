# Phase 3 kill-gate harness

`p3_gates.py` maps the software-doable 05 Phase 3a/3b gates onto existing
daemon tests and emits one JSON report. Gates that need real donors, human
testers or day-30 retention report `ok: null` — they are never claimed as
passed from a laptop run.

## Automated (lab) gates

| Report name | 05 gate | Package |
|---|---|---|
| queue_fairness | 3a queue fairness + per-identity rate limits | `internal/sharednode` |
| spot_audits | 3a/3b spot audits catch garbage/wrong-model | `internal/sharedrequester` |
| spot_audits_unit | spot runtime compare/void | `internal/audit` |
| donor_privacy | 3a donor learns no IP / canary sweep | `internal/sharedrun` (P4/P5 class) |
| mode_boundary | 3a private/Local never silent-fallback | `internal/transfer` |
| canary_leak_donor | 3a canary audits catch a leaking donor | `cmd/qm-daemon` |

Cross-host evidence for donor unlinkability and padding lives in
`spikes/results/P4.md` and `spikes/results/P5.md`.

## Not automated

- 3a first-token / sustained rate with ≥20 donors in one region
- 3a trust-label usability (≥4 of 5 non-technical users)
- 3b pipeline throughput across ≥4 home donors
- 3b mid-generation kill resume <10s (cross-host)
- 3b donor retention ≥20% at day 30
- 3b Sybil cost > extractable value
- 3b DeepSeek-class MoE warm pipeline (stretch)

## Run

```bash
python3 infra/p3/p3_gates.py --work /tmp/p3-gates
# or a subset:
python3 infra/p3/p3_gates.py --only 'spot|queue'
```
