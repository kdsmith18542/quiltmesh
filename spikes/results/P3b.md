# P3b — Real-model ONNX stage slices (Qwen3 0.6B)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: partial pass (real-model stage execution and tolerance calibration).**
Qwen3 0.6B Q8_0 was exported into nine signed-style ONNX pipeline stage slices
(embed, seven 4-layer slices, tied lm_head head) with external F32 weights and
strict allowlisted ops. The stages ran through the real `qm-stage-exec` CPU
ONNX Runtime helper, through nine distinct relay-only donors with per-stage
receipts, and with two stage donors on a second host over the project TLS
relay. Hidden/KV/logit outputs were compared with the S9 GGUF reference.

## Export shape

| Stage | Contents | Files |
|---|---|---|
| `embed` | `Gather` token embedding table | `embed.onnx`, `embed.weights.bin` |
| `layers-00-03` … `layers-24-27` (7) | RMSNorm, QK norm, NeoX RoPE, causal GQA attention, SwiGLU MLP; hidden in/out + 8 post-RoPE K/V outputs | 7 × (`*.onnx`, `*.weights.bin`) |
| `head` | output RMSNorm + tied `lm_head` logits | `head.onnx`, `head.weights.bin` |

- Dimensions: 28 layers, 1024 hidden, 16 Q heads / 8 KV heads, head_dim 128,
  FFN 3072, vocab 151936.
- Total exported files: 18 files, 3,010,438,110 bytes (weights are Q8_0
  dequantized to F32 external data; graph files are 280 B–558 KB).
- Ops per layer stage: `Add, Concat, Gather, MatMul, Mul, Neg, Reciprocal,
  ReduceMean, Reshape, Shape, Sigmoid, Slice, Softmax, Sqrt, Transpose,
  Unsqueeze` (all in `internal/pipeline.StandardOps`; opset 17, no control
  flow/subgraphs/custom ops).

## Results

| Check | Result |
|---|---|
| Strict graph/external-weight validation (`internal/onnx` + `stageexec`) | pass for all 9 stages |
| Real `qm-stage-exec` execution for all stages | pass — embed 21 ms, each 4-layer slice ~0.29–0.30 s, head ~0.70 s (CPU ONNX Runtime 1.22.0, single-threaded) |
| Final top-1 token on `[9707, 198, 9]` vs S9 reference | pass — both `9707` |
| Top-15 token set vs S9 reference | pass — all 15 tokens match; one near-tied pair (`9157`, `15216`) swaps order |
| Final hidden (`layers-24-27` output) vs S9 reference | pass within calibrated tolerance — min cosine **0.988480** across 3 positions, max abs Δ 165.42 (residual scale ≈ 200) |
| Per-layer post-RoPE K/V vs S9 reference | pass — 56 tensors (28 layers × K/V), min cosine **0.999133**, max abs Δ 1.33 |
| Top-15 logprob delta vs S9 reference | pass — mean **0.0463**, max **0.1200** |
| 9-donor relay pipeline (loopback TLS relay, 9 distinct donor sessions) | pass — 9 stages, per-stage receipts, token `9707`, **3.0 s** end-to-end |
| Cross-host relay pipeline (7 local donor sessions + 2 real `qm-daemon` stage donors on a second Linux host via the project TLS relay) | pass — 9 stages, 9 distinct donors, per-stage receipts, token `9707`, **8.77 s** end-to-end (re-run with measured stage CPU debits) |

Calibrated test gates in `TestRealModelQwen3OnnxStageSlices`: hidden cosine
≥ 0.985, KV cosine ≥ 0.999, top-1 equal, top-15 token set equal, top-15
logprob mean delta ≤ 0.06 and max ≤ 0.15. The difference from the S9 oracle
is expected: the exported stage weights are F32 dequantized Q8_0 while the
S9 reference uses Q8_0 activation quantization; split vs fused execution
uses the same ONNX stage arithmetic.

## Stage CPU duty finding fixed during this run

Real stage donors run in a separate `qm-stage-exec` process. The governed
stage path debited the request wall time directly against the CPU duty bucket
instead of measured process CPU time normalized across logical CPUs (the same
class of bug fixed for whole-model execution in P3a). Under a 10–25% duty
envelope repeated stage requests would over-debit by the machine core count.

Fixed in `internal/stageexec` + `qm-daemon`:

- `Stage.ExecuteStageTensorsMeasured` samples the persistent helper process
  CPU time before/after a request (`/proc/<pid>/stat` on Linux,
  `GetProcessTimes` on Windows), reporting the CPU delta alongside outputs.
- The stage donor debits `Governor.DebitInterval(resource, wall, actual)` with
  measured helper CPU divided by logical CPU count; when sampling is
  unavailable it falls back to one busy core (`wall / cores`). GPU duty
  remains busy wall time.
- Unit coverage: `TestStageHelperMeasuredCPUUsage` (fresh and warm helper).

## How to reproduce

See [infra/onnx/README.md](../../infra/onnx/README.md). In short:

```bash
# export with onnx+numpy in a venv
python infra/onnx/export_qwen3.py --gguf Qwen3-0.6B-Q8_0.gguf \
  --out /tmp/qwen3-onnx --layers-per-stage 4 --max-seq 256
# reference oracle
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
/tmp/qm-onnx-llama-ref -model Qwen3-0.6B-Q8_0.gguf -tokens 9707,198,9 \
  -seq-json /tmp/qwen3-ref.json
# gated real-model tests
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)
QM_REAL_MODEL_ONNX_DIR=/tmp/qwen3-onnx QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref.json \
QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
go test ./cmd/qm-stage-exec -run TestRealModelQwen3OnnxStageSlices -v
```

The cross-host run used `QM_REAL_MODEL_RELAY_URL`,
`QM_REAL_MODEL_MANIFEST_DIGEST` and `QM_REAL_MODEL_REMOTE_ROUTES_JSON` with
real `qm-daemon` stage donors configured from a temporary signed catalogue;
temporary donor state and files were removed after the run.

## Limits / still open

- **Autoregressive KV-cache state decode was not part of P3b.** The P3b
  graphs run the full token sequence with causal attention and expose
  per-layer K/V outputs. Fixed-shape KV-cache state inputs/outputs and
  stateful multi-step decode were subsequently validated for Qwen3 0.6B in
  [P3c](P3c.md).
- Single real model (Qwen3 0.6B) and one 3-token sequence for tolerance
  calibration; no long-context or batch calibration.
- F32 dequantized weights are larger than the Q8_0 source and stage slices are
  240–620 MB; volunteer 10% memory-cap placement and tensor-quantized ONNX
  graphs were not exercised.
- OS sandbox confinement of `qm-stage-exec`, real GPU-provider execution,
  DeepSeek-class MoE real graph/placement, multi-donor throughput under
  default 10% caps (≥4 home donors), churn/resume gates and real-model spot
  audit injection remain open.
- The temporary signed catalogue used for the cross-host run is not a
  published catalogue release; hosted signed catalogue publication remains
  open.
