# Phase 2 kill-gate harness

`p2_gates.py` maps the software-doable 05 Phase 2 / 03 Kill-gate red-team
layers onto existing daemon tests and emits one JSON report. Hardware and
usability gates report `ok: null`.

## Automated (lab) red-team layers

| Report name | 03 layer | Package |
|---|---|---|
| executor_caps | compromised executor: caps hold, fail-closed leases | `internal/governor` |
| daemon_sandbox | compromised daemon/GUI cannot raise caps | `internal/governor` (lower-only UI) |
| malicious_model | fuzzed GGUF headers rejected | `internal/gguf` |
| web_page | page cannot reach llama-server/daemon API | `internal/infer` (private socket) |
| mode_boundary | Local has no Shared listener/announce | `cmd/qm-daemon` |
| shared_caps | bursts, preemption, eviction in declared bounds | `internal/governor` |

S5 sandbox escape/cap results are in `spikes/results/S5.md` (Linux,
Windows, macOS). S6 browser/llama-server lock-down is in `spikes/results/S6.md`.

## Not automated

- Foreground degradation <5% + zero VRAM-pressure on a mid-range Windows
  gaming PC, a budget Windows laptop and a MacBook
- Plain-language usability ≥4 of 5 (Local vs Shared, how to leave, donor
  readability)

## Run

```bash
python3 infra/p2/p2_gates.py --work /tmp/p2-gates
python3 infra/p2/p2_gates.py --only 'malicious|web'
```
