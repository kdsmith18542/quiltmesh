# P3m — Real Linux CUDA GPU-provider calibration (Qwen3 0.6B)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass for the real Linux CUDA execution-provider path on a consumer
NVIDIA GPU, with a sandbox deployment finding.** The stateful Qwen3 0.6B
ONNX stages ran with ONNX Runtime 1.22.0 CUDA execution on an RTX 3090 24 GB
host; all nine stage slices matched the S9 reference within the calibrated
tolerances and a four-step relay decode matched `[9707, 9, 2303, 9707]`.
The CUDA provider was slower than CPU on this tiny model, and the Linux
Landlock stage sandbox currently blocks CUDA device initialization unless
GPU device nodes are explicitly allowed (see below).

## Lab host and runtime

| Property | Value |
|---|---|
| OS | Ubuntu 24.04 container (Linux x86-64) |
| GPU | NVIDIA GeForce RTX 3090, 24 GB |
| Provider | ONNX Runtime 1.22.0 GPU package, `QM_STAGE_PROVIDER=cuda` |
| Runtime libs | NVIDIA CUDA 12.9 wheels (cuBLAS, cuDNN 9, cuFFT, cuRAND, cuRTL, cuSOLVER, cuSPARSE) installed into the container |
| Helper | `qm-stage-exec` Linux/cgo build from `daemon/cmd/qm-stage-exec` |
| Model workload | stateful Qwen3 0.6B export, `state_len=16`, `max_seq=32`, 9 stages, 3-token prompt `[9707, 198, 9]`, 4 decode steps |

Both providers were measured on the same instance using the same exported
files and reference JSONs.

## CUDA vs CPU direct stage calibration

`TestRealModelQwen3StatefulStageSlices`:

| Check | CUDA | CPU baseline |
|---|---|---|
| Prefill hidden vs S9 ref | min cosine **0.988558**, max abs Δ 163.4263 | min cosine 0.988480, max abs Δ 165.4199 |
| Per-layer KV cache vs S9 ref | 56 tensors, min cosine **0.999134**, max abs Δ 1.3451 | 56 tensors, min cosine 0.999133, max abs Δ 1.3276 |
| Top-15 logprob delta vs S9 ref | mean **0.0469**, max **0.1206** (limits 0.06 / 0.15) | mean 0.0463, max 0.1200 |
| Position/state layout | `cache_len=16 used_prefix=3 zero_tail_slots=13` | same |
| Stage timings | embed 1.45 s; layers 1.04–1.19 s (first layer warmup 1.19 s); head 1.04 s | embed 0.102 s; layers 0.441–0.583 s; head 0.781 s |
| Test runtime | **13.49 s** | 7.33 s |

CUDA stayed well inside the calibrated tolerances (hidden ≥0.985, KV ≥0.999,
top-15 mean ≤0.06 / max ≤0.15). Session/transfer overhead dominates these
small 4-layer stages on the RTX 3090, so CPU is faster for Qwen3 0.6B.

## Multi-step relay decode

`TestRealModelQwen3StatefulDecodeAcrossRelay`:

| Provider | Pipeline | Distinct donors | Tokens | Elapsed | Test runtime |
|---|---|---|---|---|---|
| CUDA | 9 stages × 4 steps | 9 | `[9707, 9, 2303, 9707]` | **10.364 s** | 14.63 s |
| CPU | 9 stages × 4 steps | 9 | `[9707, 9, 2303, 9707]` | 7.781 s | 10.84 s |

Both runs used the real thunked `qm-stage-exec` process over the loopback
relay path with per-stage receipts; CUDA matched the S9 reference exactly.

## Sandbox finding (Linux GPU donor prerequisite)

With the normal Linux `qm-stage-exec -sandbox` path:

- CUDA libraries under a non-system directory (`/opt/...`) failed closed with
  `runtime_unavailable` because the Landlock sandbox only allows system
  runtime trees plus the configured ONNX Runtime/model paths.
- After installing the CUDA wheels under `/usr/local/lib` (allowed system
  tree), the helper reached session creation but failed closed with
  `session_failed`; the sandbox permits no `/dev/nvidia*` device nodes (or
  GPU capability nodes).
- The same helper with the sandbox flags removed passed both CUDA tests. This
  is a provider-deployment gap for Linux GPU donors, not a model-graph error:
  the stage sandbox needs an explicit provider-gated allowlist for the GPU
  device nodes (and any required driver metadata) before governed Linux
  CUDA/TensorRT donors can run under the sandbox.
- Follow-up implemented: `qm-stage-exec -sandbox-gpu` now adds existing
  NVIDIA/DRI device nodes (with the Landlock ioctl-device right) only when
  `stageexec` was configured for an explicit accelerator provider
  (`cuda`/`tensorrt`/`openvino`); CPU helpers keep the device-free allowlist.
  It also allows only the narrow accelerator runtime metadata reads and
  AF_UNIX socket family needed by CUDA UVM, while AF_INET/AF_INET6/raw
  sockets and the rest of the escape-probe denials stay closed.

## Sandboxed CUDA revalidation

After the provider-gated sandbox changes, the same stateful Qwen3 0.6B
export was re-run through the real `qm-stage-exec -sandbox -sandbox-gpu`
path on a local Linux host with an NVIDIA GeForce GTX 1080 8 GB (driver
580.196.07, ONNX Runtime 1.22.0 CUDA 12.9 wheels):

| Check | Sandboxed CUDA result |
|---|---|
| Prefill hidden vs S9 ref | min cosine 0.988480, max abs Δ 165.4233 |
| Per-layer KV cache vs S9 ref | 56 tensors, min cosine 0.999133, max abs Δ 1.3276 |
| Top-15 logprob delta vs S9 ref | mean 0.0463, max 0.1200 |
| Stage timings | embed 0.432 s; layers 0.352–0.463 s; head 0.459 s |
| Stage-slices test runtime | 5.52 s |
| 4-step relay decode | exact `[9707, 9, 2303, 9707]`, 9 donors, elapsed 4.217 s (test 6.47 s) |
| Escape probes | still block secret/etc/parent-proc reads, writes, child exec, TCP connect/listen and raw AF_INET sockets; AF_UNIX-only GPU path passes |

## Limits / still open

- Only Qwen3 0.6B `state_len=16`; larger contexts/models and real DeepSeek-class
  MoE placement remain open.
- TensorRT was not measured (the TensorRT runtime package was not installed).
- CUDA is slower than CPU for this tiny model on the RTX 3090; do not assume
  accelerator speedups without per-stage profiling.
- Local sandboxed CUDA revalidation ran on a GTX 1080; multi-donor GPU-duty/VRAM
  caps and larger GPU stage workloads remain open.
