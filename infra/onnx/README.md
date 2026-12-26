# ONNX stage export tooling

Development/spike tooling for producing real-model `format: "onnx"` pipeline
stage graphs for the Phase 3b executor. It is not part of the v1 app path and
model weights are never committed.

## Export Qwen3 0.6B from GGUF

`export_qwen3.py` reads a local Qwen3 GGUF (Q8_0 or F32), dequantizes weights
to F32 external-data files, and writes:

- `embed.onnx` + `embed.weights.bin` — token IDs `[1, seq]` i64 to hidden
  states `[1, seq, 1024]` f32;
- `layers-NN-MM.onnx` + `.weights.bin` — four-layer stage slices with
  RMSNorm, QK norm, NeoX RoPE (precomputed tables), causal GQA attention,
  SwiGLU MLP, hidden input/output and per-layer post-RoPE `k_lN`/`v_lN`
  outputs shaped `[1, 8, seq, 128]` f32;
- `head.onnx` + `.weights.bin` — final RMSNorm and tied lm_head logits
  `[1, seq, 151936]` f32;
- `descriptor.json` — pipeline descriptor (schema 0) with exact per-stage op
  lists, edges, tensor specs and file references;
- `files.json` — graph/weight sizes and SHA-256 digests;
- `model-info.json` — extracted model dimensions and export flags.

With `--stateful --state-len N`, each 4-layer stage also gets fixed-shape
KV-cache inputs/outputs (`k_in_lN`/`k_out_lN`, `v_in_lN`/`v_out_lN`, shape
`[1, 8, N, 128]` f32) and a `[1]` i64 absolute-position state (`pos_in` /
`pos_out`) wired as descriptor `states` bindings. The graph scatters new K/V
rows at the current positions (`ScatterND`), applies position-indexed RoPE
tables and a precomputed absolute causal mask, and advances the position by
the input sequence length. Use `--stateful --max-seq 32 --state-len 16` for
the initial Qwen3 0.6B stateful validation (P3c); the larger
`--stateful --max-seq 64 --state-len 64` calibration with a 20-token prompt
and 4 decode steps is recorded in
[spikes/results/P3h.md](../../spikes/results/P3h.md); the full 128-slot cache
calibration (`--stateful --max-seq 128 --state-len 128`, 125-token prompt + 4
decode steps) is recorded in
[spikes/results/P3i.md](../../spikes/results/P3i.md); the fully-filled
256-slot cache calibration (`--stateful --max-seq 256 --state-len 256`,
254-token prompt + 3 decode steps) is recorded in
[spikes/results/P3j.md](../../spikes/results/P3j.md); the 512-slot cache
calibration crossing the 256-token boundary (`--stateful --max-seq 512
--state-len 512`, 256-token prompt + 3 decode steps) is recorded in
[spikes/results/P3k.md](../../spikes/results/P3k.md); real Windows DirectML
provider calibration (GTX 1050 Ti) is in
[spikes/results/P3l.md](../../spikes/results/P3l.md); real Linux CUDA
provider calibration (RTX 3090) is in
[spikes/results/P3m.md](../../spikes/results/P3m.md); CUDA slices under the
governor's GPU/VRAM monitor (`TestRealGPUStagesUnderResourceMonitor` in
`internal/stageexec`) are in [spikes/results/P3p.md](../../spikes/results/P3p.md).
Gated real-model tests
accept `QM_STAGE_PROVIDER` (empty/`cpu`, `dml`, `cuda`, `tensorrt`,
`coreml`, `openvino`) to select the helper execution provider; missing
providers fail closed with `runtime_unavailable`.

Graphs use only standard `ai.onnx` ops from `internal/pipeline.StandardOps`
(opset 17), have no control flow/subgraphs/functions/custom ops, and keep
weights in external data files so each stage slice is verified separately by
`internal/stageexec`. Embedded small tables stay under the graph policy limits.

Requirements (Python 3.11+):

```bash
uv venv /tmp/qm-onnx-venv
uv pip install --python /tmp/qm-onnx-venv/bin/python onnx numpy
/tmp/qm-onnx-venv/bin/python infra/onnx/export_qwen3.py \
  --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /tmp/qwen3-onnx \
  --layers-per-stage 4 --max-seq 256
```

`--max-seq` sizes the precomputed RoPE and causal-mask tables (tokens beyond
it are not valid for that export). Keep exported weights outside the repo.

## Validate with the real executor

Build the helper (`cgo`) and the reference oracle, then run the gated tests with
ONNX Runtime 1.31 or newer:

```bash
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)

# Reference hidden/KV/final logits from the S9 GGUF forward (Q8_0 path).
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens 9707,198,9 -seq-json /tmp/qwen3-ref.json

# 9 stages through the separate qm-stage-exec helper + strict graph policy.
(cd daemon && \
  QM_REAL_MODEL_ONNX_DIR=/tmp/qwen3-onnx \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-stage-exec -run TestRealModelQwen3OnnxStageSlices -v)

# 9 distinct relay-only stage donors with per-stage receipts.
(cd daemon && \
  QM_REAL_MODEL_ONNX_DIR=/tmp/qwen3-onnx \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3PipelineAcrossRelay -v)
```

Stateful export validation (fixed-shape KV-cache decode):

```bash
python infra/onnx/export_qwen3.py --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /tmp/qwen3-onnx-stateful --layers-per-stage 4 \
  --max-seq 32 --state-len 16 --stateful
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens 9707,198,9 -generate-steps 4 -generate-json /tmp/qwen3-gen-ref.json
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/tmp/qwen3-onnx-stateful \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-stage-exec -run TestRealModelQwen3StatefulStageSlices -v)
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/tmp/qwen3-onnx-stateful \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/tmp/qwen3-gen-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StatefulDecodeAcrossRelay -v)
```

On Linux, `stageexec.Stage` automatically passes `-sandbox` and read-only
path flags to `qm-stage-exec`, so these real-model tests run through the
tighter Landlock + seccomp helper sandbox; escape-probe coverage lives in
`cmd/qm-stage-exec` (`TestStageSandboxEscapeProbes`) and
`spikes/results/P3d.md`.

All gated tests skip when their env vars are unset, so normal CI does not
need a model file or ONNX Runtime. See
[spikes/results/P3b.md](../../spikes/results/P3b.md),
[spikes/results/P3c.md](../../spikes/results/P3c.md),
[spikes/results/P3e.md](../../spikes/results/P3e.md),
[spikes/results/P3f.md](../../spikes/results/P3f.md),
[spikes/results/P3g.md](../../spikes/results/P3g.md),
[spikes/results/P3h.md](../../spikes/results/P3h.md),
[spikes/results/P3i.md](../../spikes/results/P3i.md),
[spikes/results/P3j.md](../../spikes/results/P3j.md),
[spikes/results/P3k.md](../../spikes/results/P3k.md) and
[spikes/results/P3l.md](../../spikes/results/P3l.md) and
[spikes/results/P3m.md](../../spikes/results/P3m.md) and
[spikes/results/P3n.md](../../spikes/results/P3n.md) for measured tolerances,
the cross-host relay run, stateful multi-step decode results (including the
64-slot, fully-filled 128-slot, fully-filled 256-slot and 512-slot
cross-256-boundary calibrations), real Windows DirectML GPU-provider
calibration, the multi-donor throughput/churn gate, the cross-host
garbage-stage spot-check injection gate and the established-donor
spot-check overhead measurement.
