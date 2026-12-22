# P3p — GPU stage slices under the governor's GPU/VRAM monitor

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md#3b--pipeline-across-donors),
[11 §4](../../11-resource-governor-design.md),
[09 §10](../../09-shared-inference-routing.md#10-evidence-to-collect).
Related: [P3m CUDA calibration](P3m.md).

**Result: pass.** Real Qwen3 0.6B layer slices ran on the CUDA execution
provider inside the Linux stage sandbox, each execution registered with a
governor whose resource monitor sampled the real GPU. The GPU pipeline
matched an all-CPU run, measured GPU busy time was charged to the GPU duty
cap, and lowering the VRAM cap killed a running slice helper.

## Setup

| Property | Value |
|---|---|
| GPU | NVIDIA GeForce GTX 1080 8 GB, driver 580.196.07 |
| Runtime | ONNX Runtime 1.22.0 GPU (C API), system CUDA 12.4 runtime/cuBLAS/cuFFT/cuRAND, cuDNN 9 |
| Helper | `qm-stage-exec -sandbox -sandbox-gpu` (Linux, cgo) |
| Model | Qwen3 0.6B Q8_0 GGUF exported by [export_qwen3.py](../../infra/onnx/export_qwen3.py) (stateless, `--max-seq 64`, 4 layers per slice) |
| Placement | embed and head on CPU; seven 4-layer slices on CUDA |
| Envelope | defaults with Shared mode and GPU on: VRAM cap 1 GiB, held to 10% of VRAM (819 MiB) |
| Test | `TestRealGPUStagesUnderResourceMonitor` (`internal/stageexec`, opt-in) |

Each slice execution gets its own lease (renewed every 400 ms, as in the
donor session); the monitor samples `nvidia-smi` every 200 ms.

## Results

| Check | Result |
|---|---|
| GPU vs CPU final hidden state | cosine 1.000000 |
| Next token after `[9707, 198, 9]` | 9707 on both |
| Per-process attribution while slices ran | yes |
| Largest tracked VRAM (one slice helper) | 642 MiB of the 819 MiB cap |
| GPU busy time charged to the duty cap | 58 ms (prompt of 3 tokens) |
| Kills under the default cap | none |
| VRAM cap lowered to 32 MiB, slice re-run in a loop | helper killed (`vram_exceeded`); the execution failed |

Slice wall times were 0.46–0.84 s on GPU and 0.43–0.65 s on CPU. Each run
started fresh helpers, so process start and weight loading dominate; this
says nothing about GPU speed.

## Findings

- A 4-layer f32 slice of Qwen3 0.6B plus its CUDA context uses about 640 MiB,
  close to the 819 MiB a default volunteer may give on an 8 GB card. The
  10% VRAM cap, not the model, sets slice size on consumer GPUs; f16 or
  quantized slices are needed for larger models.
- The monitor charges sampled utilisation, so very short executions are
  charged coarsely. The donor session also charges wall time per execution,
  so a slice is never under-charged.

## Limits

- One GPU and one host; no multi-donor GPU run.
- Embed and head (about 600 MiB of f32 weights each) were kept on CPU
  because each alone approaches the default VRAM cap.
