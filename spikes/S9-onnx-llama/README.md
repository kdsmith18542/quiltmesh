# S9 — Real GGUF tensors vs ONNX-style forward

Status: **partial (20 Dec 2026).** `qm-onnx-llama-ref` reads a real Qwen3
GGUF (`token_embd.weight`, Q8_0), dequantizes the embedding, and runs the
tied embed+lm_head forward with two numeric paths (f64 reference and f32
“ONNX MatMul” loop). They agree to ~1e-6.

```
qm-onnx-llama-ref -model qwen06.gguf -token 1
→ arch=qwen3 tensors=310 embedding=token_embd.weight output=token_embd.weight
  top1_ref=1 top1_matmul=1 agree=true max_logit_delta=9.3e-7
```

## What this proves

- Real GGUF tensor inventory and Q8_0 dequantization work.
- A minimal ONNX-shaped MatMul path matches an independent reference on real
  weights.

## Still open (the real-model gate)

1. **Full transformer export** — one or more `blk.N.*` attention/MLP layers
   as an ONNX graph (or a Go forward that mirrors them) using the real Q8_0
   weights, with the same RMSNorm / RoPE / QKV shapes the GGUF declares.
2. **llama.cpp logit compare** — run `llama-cli` (env
   `local-inference-llama`) with a fixed seed and capture the first-token
   distribution or top-k logits; compare against the Go/ONNX forward within
   a stated tolerance (expect Q8_0 noise, start at a few percent top-1
   agreement rather than bitwise).
3. **Hidden/KV tolerance** — feed the same prompt through both stacks and
   compare layer outputs / KV caches, which is the 05 Phase 3b
   “real-model hidden/KV state validation” gate.

## How to run

```bash
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
/tmp/qm-onnx-llama-ref -model spikes/S2-https/work/qwen06.gguf -token 1
```

llama-cli is at
`~/.kilo-desktop/conda/envs/local-inference-llama/bin/llama-cli`
(not checked in).
