# P3l — Real Windows DirectML GPU-provider calibration (Qwen3 0.6B)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (real Windows DirectML execution on a consumer NVIDIA GPU).**
The stateful Qwen3 0.6B ONNX stage pipeline ran through the real
`qm-stage-exec` helper on a Windows 10 Pro host with an NVIDIA GeForce GTX
1050 Ti 4 GB using the ONNX Runtime 1.22.0 DirectML execution provider. All
nine stage slices matched the S9 reference within the calibrated tolerances,
and a four-step relay decode matched `[9707, 9, 2303, 9707]`. On this small
model the DirectML provider was **slower** than CPU (stage and pipeline
measurements below), while the missing CUDA provider failed closed rather
than silently falling back to CPU.

## Lab host and runtime

| Property | Value |
|---|---|
| OS | Windows 10 Pro, x64 |
| CPU / RAM | 4 logical CPUs / 16 GiB |
| GPU | NVIDIA GeForce GTX 1050 Ti, 4 GB |
| NVIDIA driver | 581.80 |
| ONNX Runtime | 1.22.0 DirectML Windows package + Microsoft.AI.DirectML 1.15.4 runtime |
| Helper | `qm-stage-exec.exe` cross-built for Windows with Go/cgo; provider policy `dml` supplied via `QM_STAGE_PROVIDER=dml` |
| Model workload | stateful Qwen3 0.6B export, `state_len=16`, 9 stages, 3-token prompt `[9707, 198, 9]`, 4 decode steps |

The Windows helper receives an explicit provider request; unknown providers
are rejected and a missing accelerator provider returns `runtime_unavailable`
with no silent CPU fallback. The CPU path on the same host was measured as a
baseline using the same DirectML ONNX Runtime DLL with provider `cpu`.

**Packaging finding:** the inbox `DirectML.dll` on the Windows 10 host
(version 10.0.18362.1350) caused the DirectML helper process to terminate
when initializing a session (observed as helper protocol failure); placing
the matching Microsoft.AI.DirectML 1.15.4 `DirectML.dll` alongside the
helper and ONNX Runtime DLL made DirectML work. This is a deployment
prerequisite for Windows DirectML providers, not a model-graph change.

## Direct stage calibration

`TestRealModelQwen3StatefulStageSlices` on the Windows host:

| Check | DirectML (`dml`) | CPU baseline (`cpu`) |
|---|---|---|
| Prefill hidden vs S9 ref | min cosine **0.988481**, max abs Δ 165.4053 | min cosine 0.988480, max abs Δ 165.4199 |
| Per-layer KV cache vs S9 ref | 56 tensors, min cosine **0.999133**, max abs Δ 1.3276 | min cosine 0.999133, max abs Δ 1.3276 |
| Top-15 logprob delta vs S9 ref | mean **0.0463**, max **0.1200** | mean 0.0463, max 0.1200 |
| Position/state layout | `cache_len=16 used_prefix=3 zero_tail_slots=13` | same |
| Stage timings | embed 1.005 s; layers 0.650–0.666 s (first layer 1.527 s warmup); head 1.211 s | embed 0.064 s; layers 0.479–0.483 s; head 0.920 s |
| Test runtime | **15.43 s** | 12.23 s |

Both providers stayed inside the calibrated tolerances (hidden ≥0.985,
KV ≥0.999, top-15 mean ≤0.06 / max ≤0.15). DirectML adds graph/session and
GPU transfer overhead that dominates these tiny 4-layer stages on a GTX
1050 Ti, so CPU is faster for Qwen3 0.6B direct stages on this host.

## Multi-step relay decode

`TestRealModelQwen3StatefulDecodeAcrossRelay` on the Windows host:

| Provider | Pipeline | Distinct donors | Tokens | Elapsed | Test runtime |
|---|---|---|---|---|---|
| DirectML `dml` | 9 stages × 4 steps | 9 | `[9707, 9, 2303, 9707]` | **10.831 s** | 18.65 s |
| CPU `cpu` | 9 stages × 4 steps | 9 | `[9707, 9, 2303, 9707]` | **6.034 s** | 13.73 s |

Both runs used the real thunked `qm-stage-exec.exe` process and real
relay-only donor sessions with per-stage receipts. DirectML matched the S9
reference exactly; CPU was ~1.8× faster at this tiny model/context on the
GTX 1050 Ti.

## Test coverage and reproduction

- Added optional `QM_STAGE_PROVIDER` plumbing to all real-model gated tests
  (stage-exec and daemon packages), and log the active provider in the
  stateful calibration/decode results.
- Verified Windows helper build and real Windows execution. Repro outline:

```powershell
# Build qm-stage-exec.exe and test binaries with cgo + mingw-w64 on the build host:
#   CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc \
#     go build -o qm-stage-exec.exe ./cmd/qm-stage-exec
#   ... go test -c -o qm-stage-exec.test.exe ./cmd/qm-stage-exec
#   ... go test -c -o qm-daemon.test.exe ./cmd/qm-daemon
# Copy the stateful export, qwen3-ref.json/qwen3-gen-ref.json,
# onnxruntime.dll, onnxruntime_providers_shared.dll and matching DirectML.dll
# to the Windows host.

$env:QM_REAL_MODEL_STATEFUL_ONNX_DIR='C:\path\model'
$env:QM_REAL_MODEL_REFERENCE_JSON='C:\path\qwen3-ref.json'
$env:QM_REAL_MODEL_STATEFUL_GENERATION_JSON='C:\path\qwen3-gen-ref.json'
$env:QM_STAGE_EXECUTOR='C:\path\qm-stage-exec.exe'
$env:QUILTMESH_TEST_ONNXRUNTIME='C:\path\onnxruntime.dll'
$env:QM_STAGE_PROVIDER='dml'   # or 'cpu' for baseline
.\qm-stage-exec.test.exe '-test.run=TestRealModelQwen3StatefulStageSlices' '-test.v=true'
.\qm-daemon.test.exe '-test.run=TestRealModelQwen3StatefulDecodeAcrossRelay' '-test.v=true'
```

## Limits / still open

- DirectML measured only; CUDA/TensorRT, CoreML and OpenVINO still need
  real-hardware measurements (CUDA/TensorRT require matching CUDA/cuDNN
  runtime; CoreML requires Mac hardware).
- The GPU run exercised the helper provider path in gated in-process donor
  tests, not a governed `qm-daemon` GPU-donation pipeline with GPU duty/VRAM
  caps and leases enforced under the 10% volunteer envelope.
- Only Qwen3 0.6B `state_len=16`; larger/longer GPU runs and real
  DeepSeek-class MoE placement remain open.
- DirectML was slower than CPU on this small model/GPU; do not assume
  accelerator speedups without per-stage profiling.
