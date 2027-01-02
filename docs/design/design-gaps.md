# Design gap review

Status: review, 22 Dec 2026. Section A and B1–B2 were decided the same
day as 06 #50–#59; B3–B7 remain open work. Read across 00–13, SPEC, the design notes
and [speed-and-capacity](speed-and-capacity.md) /
[rnd-tracks](rnd-tracks.md) to find conflicts and missing plans before
the next stretch of work. Section A needs decisions (recorded in 06 once
taken); section B lists missing plans; section C lists stale text,
already corrected.

## A. Decisions needed

### A1 Slice runtime: ONNX subgraphs or ggml layer ranges

02, 09 and the built stage helper run Shared mode slices as signed ONNX
subgraphs. [rnd-tracks](rnd-tracks.md) T1 proposes an executor on ggml.

| | ONNX subgraphs (built) | ggml layer ranges (T1) |
|---|---|---|
| Model support | Per-model export; MLA and K-quants still to write ([moe-pipeline](moe-pipeline.md) W1–W4) | Every llama.cpp architecture, K-quants native |
| Artifacts | Separate slice files on the mirror (about 17 GiB for GLM-4.7-Flash) | Slices are byte ranges of the catalog GGUF, which the tile format already cuts at layers (SPEC §2.1) |
| GPU | Runtime overhead about 400 MiB on CUDA (P3p) | ggml's CUDA, Vulkan and Metal kernels, the same ones Local mode ships |
| Trust model | Signed graph checked against an op allowlist | No graph: fixed architecture code in the signed executor, data-only weights, an architecture allowlist |
| Cost | Built and tested; export work per architecture | A native executor to maintain; conflicts with the 00 non-goal "no new inference engine" |

Recommendation: ggml layer ranges for pipeline slices, reusing the
stage helper's sandbox, governor admission and relay messages; ONNX
stays where it is built (embeddings, current tests) until the ggml path
reaches parity. Existing ggml stage runtimes (Mesh LLM's Skippy,
prima.cpp) are evaluated before writing one ([rnd-tracks](rnd-tracks.md)
T1). The 00 non-goal is amended to "no new inference engine
from scratch; slice executors build on ggml".

### A2 Where conversation state lives

Today the requester carries every stage's KV state across every decode
step (09 §9 item 3, [P3c](../../spikes/results/P3c.md)). P3c's 4-layer
Qwen3 0.6B stage holds 1 MiB of state at 16 slots, which is 32 MiB at 512
slots, sent in and out on every token. At real context lengths this
dominates hop time, and the speed plan's hop analysis omits it.

- **Donor-resident state:** each donor keeps its layers' KV for the
  session in memory, within its memory share, with an idle timeout,
  zeroized on drop and never written to disk (08 §6). On churn the backup
  donor rebuilds its state from the inputs the requester sent to that
  stage (about 4 KiB per token per hop; Petals' dual caches), which is
  far smaller than the KV and avoids rerunning the whole route.
- **Requester-carried state:** donors stay stateless, at a cost that
  grows with context on every token.

Recommendation: donor-resident state, with requester-carried state kept
only for tiny models and tests.

### A3 Tracker as route planner

C2 (slice assignment) and T4 (route planning) have the tracker plan,
while 01 and 09 §3 say "no central scheduler" and 00/03 say "no central
control plane". Decided (06 #52): the tracker plans centrally. The limits are privacy
(no content, no profiles) and security (it only suggests signed,
allowlisted slices and cannot make a node run anything or exceed its
governor), not decentralization.

### A4 Speculation becomes load-bearing

01 says "Speculation optional, never load-bearing"; the speed plan makes
multi-token passes the main multiplier. Recommendation: allow it, with
**lossless acceptance only** (standard speculative sampling; output
distribution identical to plain decoding, apart from rounding when several
tokens share a pass). Relaxed acceptance of
"low-impact" tokens, as some decentralized systems use, is rejected.

### A5 Padding and cadence with multi-token passes

08 §5 and SPEC §10.2 pad sizes to buckets and send tokens on a fixed
cadence. Tree passes, overlapping passes and variable accepted counts
change the traffic shape. Needed: draft tree sizes padded to buckets, a
cadence per pass rather than per token, and the measured latency cost.

### A6 Hedged stages and exposure

T3 sends the slowest stage's pass to two donors. That doubles the donors
who see those hidden states, against SPEC §10.2's split-exposure measure.
Recommendation: hedge only when a stage misses its latency target, count
the extra donor in the route's exposure, and prefer a project node as the
second.

### A7 Availability prediction without donor profiles

T4 predicts which donors will stay. Kept on the tracker, per-donor history
becomes a profile of each donor's daily habits. Recommendation: the donor
predicts locally and reports only a coarse expected-stay class in its
signed hint; the tracker keeps no history.

### A8 Requester kit

09 §1 says a Shared mode requester needs no model file; the strategy and
[moe-pipeline](moe-pipeline.md) add a kit (tokenizer, embedding, output
head; about 0.4 GB for GLM-4.7-Flash). Recommendation: adopt the kit with
a size ceiling (1 GB), downloaded once per model on first Shared mode use,
and amend 09 §1 to "no whole-model file".

Dropped on 2 Jan 2027 (06 #57): running layers on the requester does not
stop a donor from rebuilding the text.

### A9 Project-made model artifacts

T2 draft heads and T5 "network editions" (pruned and briefly fine-tuned
models) are derivatives made by the project. 06 #35 covers curated
upstream models only. Recommendation: allowed only when the upstream
license permits derivatives; published as separate signed manifests with
the project as publisher and `qm-eval-0` results attached; never
replacing the upstream model in the catalog.

Already listed in the speed plan: B6 direct donor links and B9 prefill
while typing.

## B. Missing plans

1. **User-facing Shared mode targets.** 05 gates the swarm at
   ≥0.10 tokens/s (lab) and sets conversational targets only for operator
   nodes. Proposed targets, to calibrate with T10: warm follow-up first
   token ≤3 s, new conversation ≤10 s, ≥5 tokens/s for a
   GLM-4.7-Flash-class model on a regional route. The app offers a model
   in Shared mode only when the C1 estimate meets them.
2. **Cold start.** With few donors most models have no full route.
   Needed: the Shared mode catalog shows only models with a route (C1);
   others show "needs N more donors" and "tell me when ready"; maintainer
   nodes cover small models; the launch model list is chosen for the
   donors expected.
3. **Long context.** ONNX slice state is fixed-shape and tested to 512
   slots; stage chains take a context size per reply. Shared chats now use
   8,192 tokens of context, and donors whose announced context is smaller
   are left out of routes.
   Needed: per-route context limits shown to the user, dynamic KV in the
   slice runtime, and the next target of 32k tokens.
4. **Mixed backends in one route.** CPU, CUDA, Vulkan and Metal donors
   give slightly different numbers. Spot-check tolerances, fingerprints
   (T7) and sampling must hold across backends.
5. **Model updates.** A new model version needs new slices, assignment
   and seeding while the old route keeps serving. Needed: a rollover rule
   (keep the old version until the new one has a full route).
6. **Slice distribution cost.** Each assigned slice is 0.3–2 GB from the
   mirror, and reassignment under churn repeats it. Needed: donor-to-donor
   slice seeding within caps (allowed by 06 #46, not yet specified) and a
   mirror egress budget.
7. **Field measurements.** The speed work needs real hop timings from real
   homes. Needed: a published, opt-in, metadata-only metric set (06 #11):
   per-hop timing percentiles, accepted tokens per pass, route length; no
   content and no stable identity.

## C. Stale text corrected

- 00 intro and pillar 7, 00 pillar 4 and 01 subsystem 4: the opt-in idle
  boost to 20% (06 #49) added beside "user can only lower" and the 10%
  slice caps.
- 01 mode boundary and transfer engine: Local inference shares nothing
  unless the user turns on "Share my downloads" (06 #47).
- [moe-pipeline](moe-pipeline.md) donor shares: the idle boost added.
- [speed-and-capacity](speed-and-capacity.md) hop analysis: the
  requester-carried KV state added (A2).
