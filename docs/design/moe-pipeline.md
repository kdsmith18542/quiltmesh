# MoE models as Shared mode slices

Status: plan, 21 Dec 2026. Extends [09 §2.2](../../09-shared-inference-routing.md#22-pipeline-stage-variant-3b)
(slicing), §7 (performance) and §9 item 7 (MoE partitions); evidence goes
to [05 Phase 3b](../../05-roadmap-kill-gates.md#3b--pipeline-across-donors).

**Runtime change (06 #50, 22 Dec 2026):** slices are layer ranges of the
GGUF run on ggml, so the ONNX work below (W1–W4, W6, the 4-bit slice and
`TopK` proposals) is not needed for new work. W5 and W7–W10 still apply.
Stage chains take contiguous layers only, so expert-group splits (W10) have
no design yet. GLM-4.7-Flash and Qwen4 35B A3B have both run through
three-stage chains in the lab, from files placed by hand rather than slices the
daemon downloaded. The starter catalog entries pin the tokenizer files a
requester needs, and both models are on the Shared mode list. In a chain the
first donor receives token IDs; the requester kit (06 #57) is not built. The
donor counts below assume ONNX runtime overhead and have not been
re-measured on ggml.

The rest of this page is the ONNX plan of 21 Dec 2026. At that time the
catalog's starter MoE models ran only in Local inference, as single GGUF
files, and none had a pipeline variant. Expert routing, fan-out and combine exist and pass relay tests on
synthetic stages; no real MoE has run through that path. This plan takes one
real catalog MoE through, then scales.

## First target: GLM-4.7-Flash

`glm-4.7-flash-q4km` (MIT) uses the `deepseek2` architecture: compressed
(MLA) attention, one shared expert plus routed experts, sigmoid router with
a bias. Work on it carries over to DeepSeek-class models. Layout read from
the catalog GGUF header:

| Property | Value |
|---|---|
| Layers | 47: 1 dense, 46 MoE |
| Hidden size | 2048 |
| Routed experts | 64 per MoE layer, 4 used per token; 1 shared expert |
| Attention | MLA: q rank 768, kv rank 512, 64 rope dims, 20 heads |
| Weights | 17.05 GiB at Q4_K_M (Q4_K, Q5_K, Q6_K and Q8_0 tensors) |
| One MoE layer | 346–395 MiB, of which routed experts ≈ 348 MiB |
| Embedding + output head | 170 + 248 MiB |
| Compressed KV | 576 values per token per layer: 4.5 MiB per layer at 4k tokens, 144 MiB at 128k |
| Hidden state per hop | 4 KiB per token (f16) |

The GGUF has no multi-token-prediction layer, so it carries no built-in
draft.

Not suitable as early targets: the Nemotron models (hybrid Mamba; the
state-space scan needs loop ops the slice policy forbids) and the 117–120B
models (size). Qwen4 35B was left out of the ONNX plan for its experimental
architecture; as a stage chain it runs.

## How many donors

Assumptions, each to be measured in the work below:

- Slices keep the GGUF's 4-bit weights (sizes above). Expanding to f32
  multiplies them by about seven and no layer fits any default donor.
- Runtime overhead per helper: **400 MiB on CUDA** (measured in
  [P3p](../../spikes/results/P3p.md)); **150 MiB on CPU** (estimate).
- Each layer also needs its 4k-token KV and about 32 MiB of activations.
- Donor shares: the table assumes the earlier 10% rule (GPU default 1 GiB,
  held to 10% of VRAM; RAM default 2 GiB, held to 10% of RAM). Donors now
  choose a share from 0 to 100% (06 #60); a 24 GB card at 50% holds about
  five times the 10% row, so donor counts fall as shares rise.
- Consecutive whole layers are packed per donor; embedding and head run on
  the requester (proposal below).

| Donor type | Usable for weights | Donors for one copy | With a backup per slice |
|---|---|---|---|
| GPU 8 GB, default (819 MiB) | 419 MiB | the largest layers do not fit (see below) | — |
| GPU 12 GB, default 1 GiB | 624 MiB | 46 | 92 |
| GPU 12 GB, raised to 10% | 829 MiB | 28 | 56 |
| GPU 16 GB, raised to 10% | 1238 MiB | 17 | 34 |
| GPU 24 GB, raised to 10% | 2058 MiB | 10 | 20 |
| CPU, default 2 GiB RAM | 1898 MiB | 12 | 24 |
| CPU with 32 GB RAM, raised to 10% | 3127 MiB | 7 | 14 |

Backups are needed for churn resume (<10 s gate) and for spot checks,
which replay a slice on an alternate donor.

8 GB cards, the commonest consumer GPUs, need either a smaller runtime
overhead (a whole layer fits if the overhead falls below about 380 MiB) or
layers split into expert groups (W10). Split this way, about 45 such donors
hold one copy, but every MoE layer costs two hops instead of one.

Per-donor compute is small: one token through one layer reads about
43 MiB of weights (attention, shared expert and 4 routed experts), a few
milliseconds of work. The duty cap is not the limit. Route length is.

## Latency is the constraint

Every token passes through every slice in order, so hops per token equal
the number of donors in the route (10–46 above). Lab pipelines measured
about 0.96 s per stage hop ([P3n](../../spikes/results/P3n.md)), which
would mean 10–45 s per token. Usable chat needs about 1 token/s, so the
plan targets both the hop count and the tokens carried per pass:

1. **Fewer, larger slices.** Prefer CPU donors and donors with larger
   shares; place consecutive layers on one donor.
2. **Several tokens per pass.** Each pass verifies a batch of drafted
   tokens instead of one. Prompt-lookup drafting (copying likely
   continuations from the context) needs no extra model; a small draft
   with GLM's tokenizer can follow if one is published.
3. **Faster hops.** Most of the 0.96 s is protocol overhead: a new relay
   session and four round trips per stage per step, all through the
   requester. Fixes and targets are in
   [speed-and-capacity](speed-and-capacity.md).
4. **Prefill in one pass.** The prompt goes through each slice as one
   batch.

## Proposals needing a decision (06)

- **Embedding and head run on the requester.** A requester kit of about
  420 MiB (embedding, head, tokenizer) removes two hops and means donors
  never handle token IDs or logits. Donors still see hidden states, which
  can leak content, so the Shared mode warning stays as it is. Today 09
  has the requester tokenize locally without downloading model weights;
  this would add a small weight kit for pipeline models.
- **4-bit weights inside slices.** Allow ONNX Runtime's `MatMulNBits`
  through the descriptor's signed contrib-op allowlist, or dequantize at
  load inside the helper. Tensors stored as Q5_K or Q6_K are re-encoded as
  4-bit or 8-bit, and the quality loss is checked on the fixed eval suite.
- **`TopK` joins the standard op allowlist**, for the router.
- **Long context per route:** at 128k tokens each layer's KV is 144 MiB,
  so a route's context limit follows from its donors' remaining
  headroom. Routes advertise it.

## Work packages

| # | Work | Done when |
|---|---|---|
| W1 | `TopK` in the op allowlist; router graph (sigmoid scores, bias, top 4, renormalise, ×1.8 scale) | router slice matches llama.cpp's expert choice on recorded prompts |
| W2 | Exporter reads K-quants and writes 4-bit slices (`MatMulNBits` or load-time dequant) | one GLM layer matches a dequantised reference within tolerance |
| W3 | MLA attention export with compressed KV state | layer-by-layer hidden-state cosine vs llama.cpp ≥0.99 |
| W4 | Full GLM export: dense layer 0, 46 MoE layers, shared expert, whole-layer stages, requester kit | descriptor validates; all 47 slices fit their target donor sizes |
| W5 | End-to-end reference check | next-token match and top-15 logprob tolerances as in P3m |
| W6 | Cut GPU runtime overhead (arena, cuDNN not loaded for MatMul-only graphs, lazy module loading) | a whole GLM layer runs within an 8 GB card's default share |
| W7 | Multi-token passes over the pipeline (S7, then tree verification B1 in [speed-and-capacity](speed-and-capacity.md#speed-beyond-the-basics)) | accepted tokens per pass measured on chat prompts |
| W8 | Signed pipeline variant manifest for GLM; slice files on the mirror (about 17 GiB) | catalog lists Local GGUF and Shared slices for one model |
| W9 | Lab run with 12 CPU donors at defaults, then volunteers | tokens/s, per-hop latency, churn resume <10 s |
| W10 | Expert-group split with per-layer fan-out on real GLM layers | measured cost of two hops per layer; needed for 8 GB cards and DeepSeek-V3-size layers |

W1–W5 run on one machine with the catalog GGUF. W9 needs lab hosts. W10
is the path to full DeepSeek-class models, whose layers are far larger than
any donor share.
