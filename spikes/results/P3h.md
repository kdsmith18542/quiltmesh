# P3h — Larger-context stateful Qwen3 0.6B ONNX calibration (state_len 64)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (state_len=64, max_seq=64, 20-token prompt, 4-step decode).**
The stateful Qwen3 0.6B exporter was scaled 4× from the P3c cache/context
(16) to a fixed 64-slot KV cache with `context_max=64`. A 20-token prompt
crossed the old 16-token cache boundary. Prefill hidden/KV/logits matched the
S9 GGUF reference within calibrated tolerances, unwritten cache tail slots
stayed zero, and a four-step autonomous decode through nine distinct
relay-only stage donors produced the exact S9 reference tokens
`[9, 9707, 198, 9]`.

## Export shape

Exporter command:

```bash
python infra/onnx/export_qwen3.py --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /path/to/qwen3-onnx-stateful64 --layers-per-stage 4 \
  --stateful --state-len 64 --max-seq 64
```

| Property | Value |
|---|---|
| Stages | 9 (`embed`, seven 4-layer slices, `head`) |
| Output files | 18 files, 3,007,320,787 bytes total (F32 external weights) |
| Context / KV cache | `context_max=64`, `max_seq=64`, `state_len=64` |
| Per-layer-stage KV shapes | `k_in_lN`/`k_out_lN`/`v_in_lN`/`v_out_lN`: `[1, 8, 64, 128]` f32 (256 KiB each) |
| Per-layer-stage state bytes | 2,097,160 bytes (8 KV tensors + `pos` state, well under the 32 MiB `MaxStageStateBytes` bound) |
| Descriptor states | 9 bindings per layer stage (`pos` + 8 KV pairs) |
| Ops | Same strict allowlist as P3c (19 ops per layer stage, 1 embed, 6 head; no control flow/custom ops) |
| Export time | 15.65 s on the lab CPU host |

## Reference and direct stage calibration

Prompt (20 tokens):

```
[9707, 198, 9, 9707, 198, 9, 9707, 198, 9, 9707, 198, 9,
 9707, 198, 9, 9707, 198, 9, 9707, 198]
```

S9 GGUF reference (CPU Q8_0 activation path, full causal recomputation):

- Greedy generated tokens (4 steps): `[9, 9707, 198, 9]`
- Sequential reference for prefill hidden/KV/logits over the 20 tokens.

`TestRealModelQwen3StatefulStageSlices` ran all nine real `qm-stage-exec`
helpers with CPU ONNX Runtime 1.22.0 (single-threaded, Landlock + seccomp):

| Check | Result |
|---|---|
| Prefill position state | `pos_out = 20` (all 20 prompt tokens consumed) |
| KV cache layout | `cache_len=64`, `used_prefix=20`, `zero_tail_slots=44`, **0 non-zero values in unwritten tail slots** |
| Prefill hidden vs S9 ref | min cosine **0.988480**, max abs Δ 165.4199 (threshold ≥0.985) |
| Per-layer KV cache vs S9 ref | 56 tensors (28 layers × K/V), min cosine **0.999326**, max abs Δ 1.3531 (threshold ≥0.999) |
| Top-15 logprob delta vs S9 ref | mean **0.0340**, max **0.0909** (thresholds ≤0.06 / ≤0.15) |
| Stage timings | embed 22 ms; layer stages 312–339 ms each; head 782 ms |
| Direct-stage test runtime | **5.22 s** |

## Multi-step relay decode

`TestRealModelQwen3StatefulDecodeAcrossRelay` ran the stateful pipeline
through nine distinct relay-only stage donors with fixed-shape state
bindings carried across four requester-driven decode steps:

| Check | Result |
|---|---|
| Pipeline shape | 9 stages × 4 decode steps = 36 stage executions, **9 distinct donor IDs** |
| Context/state log | `context_max=64 state_len=64 prompt_tokens=20` |
| State carry | prefill occupies positions 0–19; decode steps feed positions **20, 21, 22** (past the old 16-token boundary) with per-stage checkpoints/receipts |
| Generated tokens | **`[9, 9707, 198, 9]`** — exact S9 reference match |
| Per-stage receipts | pass — all 36 stage results carry leases and dual-signed receipts |
| Elapsed | **5.955 s** end-to-end (loopback TLS relay, CPU ONNX Runtime) |
| Gated test runtime | **8.00 s** |

## Test hardening added during P3h

- `cmd/qm-stage-exec/real_model_stateful_test.go` now checks the fixed KV
  cache shape against the descriptor's `cache_len`, verifies every unwritten
  tail slot after prefill is exactly zero, and reports cache length, used
  prefix, zero-tail slots and per-layer-stage state bytes.
- `cmd/qm-daemon/real_model_stateful_test.go` logs `context_max`,
  `state_len` and prompt token length with the decode result and distinct
  donor count.

## How to reproduce

```bash
# 1. Export state_len=64 / max_seq=64 (needs onnx + numpy; weights stay outside git)
python infra/onnx/export_qwen3.py --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /path/to/qwen3-onnx-stateful64 --layers-per-stage 4 \
  --stateful --state-len 64 --max-seq 64

# 2. Build the reference oracle and stage helper
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)

# 3. Generate S9 prompt/prefill and 4-step references
TOKENS=9707,198,9,9707,198,9,9707,198,9,9707,198,9,9707,198,9,9707,198,9,9707,198
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens "$TOKENS" -seq-json /tmp/qwen3-ref-ctx64.json
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens "$TOKENS" -generate-steps 4 -generate-json /tmp/qwen3-gen-ref-ctx64.json

# 4. Direct stage calibration and multi-step relay decode
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful64 \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref-ctx64.json \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-stage-exec -run TestRealModelQwen3StatefulStageSlices -v)
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful64 \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/tmp/qwen3-gen-ref-ctx64.json \
  QM_REAL_MODEL_ONNX_TOKENS=$TOKENS \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StatefulDecodeAcrossRelay -v)
```

## Limits / still open

- Context/state length calibrated to **64** with a 20-token prompt and 4
  decode steps (positions through 22); a subsequent run filled a 128-slot
  cache at positions 0–127 ([P3i](P3i.md)), while long-context (1K+)
  calibration is still open.
- Decode-step validation checks generated token agreement against the S9
  full-recompute oracle; per-step hidden/KV numeric references during
  autoregressive decode beyond prefill are not captured.
- Qwen3 0.6B F32-dequantized Q8_0 source, CPU ONNX Runtime only, local
  loopback TLS relay with in-process stage donors; no governor caps, real
  GPU provider or large/DeepSeek-class model.
- Real-model established-donor spot-check overhead is covered by
  [P3g](P3g.md); target-audience ≥4-home-network diversity and real
  DeepSeek-class MoE placement remain open.
