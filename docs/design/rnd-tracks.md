# Research and development tracks

Status: plan, 21 Dec 2026. Longer-running work behind the Shared mode
speed plan in [speed-and-capacity](speed-and-capacity.md). Each track has
a first milestone with a measurable result. Local mode is out of scope:
it stays the stock llama.cpp runtime on the user's own hardware.

## Order

T10 (the lab) comes first because every other track is measured with it.
T1 (the slice runtime) is the main dependency: most speed work needs an
executor we control. T2 is the largest multiplier once T1 can verify
trees.

| # | Track | Depends on |
|---|---|---|
| T10 | Simulator and benchmark lab | — |
| T1 | Slice runtime on ggml | T10 |
| T2 | Multi-token passes | T1 |
| T3 | Transport | T10 |
| T4 | Route planner and churn | T3, C1/C2 |
| T5 | Network-suited models | T10 |
| T6 | Prefill and first-token time | T1, T3 |
| T7 | Verifying donor work | T1, T3 |
| T8 | Hidden-state privacy | T1 (research) |
| T9 | Donor experience | T1 |

## T1 Slice runtime on ggml

llama.cpp targets one machine running a whole model. A pipeline slice
needs:

- loading only a range of layers (and, for MoE, a set of experts);
- KV state per route and conversation, with rollback when drafted
  positions are rejected;
- verifying a tree of drafted positions in one pass (tree attention
  mask);
- batching several conversations per pass;
- a fixed hidden-state input/output format (f16/bf16);
- preemption between small units of work, and exact duty metering for
  the governor.

Approach: a small `qm-stage` executor on **ggml** (the tensor library
under llama.cpp), reusing its CUDA, Vulkan, Metal and CPU kernels rather
than writing kernels. Patch llama.cpp only where needed and upstream the
patches, so new model architectures stay cheap to follow. The existing
stage executor and governor contract stay the integration point.

First milestone: one GLM-4.7-Flash slice verifies 32 tree positions in
about the time of one, rolls back KV state correctly, and serves 4
conversations in one pass.

## T2 Multi-token passes

A network pass costs about the same for 1 position as for 32, so wide
draft trees pay off far more than on one machine (S7, B1, B3, B4).

- Draft heads (EAGLE-3 style) trained per popular catalog model, or the
  model's own multi-token-prediction head where it has one.
- Tree width sized from the route's measured hop time.
- Several passes in flight, with rollback on mismatch.
- The drafter runs on the requester only when its PC can, otherwise on
  the first donor or a project server near the route.

Measure: accepted tokens per pass on real chat prompts; target 4 or more.

## T3 Transport

- Relay forwarding chain (S3) over one long-lived QUIC stream per route
  (S4).
- Regional relays, so both legs of a hop stay short.
- **Hedged slow stages:** send the slowest stage's pass to two donors
  holding the slice and take the first answer; the duplicate result also
  serves T7.

Measure: per-hop p50 and p99 time across emulated home links.

## T4 Route planner and churn

- Central route planning on the tracker from measured latencies: slice
  choice, donor order and backups (Parallax-style dynamic programming).
- **Availability prediction** from donor history (idle patterns by time
  of day): warm backups before a likely drop-out; give large and boosted
  slices (06 #49) to donors likely to stay.
- MoE expert placement from expert co-activation statistics.

Measure: failed or stalled requests per hour under recorded churn.

## T5 Network-suited models

- Layer pruning with a short recovery fine-tune: "network editions" of
  popular models with fewer layers (B11).
- 3-bit quantisation with a proper quality evaluation.
- Early adoption of models that emit several tokens per pass
  (multi-token-prediction heads, diffusion language models).

Measure: quality loss against hop reduction, per model.

## T6 Prefill and first-token time

- Chunked prefill sized to the donor duty burst (S9).
- Compressed hidden states during prefill, where activation volume
  dominates.
- Per-user prompt prefix caching on warm routes; nothing shared across
  users.
- Prefill while typing, opt-in (B9).

Measure: time to first token for a 2,000-token prompt.

## T7 Verifying donor work

- Cheap fingerprints of slice outputs (TOPLOC-style locality-sensitive
  hashes of activations), checked against spot re-execution.
- Hedged duplicates from T3 as free spot checks.
- Feeds receipts and the contribution score (06 #48).

Measure: detection rate for wrong or skipped work, and cost per token.

## T8 Hidden-state privacy

Donors can read the hidden states passing through their layers; the
Shared mode chat says so. No full fix is known. Research directions:

- more of the first and last layers in the requester kit, where it stays
  light;
- output-preserving transforms (permutations, masking) of hidden states
  between stages;
- confidential-computing GPUs for project-run servers.

Measure: what an honest-but-curious donor can recover from its slice's
inputs, per transform. Any relaxation of the donor-readable label needs a
decision.

## T9 Donor experience

- GPU work in small units so a donor yields within milliseconds of user
  activity.
- Thermal and fan-noise aware throttling.
- Exact metering under the idle boost (06 #49).

Measure: no noticeable frame-time change in a game started mid-pass;
governor duty within its window.

## T10 Simulator and benchmark lab

- A discrete-event simulator of the network driven by recorded latency
  and churn traces.
- The emulated-link lab (netem profiles N1–N6, many donor processes per
  host) plus a few real GPUs.
- A nightly benchmark of tokens/s and time to first token per track,
  kept as a history.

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
