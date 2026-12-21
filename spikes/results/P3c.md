# P3c — Qwen3 0.6B stateful ONNX KV-cache decode

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.3](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (real-model fixed-shape KV-cache state decode).** The Qwen3
0.6B ONNX stage exporter now emits stateful stage graphs with explicit
fixed-shape K/V-cache state inputs/outputs and an absolute-position state. A
prompt prefill followed by four greedy autoregressive decode steps ran across
nine distinct relay-only stage donors with per-stage receipts, and produced
the same four tokens as the S9 GGUF reference.

## State schema

Exporter flags: `--stateful --state-len 16 --max-seq 32` (same nine stage
slices: `embed`, seven 4-layer slices, `head`).

Each 4-layer stage now has:

| Binding | Kind | Shape | Meaning |
|---|---|---|---|
| `pos` | `hidden` | `[1]` i64 | absolute next-token position (zero on step 1) |
| `k_lN` / `v_lN` (per owned layer) | `kv` | `[1, 8, 16, 128]` f32 | fixed K/V cache slots |

- State total per 4-layer stage: **1,048,584 bytes** (well under the 32 MiB
  `MaxStageStateBytes` bound).
- `embed` and `head` remain stateless; the requester carries each layer
  stage's state bindings across `DecodeSteps`, zero-initializing them on step 1.
- Each layer graph computes `Range(pos, pos+S, 1)` positions, gathers the
  RoPE table rows at absolute positions, scatters new K/V rows into the fixed
  cache with `ScatterND` at `[batch, kv_head, position]`, adds a precomputed
  absolute-position causal mask `[max_seq, state_len]`, then runs GQA
  attention over the full fixed cache and the SwiGLU MLP.
- Stateful layer-stage ops add only standard allowlisted ops `Range`,
  `ScatterND` and `Squeeze` (no control flow/custom ops).

## Results

### Reference and direct stateful stages

S9 greedy generation from prompt `[9707, 198, 9]` by full causal recomputation
each step (Qwen3 0.6B Q8_0):

```
generated = [9707, 9, 2303, 9707]
```

`TestRealModelQwen3StatefulStageSlices` ran the stateful export through the
real `qm-stage-exec` helper for the prefill step:

| Check | Result |
|---|---|
| All 9 stage graphs validate and execute | pass — descriptor `states` validate; stage outputs include fixed K/V cache and position state |
| Prefill position state | pass — `pos_out = 3` after the 3-token prompt |
| Prefill hidden vs S9 reference | pass — min cosine **0.988480**, max abs Δ 165.42 |
| Prefill KV cache slots vs S9 reference | pass — 56 tensors (28 layers × K/V), min cosine **0.999133**, max abs Δ 1.33 |
| Prefill top-1 vs S9 reference | pass — both `9707` |
| Prefill top-15 logprob delta vs S9 reference | pass — mean **0.0463**, max **0.1200** |

Same calibrated F32-vs-Q8 reference tolerances as P3b (hidden ≥ 0.985, KV
≥ 0.999, logprob mean ≤ 0.06 / max ≤ 0.15).

### Stateful pipeline decode

`TestRealModelQwen3StatefulDecodeAcrossRelay` ran the full stateful request
with `DecodeSteps=4` over the encrypted TLS relay protocol with nine distinct
donor sessions (one per stage) and per-step receipts:

| Check | Result |
|---|---|
| Stage executions | pass — 9 stages × 4 steps = **36** stage executions |
| Distinct donors | pass — 9 distinct donor node IDs, one per stage across all steps |
| Per-stage receipts | pass — all 36 stage results carry lease + dual-signed receipt |
| `StepOutputs` | pass — `[[9707], [9], [2303], [9707]]`, matching S9 generation exactly |
| Final `OutputTokens` | pass — `[9707]` |
| End-to-end elapsed | **4.14 s** (loopback TLS relay, CPU ONNX Runtime 1.22.0) |

State transport is requester-driven: each step is a fresh lease/session per
stage, the previous step's K/V cache and position outputs are fed back as
state inputs on the next step, and the requester zero-initializes state on
step 1 and wipes in-memory state on return. No donor-side state storage or KV
migration occurs.

## How to reproduce

```bash
# 1. Stateful export (onnx + numpy in a venv; see infra/onnx/README.md)
python infra/onnx/export_qwen3.py --gguf Qwen3-0.6B-Q8_0.gguf \
  --out /tmp/qwen3-onnx-stateful --layers-per-stage 4 \
  --max-seq 32 --state-len 16 --stateful

# 2. S9 greedy-generation reference
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
/tmp/qm-onnx-llama-ref -model Qwen3-0.6B-Q8_0.gguf -tokens 9707,198,9 \
  -generate-steps 4 -generate-json /tmp/qwen3-gen-ref.json

# 3. Direct stateful stage validation
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/tmp/qwen3-onnx-stateful \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_REFERENCE_JSON=/tmp/qwen3-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-stage-exec -run TestRealModelQwen3StatefulStageSlices -v)

# 4. Stateful multi-step relay pipeline
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/tmp/qwen3-onnx-stateful \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/tmp/qwen3-gen-ref.json \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StatefulDecodeAcrossRelay -v)
```

(`/tmp/qwen3-ref.json` is the single-step `-seq-json` reference from P3b.)

## Limits / still open

- Qwen3 0.6B only; cache length 16, 3-token prompt, 4 greedy decode steps.
  Long-context/large-model state tolerance, chat-template multi-turn decode
  and cache-overflow behavior are not calibrated.
- Stateful decode was exercised over a loopback TLS relay; the cross-host
  evidence in P3b was non-stateful. Tracker route rotation across stateful
  decode steps is not yet exercised in a cross-host run.
- Position state uses the generic `hidden` state kind in the descriptor
  schema; a dedicated metadata/state-kind schema bump remains future work.
- OS sandbox confinement of `qm-stage-exec`, real GPU-provider execution,
  DeepSeek-class MoE real graphs/placement, multi-donor throughput under
  default volunteer caps and churn/resume gates remain open.
