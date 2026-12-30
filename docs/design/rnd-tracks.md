# Research and development tracks

Status: plan, 22 Dec 2026. Longer-running work behind the Shared mode
speed plan in [speed-and-capacity](speed-and-capacity.md). This is future
work: it is shaped by the state of the art (see [Prior work](#prior-work))
rather than by today's specs, which change as tracks land. Each track has
a first milestone with a measurable result. Local mode is out of scope:
it stays the stock llama.cpp runtime on the user's own hardware.

Built so far (30 Dec 2026): T1 runs layer ranges on the Skippy fork
([skippy-chain](skippy-chain.md)); T2 checks up to three tokens a pass, guessed
from the conversation or by a small model (on by default for Qwen3 8B chains);
T4 picks routes by relay delay and compute class
([speed-and-capacity](speed-and-capacity.md#choosing-faster-routes)). Warm
conversation state and kept draft context are in alpha.12
([warm chats](warm-chats.md)); several chats sharing one loaded donor stage
(taking turns, with prompt slices) is merged on `main` and awaits a release
([skippy-chain](skippy-chain.md#several-chats-on-one-donor)).

## Targets

Starting targets for Shared mode, estimates to calibrate in T10:

| Measure | Target |
|---|---|
| First token, follow-up on a warm route | ≤3 s |
| First token, new conversation | ≤10 s |
| Tokens/s, GLM-4.7-Flash-class model on a regional route | ≥5 |
| Accepted tokens per pass | ≥4 |
| Stage failure to resumed generation | <10 s |

## Rules every track keeps

These come from the product, not from a particular implementation:

- Speculation uses standard acceptance: only tokens the model picks itself
  are kept. Relaxed acceptance of "low-impact" tokens is not used. Answers can
  still differ from plain decoding through rounding
  ([P7](../../spikes/results/P7-chain-guessing.md#replies-that-guessing-changes)).
- Donors stay within their share (06 #4, #49) and step aside on user
  activity.
- Donors see hidden states; nothing claims otherwise until T8 proves it.
- No stable per-donor or per-requester profiles are built anywhere.

## Order

T10 (the lab) comes first because every other track is measured with it.
T1 (the slice runtime) is the main dependency. T2 and T5 are the largest
multipliers: T2 accepts more tokens per pass, T5 picks models that need
fewer passes.

| # | Track | Depends on |
|---|---|---|
| T10 | Simulator and benchmark lab | — |
| T1 | Slice runtime on ggml | T10 |
| T2 | Multi-token passes | T1 |
| T3 | Transport | T10 |
| T4 | Route planner and churn | T3, C1/C2 |
| T5 | Network-suited models | T10 |
| T6 | Prefill, long context and first-token time | T1, T3 |
| T7 | Verifying donor work | T1 |
| T8 | Hidden-state privacy | research |
| T9 | Donor experience | T1 |

## T1 Slice runtime on ggml

A pipeline slice needs what a whole-model runtime does not:

- loading a contiguous range of layers (and, for MoE, a set of experts)
  straight from the catalog GGUF's tiles;
- **donor-resident KV** for each conversation, with rollback of rejected
  draft positions;
- **dual caches for churn** (as in Petals): the donor holds KV, the
  requester keeps the small inputs it sent to each stage (about 4 KiB per
  token per hop), so a replacement donor rebuilds its state from those
  inputs without rerunning the whole route;
- verifying a tree of drafted positions in one pass (tree attention
  mask);
- batching several conversations per pass;
- preemption between small units of work and exact duty metering;
- batch-invariant kernels where cheap, so a replay on the same backend
  matches bit for bit (helps T7).

**Build or adopt first.** Mesh LLM's Skippy (Apache-2.0) already runs
contiguous GGUF layer ranges as stages on a patched llama.cpp, and
prima.cpp shards KV by layer and exchanges only activations. The desk
review of Skippy ([t1-skippy-evaluation](t1-skippy-evaluation.md))
recommended adopting its runtime and stage worker, pinned and wrapped by
the governor, sandbox and relay. Spike T1-S1 passed and the fork is in use.

First milestone: one GLM-4.7-Flash slice holds donor-resident KV,
verifies 32 tree positions in about the time of one, rolls back
correctly, and a replacement donor resumes from the requester's stage
inputs in under 2 s.

## T2 Multi-token passes

A network pass costs about the same for 1 position as for 32, so wide
draft trees pay off far more than on one machine.

- **Drafter next to the route, not at the far end.** Analyses of
  edge–cloud speculation show the gain shrinks as the drafter's round
  trip grows. Draft on the first or last donor, or a project node in the
  same region; draft on the requester only on a fast link.
- **Native MTP heads first.** Models that ship multi-token-prediction
  drafters (Gemma 4, DeepSeek-style MTP) need no training; FastMTP-style
  fine-tuning raises their acceptance for multi-step drafting. EAGLE-3
  style heads for popular models without them.
- **Asynchronous trees.** Keep several fixed-budget trees in flight; tag
  each with the committed prefix it was drafted from and drop stale trees
  before any donor computes them (SpecRelay); prune invalid branches
  early and verify the most likely branches first (FlowSpec, PipeInfer).
- Tree width sized from the route's measured hop time; tree sizes padded
  to fixed buckets so traffic shape stays uniform.

Measure: accepted tokens per pass on real chat prompts; target 4 or more.

## T3 Transport

- Relay forwarding chain (S3) over one long-lived QUIC stream per route
  (S4), and the ring loop (B5).
- Regional relays, so both legs of a hop stay short.
- **Deferred hedging:** send a backup request only after a stage exceeds
  its 95th-percentile time, which cuts the latency tail for about 5%
  extra load (The Tail at Scale). The backup goes to a project node where
  possible, since a second donor also sees the hidden states.

Measure: per-hop p50 and p99 time across emulated home links.

## T4 Route planner and churn

- Route planning on the tracker as an advisory planner: slice choice,
  donor order, backups (Parallax-style dynamic programming); requesters
  and donors still decide.
- **Availability prediction, simple and local.** On SETI@home traces the
  most practical predictor was the last observed value combined with a
  long-term availability rank. Each donor computes this locally and
  reports only a coarse class; the tracker keeps no history.
- MoE expert placement from expert co-activation statistics.

Measure: failed or stalled requests per hour under recorded churn.

## T5 Network-suited models

The biggest structural lever: passes per answer.

- **Diffusion language models.** Open diffusion models now generate many
  tokens per forward pass (DiffusionGemma 26B A4B reports about 20 tokens
  per pass with quality close to its autoregressive base; LLaDA 2 reaches
  100B). In a pipeline, tokens per pass multiplies directly. Research:
  block diffusion over slices, KV handling for bidirectional blocks, and
  quality against the autoregressive model on `qm-eval-0`.
- **Models with MTP drafters** (Gemma 4 family, DeepSeek-style) as the
  preferred autoregressive Shared mode models.
- **Layer pruning only with care.** Pruning keeps knowledge benchmarks
  but can collapse long reasoning after one or two layers, and fine-tuning
  does not restore it. Use only for non-reasoning chat models, always
  tested on long reasoning tasks.
- 3-bit quantisation with a proper quality evaluation.
- Project-made artifacts (draft heads, pruned variants) follow the rule
  in [design-gaps](design-gaps.md#a9-project-made-model-artifacts) A9.

Measure: answer quality against passes per answer, per model.

## T6 Prefill, long context and first-token time

- Chunked prefill sized to the donor duty burst (S9), overlapped across
  stages.
- Compressed hidden states during prefill, where activation volume
  dominates (Pluralis).
- Per-user prompt prefix reuse on warm routes; nothing shared across
  users.
- Dynamic KV in the slice runtime and per-route context limits: 8k, then
  32k tokens.
- Prefill while typing, opt-in (B9).

Measure: time to first token for a 2,000-token prompt; longest context a
route serves within its donors' shares.

## T7 Verifying donor work

- **Activation fingerprints per slice:** compact fingerprints of a
  slice's output (TOPLOC-style hashes, or random projections as in
  Activation-DiFR), checked by replay on a backup donor or project node.
- **Known limits to design around:** TOPLOC's tolerances are tuned per
  precision and list sampling and speculative decoding as limitations;
  thresholds for mixed CPU, CUDA, Vulkan and Metal routes must be
  measured. Same-backend replays can be exact with batch-invariant
  kernels (T1).
- Token-level checks (Token-DiFR) on whole answers as a cheap second
  line.
- Feeds receipts and the contribution score (06 #48).

Measure: detection rate for wrong, quantised or skipped work; false
positives across mixed backends; cost per token.

## T8 Hidden-state privacy

Treat hidden states as readable. Research to date:

- Inversion recovers long prompts even from middle layers; noise,
  quantisation, dropout and differential-privacy defenses fail without
  ruining quality.
- Permutation schemes have been broken by distribution attacks; attribute
  inference works on intermediate states alone.
- Promising but not drop-in: orthogonally equivariant transformers (need
  a fine-tuned model variant) and covariant obfuscation (weights
  transformed with secret keys). In an open network the key holder is the
  problem: anyone can be a requester, so a shared key protects nothing.

Directions: minimise exposure (fewer donors per conversation, no hedging
to donors, regional cells); confidential-computing GPUs for project-run
nodes (private network mode); per-route keyed obfuscation only if a
scheme emerges where the requester, not the project, holds the key.

Measure: token recovery by a state-of-the-art inversion attack against
each defense, per layer depth.

## T9 Donor experience

- GPU work in small units so a donor yields within milliseconds of user
  activity.
- Thermal and fan-noise aware throttling.
- Exact metering under the idle boost (06 #49).

Measure: no noticeable frame-time change in a game started mid-pass;
governor duty within its window.

## T10 Simulator and benchmark lab

- A discrete-event simulator driven by recorded latency and churn traces
  (public volunteer-computing traces to start).
- The emulated-link lab (netem profiles N1–N6, many donor processes per
  host) plus a few real GPUs.
- A nightly benchmark of the targets above per track, kept as a history.
- Field data later through an opt-in, metadata-only metric set
  ([design-gaps](design-gaps.md#b-missing-plans) B7).

Measure: a change's effect on the benchmark is visible the next day.

## How we work

- **Short branches, merged often.** One branch per piece of work, named
  after its track (`t1-slice-runtime`, `t2-draft-trees`), merged into
  main within days or a couple of weeks once its tests pass. No
  long-lived experimental branch.
- **Experimental code ships switched off.** New work lands on main behind
  a Go build tag or a daemon flag (for example
  `-experimental-stage-runtime`), off by default and in releases, so main
  stays releasable while research continues.
- **The ggml/llama.cpp fork is its own repository,** pinned by version the
  way `infra/release/fetch-llama.sh` pins llama.cpp. It is the one
  long-lived branch: it tracks upstream, is rebased onto new releases,
  and sends patches upstream where they are accepted.
- **Throwaway spikes stay on their branch.** A quick hack to answer one
  question (for example tree verification in a patched llama.cpp) is
  recorded in `spikes/results/` and the branch is deleted, not merged.
- **One baseline.** Benchmarks and results go to main through the T10
  lab, so every track measures against the same numbers.

## Staffing sketch

One person on T10 first; two on T1; one on T2; one on T3 and T4; T5 and
T7 as part-time research; T8 as a long-term track.

## Prior work

- Pipelined serving of 1T+ models on consumer GPUs (Pluralis, Dec 2026):
  placement, speculation, chunked prefill, prefill activation compression.
  <https://pluralis.ai/blog/decentralized-serving-of-1t-models/>
- Browser peer-to-peer inference with pipelined MTP drafting
  (ClusterChat, Dec 2026). <https://clusterchat.io/blog/deepseek-v41-consumer-wan>
- Parallax placement and per-request routing; decentralized speculative
  decoding. <https://arxiv.org/html/2509.26182>,
  <https://arxiv.org/html/2511.11733>
- Mesh LLM and its Skippy stage runtime (GGUF layer packages over iroh).
  <https://github.com/Mesh-LLM/mesh-llm>
- prima.cpp: layer-sharded KV, only activations exchanged (ICLR 2026).
  <https://github.com/OpenCPIL/prima.cpp>
- Petals: dual attention caches for fault-tolerant inference.
  <https://proceedings.neurips.cc/paper_files/paper/2023/file/28bf1419b9a1f908c15f6195f58cb865-Paper-Conference.pdf>
- Speculation over distance: SpecRelay <https://arxiv.org/html/2611.18963>,
  FlowSpec <https://arxiv.org/html/2507.02620v3>,
  PipeInfer <https://arxiv.org/html/2407.11798>,
  "Speculation at a Distance" <https://arxiv.org/html/2606.25091>.
- MTP drafters: Gemma 4 <https://blog.google/innovation-and-ai/technology/developers-tools/multi-token-prediction-gemma-4>,
  FastMTP fine-tuning <https://developers.redhat.com/articles/2026/09/08/optimize-vllm-speculative-decoding-fastmtp-heads>.
- Diffusion models: DiffusionGemma <https://arxiv.org/html/2608.00146v1>,
  LLaDA 2 <https://arxiv.org/pdf/2512.15745>.
- Layer pruning and reasoning (COLM 2026).
  <https://proceedings.colm.cc/paper_files/paper/2026/file/e967909e07965c258f8b368c4b7318a5-Paper-Conference.pdf>
- Verification: TOPLOC <https://proceedings.mlr.press/v267/ong25a.html>,
  DiFR <https://arxiv.org/html/2511.20621>,
  bit-exact verification <https://arxiv.org/html/2606.00279>.
- Hidden-state privacy: internal state inversion (USENIX Security 2025)
  <https://www.usenix.org/system/files/usenixsecurity25-dong-tian.pdf>,
  attribute inference <https://aclanthology.org/2026.findings-acl.1172.pdf>,
  orthogonal equivariance <https://arxiv.org/html/2606.16461>,
  covariant obfuscation <https://arxiv.org/html/2603.01499>.
- Availability prediction on SETI@home traces
  <https://aip.ifi.uni-heidelberg.de/research/papers/2010/NOMS_2010_-_Andrzejak__Kondo__Anderson.pdf>;
  hedged requests (The Tail at Scale) <https://cacm.acm.org/research/the-tail-at-scale>.
