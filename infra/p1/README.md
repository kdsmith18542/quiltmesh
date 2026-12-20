# Phase 1 kill-gate harness

`p1_gates.py` automates compiler/progressive-acquisition *behaviour*
(selection, quality ceiling, metadata-only summary, Model requests
submit/vote). Measurement gates (TPOT on 3 machines, SPEC §12 eval suite,
draft-first latency, progressive completion, adapter-update size) need real
hardware and the eval suite; they report `ok: null`.

```bash
python3 infra/p1/p1_gates.py --work /tmp/p1-gates
```
