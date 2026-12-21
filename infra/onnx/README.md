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

Build the helper (`cgo`) and the reference oracle, then run the gated tests:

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

Both tests skip when their env vars are unset, so normal CI does not need a
model file or ONNX Runtime. See [spikes/results/P3b.md](../../spikes/results/P3b.md)
for measured tolerances and the cross-host relay run.
