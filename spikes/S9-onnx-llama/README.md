# S9 — Real GGUF forward vs llama.cpp

Status: **partial pass (20 Dec 2026).** A single-token Qwen3 (0.6B, Q8_0)
forward through all 28 blocks — RMSNorm, GQA QKV with per-head QK-norm,
pos-0 RoPE (identity), single-token attention (= V), SwiGLU MLP, tied
lm_head — **matches llama-server’s first token** on prompt `Hello`
(token 9707).

## Result

| Check | Result |
|---|---|
| Top-1 next token vs llama-server | **pass**: both `1479` (`ED`) |
| 28-layer single-token forward | pass: blk.0…blk.27, dim 1024, 16/8 GQA, head_dim 128 |
| Top-15 overlap with llama top-15 | 5/15 (33%) |
| Mean \|Δ logprob\| on llama’s top-15 | 0.41 |
| Max \|Δ logprob\| | 1.26 (top token −5.03 llama vs −3.85 ours) |

Our top-5: `1479, 477, 21806, 64418, 198` — llama’s top-5:
`1479, 198, 9, 477, 271`. Top-1 is stable; the tail reorders.

## What is implemented

`daemon/cmd/qm-onnx-llama-ref`:
- GGUF parse + Q8_0 dequant (block = f16 scale + 32×i8)
- ggml layout (`dim0` contiguous; weights `[n_in, n_out]`)
- Full single-token block stack (28 layers)
- Top-k log-softmax and a side-by-side compare against
  llama-server `completion_probabilities.top_logprobs`

## How to run

```bash
# llama-server (S6 CPU build)
export LD_LIBRARY_PATH=spikes/S6-lockdown/work/bin-cpu
spikes/S6-lockdown/work/bin-cpu/llama-server \
  -m spikes/S2-https/work/qwen06.gguf --port 18080 -c 512 -np 1 &

curl -sS localhost:18080/completion -H 'Content-Type: application/json' \
  -d '{"prompt":"Hello","n_predict":1,"temperature":0,"top_k":0,"n_probs":15}' \
  | python3 -c 'import json,sys; d=json.load(sys.stdin); json.dump({"top_logprobs":d["completion_probabilities"][0]["top_logprobs"]}, open("/tmp/s9-llama-top.json","w"), indent=2)'

(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
/tmp/qm-onnx-llama-ref -model spikes/S2-https/work/qwen06.gguf -token 9707 \
  -llama-logprobs /tmp/s9-llama-top.json
```

## Per-layer hidden compare (20 Dec 2026)

`s9-layer-dump` (C, libllama) taps `llama_set_embeddings_layer_inp` per layer.
Our Go forward dumps `L0..L28` (embedding + after each block) and `NORM`
(after `output_norm`).

```
python3 compare-layers.py /tmp/s9-layers.txt /tmp/s9-ours-layers.txt
```

| Check | Result |
|---|---|
| L0 (token embedding) | **exact** (cos 1.0, Δ 0) |
| L1–L27 (layer inputs) | **cos ≥ 0.9998**, mean cos 0.99999 |
| Max \|Δ\| on L1–L27 | ≤ 6.1 on RMS ≈ 219 (Q8_0 noise) |
| `NORM` vs llama `FINAL` | cos 0.97 — different tap (llama FINAL is not our post-`output_norm`) |

Min aligned cosine: **0.999818**. Offset scan: ours `L_i` ≡ llama `L_i`.

## Q8_0 gemv parity (20 Dec 2026)

**Root cause of the logprob drift:** llama.cpp’s Q8_0 `mul_mat` **quantizes
the activation to Q8_0** per 32-block before the weight dot (not a plain
f32×dequant-f32 product). Our exact f32×dequant path matched L0 (one lookup)
and early layers (small activations) but drifted as the residual grew.

With `-q8-input` (now the default): quantize each activation vector to
Q8_0 (`amax/127`, round) then dequant-reconstruct before the weight gemv.

| Check | before | after Q8 input |
|---|---|---|
| logprob mean \|Δ\| | 0.41 | **0.019** |
| logprob max \|Δ\| | 1.26 | **0.046** |
| top-1 | 1479 | 1479 |
| `NORM` vs llama `FINAL` cos | 0.972 | **0.999997** |
| block-27 `ffn_out` cos | 0.998 | **1.000** |

Still not bit-exact (weight-side Q8_0 integer dots vs dequant-f32); max
\|Δ logprob\| 0.046 is well inside a Q8_0 tolerance.

## Q8_0 dequant and output.weight (20 Dec 2026)

**No separate `output.weight`.** The GGUF has `token_embd.weight`
(1024×151936, Q8_0) and `output_norm.weight` (1024, F32) only — the lm_head
is tied to the embedding. `-list-tensors` prints the full inventory.

**Embedding Q8_0 dequant is already exact.** `L0` (our token vector) matches
llama.cpp’s layer-0 input **bit-for-bit** (cos 1.0, max \|Δ\| 0). The f16
scale conversion is now a bit-exact port of `ggml_compute_fp16_to_fp32`
(0 mismatches vs IEEE half over a 9k sample). Re-running the logprob compare
after that port is **unchanged** (mean Δ 0.41, max 1.26, top-1 still `1479`) —
so the remaining logprob drift is **not** Q8_0 scale and **not** a missing
untied head.

**Where the drift lives.** Ranking llama’s own `FINAL` vector through the
tied embedding reproduces llama’s top-15 **order** exactly
(`1479, 198, 9, 477, 271`). Our post-norm `NORM` reorders the tail
(`1479, 477, 21806, 198, 9`). So the head math is fine; the **last hidden /
final-norm tap** still differs (our `L28` vs llama `FINAL` cos 0.485).

## Logprob calibration (20 Dec 2026)

Top-1 stays `1479` across RMSNorm eps ∈ {1e-6 … 1e-2}; **1e-6 is best**
(mean \|Δ logprob\| 0.41, max 1.26). The gap is **not** RMSNorm epsilon.

Given the 28 blocks already match, the remaining logprob drift sits in the
**final norm / tied lm_head / Q8_0 dequant of the embedding** (and possibly
a different FINAL tap). Next levers: exact ggml Q8_0 scale, lm_head as a
separate tensor if present, and comparing logits against llama's own
post-norm hidden once the FINAL tap is identified.

## Block 27 / FINAL (20 Dec 2026 — closed)

**What looked like a last-layer bug was Q8_0 gemv.** Per-layer taps
(`llama_set_embeddings_layer_inp`, `cb_eval`) showed L1–L27 inputs matching
at cos ≥ 0.99995; only the last block’s `ffn_out` / `l_out` / `result_norm`
diverged (cos 0.99 → 0.97 vs `FINAL`). Block-0 FFN was exact; the error
grew with residual scale.

llama.cpp quantizes **activations** to Q8_0 (32-block) before the weight
dot. After `-q8-input` (default): `NORM` vs `FINAL` cos **0.999997**, max
\|Δ\| 0.10; logprob mean \|Δ\| **0.02**, max **0.05**; top-1 `1479`.
Optional `matVecQ8Int` (packed weight integer dots) is wired for Q8_0
tensors and does not materially change those numbers.

**Closed** for the S9 tolerance (cosine ≥ 0.999). No separate `output.weight`
(head is tied). Remaining 0.05 logprob Δ is Q8_0 rounding, not structure.

## Open (05 Phase 3b real-model hidden/KV gate)

1. **Logprob calibration (residual)** — mean 0.019 / max 0.046 after Q8
   activation quantization. Optional next: full Q8_0 integer weight dots
   for bit-exactness.
2. **Per-layer K/V** — hidden layer *inputs* are compared; raw K/V tensors
   still need a dump (eval callback) if the gate wants cache equality.
3. **Multi-token / RoPE** — pos > 0 needs the real RoPE. Only pos 0 is
   covered (attention is trivial there).
4. **ONNX export** — the same block as an ONNX graph (MatMul/RMSNorm ops
   need a relaxed allowlist) so the stage executor can run it.

## Limits

- One prompt, one token, one model (Qwen3 0.6B Q8_0).
- Single-token attention trivialises softmax (weights = 1).
- llama-server binary from `spikes/S6-lockdown/work/bin-cpu` (b13465-class),
  not the conda `local-inference-llama` build (that one aborted on load).
