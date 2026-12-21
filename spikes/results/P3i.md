# P3i — Full 128-slot stateful Qwen3 0.6B ONNX calibration

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (state_len=128, 125-token prompt, 4 decode steps filling all
128 cache slots).** The stateful Qwen3 0.6B exporter was scaled to a fixed
128-slot KV cache. A 125-token prompt plus four decode steps consumed
positions 0–127 — **every slot in the fixed cache** — and matched the S9 full
recompute reference tokens `[9, 9707, 198, 9]` over nine real stage helpers
and nine distinct relay-only stage donors. Prefill hidden/KV/top-15 logits
matched within tolerance and the three unwritten prefill tail slots were
verified zero.

## Export shape

```bash
python infra/onnx/export_qwen3.py --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /path/to/qwen3-onnx-stateful128 --layers-per-stage 4 \
  --stateful --state-len 128 --max-seq 128
```

| Property | Value |
|---|---|
| Stages | 9 (`embed`, seven 4-layer slices, `head`) |
| Output files | 18 files, 3,008,123,743 bytes total (F32 external weights) |
| Context / KV cache | `context_max=128`, `max_seq=128`, `state_len=128` |
| Per-layer-stage KV shapes | `k_in_lN`/`k_out_lN`/`v_in_lN`/`v_out_lN`: `[1, 8, 128, 128]` f32 (512 KiB each) |
| Per-layer-stage state bytes | 4,194,312 bytes (8 KV tensors + `pos`; under 32 MiB `MaxStageStateBytes`) |
| Descriptor states | 9 bindings per layer stage (`pos` + 8 KV pairs) |
| Ops | Same strict allowlist as P3c/P3h (no control flow/custom ops) |
| Export time | 16.64 s on the lab CPU host |

## Reference and prompt

Prompt: 125 tokens constructed from the repeating sequence
`[9707, 198, 9, 9707, 198, 9, …, 9707, 198]`, so prefill occupies cache slots
0–124. Four greedy decode steps feed positions **125, 126 and 127** and
produce four tokens while consuming the remaining cache slots.

S9 GGUF reference (CPU Q8_0 activation path, full causal recomputation each
step):

- Greedy generated tokens (4 steps): `[9, 9707, 198, 9]`
- Reference generation recomputed sequences of lengths 125, 126, 127 and 128
  (322.99 s); prefill `-seq-json` reference over 125 tokens took 81.83 s.
- Reference top tokens at the prefill position: id 9 (logprob -0.0695),
  id 9707 (-2.8448), id 32313 (-6.7605).

## Direct stage calibration

`TestRealModelQwen3StatefulStageSlices` ran all nine real `qm-stage-exec`
helpers with CPU ONNX Runtime 1.22.0 (single-threaded, Landlock + seccomp):

| Check | Result |
|---|---|
| Prefill position state | `pos_out = 125` (all 125 prompt tokens consumed) |
| KV cache layout | `cache_len=128`, `used_prefix=125`, `zero_tail_slots=3`, **0 non-zero values in unwritten tail slots** |
| Prefill hidden vs S9 ref | min cosine **0.988480**, max abs Δ 165.4199 (threshold ≥0.985) |
| Per-layer KV cache vs S9 ref | 56 tensors (28 layers × K/V), min cosine **0.999243**, max abs Δ 1.9318 (threshold ≥0.999) |
| Top-15 logprob delta vs S9 ref | mean **0.0292**, max **0.0707** (thresholds ≤0.06 / ≤0.15) |
| Stage timings | embed 24 ms; layer stages 467–508 ms each; head 1.346 s |
| Direct-stage test runtime | **8.80 s** |

## Multi-step relay decode

`TestRealModelQwen3StatefulDecodeAcrossRelay` ran the 128-slot pipeline
through nine distinct relay-only stage donors across four requester-driven
decode steps:

| Check | Result |
|---|---|
| Pipeline shape | 9 stages × 4 decode steps = 36 stage executions, **9 distinct donor IDs** |
| Context/state log | `context_max=128 state_len=128 prompt_tokens=125` |
| Cache occupancy | prefill 125 tokens (positions 0–124) + decode positions **125, 126, 127** = **128/128 slots filled** |
| Generated tokens | **`[9, 9707, 198, 9]`** — exact S9 reference match |
| Per-stage receipts | pass — all 36 stage results carry leases and dual-signed receipts |
| Elapsed | **8.946 s** end-to-end (loopback TLS relay, CPU ONNX Runtime) |
| Gated test runtime | **11.11 s** |

The first 128-slot relay attempt exposed a test-harness mismatch: the
in-process stage donor used `sharednode.DefaultLeaseTTLMs` (2 s) instead of
the production protocol lease (90 s). With the 125-token prompt, the `head`
stage output logits are `[1, 125, 151936]` f32 (75,968,000 bytes, ~72.4 MiB)
sent in <=1 MiB chunks, so the 2 s test lease expired mid-output. The test
donor now sets the production-equivalent `LeaseTTLMs: 90_000`, matching the
daemon's `sharedProtocolLeaseMs`; the relay decode then passed.

## How to reproduce

```bash
# 1. Export state_len=128 / max_seq=128 (weights stay outside git)
python infra/onnx/export_qwen3.py --gguf /path/to/Qwen3-0.6B-Q8_0.gguf \
  --out /path/to/qwen3-onnx-stateful128 --layers-per-stage 4 \
  --stateful --state-len 128 --max-seq 128

# 2. Build oracle and helper
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)

# 3. Build the 125-token prompt (repeat of 9707,198,9 truncated to 125)
TOKENS=$(python3 -c "print(','.join(map(str, ([9707,198,9]*42)[:125])))")
# ...or explicitly: 41 repetitions of "9707,198,9" followed by "9707,198"
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens "$TOKENS" -seq-json /tmp/qwen3-ref-ctx128.json
/tmp/qm-onnx-llama-ref -model /path/to/Qwen3-0.6B-Q8_0.gguf \
  -tokens "$TOKENS" -generate-steps 4 -generate-json /tmp/qwen3-gen-ref-ctx128.json

# 4. Direct stage calibration and multi-step relay decode
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful128 \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref-ctx128.json \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-stage-exec -run TestRealModelQwen3StatefulStageSlices -v)
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful128 \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/tmp/qwen3-gen-ref-ctx128.json \
  QM_REAL_MODEL_ONNX_TOKENS=$TOKENS \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StatefulDecodeAcrossRelay -v)
```

## Limits / still open

- Calibrated to 128 slots, 125-token prompt and 4 decode steps; a subsequent
  run filled a 256-slot cache ([P3j](P3j.md)), while longer context (1K+),
  larger models and real DeepSeek-class MoE remain open.
- Decode-step validation checks generated token agreement against the S9
  full-recompute oracle; per-step hidden/KV numeric references during
  autoregressive decode beyond prefill are not captured.
- Qwen3 0.6B only, CPU ONNX Runtime single-threaded, local loopback TLS relay
  with in-process stage donors; no governor caps, real GPU provider or
  target-audience ≥4 distinct home networks.
- Stage spot-check overhead and cross-host injection are covered by
  [P3g](P3g.md) and [P3f](P3f.md); throughput/churn by [P3e](P3e.md).
