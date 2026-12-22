# PH1 — Draft-first start and progressive acquisition

Date: 21 Dec 2026. Gates: [05 Phase 1](../../05-roadmap-kill-gates.md#phase-1--compiler-and-progressive-run).

**Result: both gates pass.** First useful token at 18.8% of the full
download on CPU (gate ≤30%); the model ends up fully local, including
after a restart, without user action.

## Setup

- Real `qm-daemon` with a fresh state directory; Qwen3 8B Q4_K_M
  (5.03 GB) requested; the compiler picks Qwen3 0.6B Q8_0 (0.64 GB) as
  its draft. Size-only ratio 12.7%.
- Downloads over HTTPS from the project mirror (~400 Mbit/s).
- CPU-only `llama-server` b13559 unless stated.

## Draft-first time to first useful token

| Step | Time from download request |
|---|---|
| Draft local | 14.0 s |
| First token from the draft (reply labelled as the draft) | 19.2 s |
| Full model local | 121.0 s (full download 101.8 s) |

Ratio 19.2 / 101.8 = **18.8%**. It includes draft load and first-token
time, so it sits above the size-only 12.7%; on slower links download
time dominates and the ratio moves toward 12.7%.

Draft load to first token by backend, same files and machine (GTX 1080,
`-gpu`):

| Backend | Load + first token | Ratio |
|---|---|---|
| CPU | 4.1 s | 17.8% (18.8% in the timed run) |
| Vulkan (b13465) | 2.3 s | 16.0% |
| CUDA 12.4 (b12845) | 1.4 s | 15.1% |

Backend throughput on the same card is in [S6](S6.md).

## Progressive acquisition

- In the timed run, chat switched to the full model on its own once it
  was local, and the pending plan cleared.
- Restart: the daemon was stopped with the full download at 20.4% and
  started again with no download request. It resumed from the 5
  journaled tiles (11.0%; tiles still in flight were fetched again),
  finished, and the plan cleared.
- Found and fixed: scratch files of in-flight tiles (~0.5 GB) were left
  behind after a kill; they are now removed when a run restarts.

Code: `daemon/internal/api/progressive.go`; tests
`TestProgressiveDraftFirstLifecycle`, `TestProgressivePauseCancelAndResume`.
