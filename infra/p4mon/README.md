# Phase 4 monetization / farming gate harness

`p4mon_gates.py` (named p4mon so it does not collide with the cross-host
`infra/p4` privacy harness) automates the Sybil/farming primitives: blind
tokens, portable-issuer replay/daily-cap/diversity limits, ledger
decay/dedupe/voiding. Business gates (premium unit economics, live ad-boost
farms, charter audit, boost-off free path) report `ok: null`.

```bash
python3 infra/p4mon/p4mon_gates.py --work /tmp/p4-gates
```

Cross-host privacy evidence (P4) lives in `spikes/results/P4.md` and
`infra/p4/`.
