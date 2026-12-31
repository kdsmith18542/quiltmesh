# Shared mode speed and capacity review

Status: review and plan, 21 Dec 2026; assignment and capacity status updated
27 Dec 2026 ([P6](../../spikes/results/P6.md)). Covers the pipeline (3b) path
in [09](../../09-shared-inference-routing.md), the relay transport, the donor
executor and discovery. MoE specifics are in [moe-pipeline](moe-pipeline.md);
longer-running research is in [rnd-tracks](rnd-tracks.md); open
decisions are in [design-gaps](design-gaps.md).

## What stage chains change (22 Dec 2026)

New Shared mode work runs on ggml layer ranges as
[stage chains](skippy-chain.md) (06 #50). The hop analysis below was made on
the ONNX pipeline, which still opens a session per stage per step. Against
the changes listed here, chains stand as follows:

| # | In stage chains |
|---|---|
| S0 | Partial: the requester reports setup, first-token, decode and close times per reply; relay legs, queue and compute are not separated |
| S1, S5 | One session, lease and receipt per donor per reply |
| S2 | Partial: a donor keeps its Skippy stage worker loaded between replies; links and leases are still per reply, but can be [set up while the message is typed](connect-while-typing.md) |
| S3, B5 | Activations pass donor to donor through the relay and the last donor returns to the first |
| S4 | Not built as a single stream; links keep several frames in flight over HTTP/2 |
| S6 | Built with bf16 rather than f16 ([results](../../spikes/results/P7-chain-guessing.md)) |
| S7 | Built for prompt lookup, up to three tokens per pass, and for Qwen3 8B chains with Qwen3 0.6B draft guessing on by default ([results](../../spikes/results/P7-chain-guessing.md), [chain design](skippy-chain.md#several-tokens-per-pass)) |
| S11 | Built and released in alpha.12: each donor keeps its layers' KV until the chat's next reply, for five idle minutes; kept chats are off on Vulkan ([warm chats](warm-chats.md)) |
| C1, C2 | First form built: tracker capacity (coverage, free route, waiting, needed; no tokens/s estimate) and automatic layer assignment; P6 lab ran three automatic donors to completion (CPU, one machine) |

## Where an ONNX pipeline hop's time goes

Lab pipelines measured about 0.96 s per stage hop
([P3e](../../spikes/results/P3e.md), [P3n](../../spikes/results/P3n.md)).
The code path explains most of it:

- **The requester is the hub.** Every stage input goes requester → relay →
  donor and every output comes back the same way before the next stage
  starts. Each hop crosses the requester's home link twice.
- **A new session per stage per step.** For each stage at each decode step
  the requester opens a fresh relay session (key exchange), sends
  `stage_offer` and waits for `stage_accept`, sends the input, waits for the
  output, exchanges a signed receipt, then closes. That is four relay round
  trips per hop where one would do.
- **One HTTPS request per frame.** The relay transport posts each frame and
  long-polls for each received frame; a receiver re-polls after every frame.
- **Per-execution governor calls.** The donor admits, checks the duty
  budget, renews, debits and revokes a lease through the watchdog for every
  execution, and re-checks its slice files.
- **Requester-carried state.** The requester sends each stage's KV state
  in and out on every decode step; at 512 slots that is about 32 MiB per
  4-layer stage each way per token
  ([design-gaps](design-gaps.md#a2-where-conversation-state-lives)).
- **Compute and duty waits.** The lab slices were f32 dense layers taking
  hundreds of milliseconds of CPU, beyond the 250 ms duty burst, so donors
  also waited for their budget to refill.

A per-hop timing breakdown has not been recorded; S0 below adds it.

## Speed: changes, largest first

| # | Change | Effect |
|---|---|---|
| S0 | Per-hop timing in the requester and donor (relay legs, queue, admission, compute) as metadata-only spans | Shows where each millisecond goes before and after each change |
| S1 | **One session per stage per request.** Key exchange, offer and lease once; all decode steps flow over the open session (`max_steps` already exists in the protocol); one receipt per stage per request (receipts already count steps) | Four relay round trips per hop become one |
| S2 | **Warm sessions across requests.** Keep a route's stage sessions open while it is warm, so a new request skips setup | Removes setup from first-token time |
| S3 | **Relay forwarding chain.** The requester signs a route and sets up keys between neighbouring donors (through the relay, as today); the relay passes each stage's encrypted output to the next donor; only final tokens return to the requester. The relay still sees no plaintext; it already sees which donors a session uses | Halves network legs per hop and takes the requester's link out of the loop |
| S4 | **Streaming relay transport.** A long-lived bidirectional stream (HTTP/2 or WebSocket over the same TLS) instead of a request per frame | Removes per-frame request overhead and re-poll gaps |
| S5 | **Per-session admission.** Admit and lease once per session; debit per step against the open lease; stat-check slice files per session | Cuts governor calls from five per hop to one debit |
| S6 | **f16 hidden states on the wire** | Halves activation bytes per hop |
| S7 | **Several tokens per pass** (prompt-lookup drafting and a small draft with the same tokenizer); rejected positions are overwritten in the KV state | Divides hops per accepted token |
| S8 | **Latency-aware routes.** Built for chains, see [below](#choosing-faster-routes) | Shorter relay legs |
| S9 | **Chunked prefill sized to the duty burst** | Long prompts do not stall on the 250 ms burst |
| S10 | **Batch across requesters at each donor** | More tokens per second per donor (throughput, not single-user latency) |
| S11 | **Donor-resident state.** Each donor keeps its layers' KV for the session in memory; the requester stops carrying it ([design-gaps](design-gaps.md#a2-where-conversation-state-lives) A2) | Removes state transfer that grows with context on every token |

Rough target after S1–S5, not measured: about 30–60 ms per hop (one donor
round trip to the relay plus a few milliseconds of compute for a GLM
layer). A 10–46-hop route is then roughly 0.5–3 s per token, and S7 brings
it toward 1 token/s or better.

## Choosing faster routes

For chains, the tracker and a requester that plans for itself pick the route
whose pass over all layers should take the least time
(`chainplan.Fastest`). Not yet measured on real donors.

- **Round trip.** A donor times small requests to its relay while idle, every
  10 minutes, and states the shortest in the signed hint's `rtt_ms`, rounded up
  to 20, 40, 80, 160, 320 or 640 ms. It keeps its step until a measurement is
  clearly outside it, because a changed route makes every donor on it load its
  layers again. All stages of a chain share one relay, so no round trips
  between donors are needed.
- **Compute.** Only the capability class is used: CPU or GPU, with fixed times
  per layer. The last stage also pays for the output head beyond its layers;
  measured on a mixed graphics-card/processor 8B chain, a last stage with the
  output head cost about six layer-equivalents on the processor, so
  `chainplan` counts that extra work (PR 63).
- **Unknown round trip.** Counted as 160 ms, so leaving it out gains nothing. If
  no donor states one, the old order applies: fewest stages, then fewest
  maintainers, then donor ID.
- **Maintainers** never count as closer than 160 ms, so they still fill gaps
  only.
- **False claims.** The requester times each donor's answer to its offer. A donor
  that takes more than twice its stated round trip plus 50 ms, after twice the
  requester's own round trip is taken off, is left out for an hour. One that
  failed is left out for 10 minutes, but not when another donor of the chain may
  have caused the failure. The list has at most 8 donors, stays in the
  requester's memory, and gives way when there is no other route. The tracker
  sees those IDs in `exclude`; it keeps no donor history (06 #56). A false GPU
  claim is not detected.
- **Older versions** work with this: the hint field was already signed and
  checked.

## The floor: hops × hop time

One token passes through every slice of its route in order, so time per
pass is the number of hops times the time per hop. Protocol fixes (S1–S5)
shrink hop time toward the network round trip; they cannot remove hops.
Activations are a few KB per token per hop, so bandwidth is not the limit,
and splitting single layers across machines (tensor parallelism) needs
datacenter links.

More donors raise throughput, not single-user speed. A large network helps
speed through **choice**: routes built from a few large donors close to
each other. Estimates, not measured: GLM-4.7-Flash on 4 nearby hops of
about 15 ms is roughly 10 tokens/s, and 20–30 tokens/s with 2–3 accepted
tokens per pass. A DeepSeek-V3-size model (about 380 GB at 4-bit) needs
60+ slices even on large donors, about 1 s per pass before multi-token
passes.

## Shared mode strategy

Local mode is unchanged: the whole model on the user's own hardware, GPU by
default, no network. Shared mode follows two rules:

- **Requesters stay light.** No whole-model download and no heavy compute
  on the requester's PC.
- **Donors stay within their share.** Assigned slices only, inside the
  governor's caps (06 #45, #46).

Project servers do what needs to be central or always on: route planning,
regional relays, drafters near routes and gap-filling CPU slices (C4).

### Requester

- **Requester kit.** Tokenizer, embeddings and output head (about 0.4 GB
  for GLM-4.7-Flash); no full model.
- **Drafter where it fits.** A small drafter (a few hundred MB) runs on the
  requester's PC only when the PC can run it; otherwise on the first donor
  or a project server near the route. Drafts are verified as trees (B1).
- **Warm follow-ups.** Donor stage workers stay loaded between messages
  (partial S2), and on processors donors also keep the chat's conversation
  state warm ([warm chats](warm-chats.md)); keeping the route's links and
  leases open across replies is still open.
- **Opt-in extras.** Prefill while typing (B9); an instant draft reply from
  a small network model, with easy questions answered there and hard ones
  sent to the large model.

### Donor lifecycle

1. **Shared mode on.** The governor measures the PC and caps RAM, VRAM,
   CPU and GPU time at the share.
2. **Slice assigned.** The tracker picks a model and run of layers the
   region needs and the share fits (C2), e.g. layers 12–15 of
   GLM-4.7-Flash. The donor downloads only that slice (about 0.3–2 GB),
   verifies it and keeps it loaded.
3. **Regional relay.** One long-lived encrypted connection to the nearest
   relay (S4). Only the relay sees the donor's IP address.
4. **Passes.** A pass arrives from the previous donor carrying a batch or
   tree of drafted positions; the donor runs its layers and forwards the
   result to the next donor through the relay (S3), serving several
   conversations at once within the cap (S10).
5. **Conversation state.** KV state for warm routes, bounded by the memory
   share and dropped after a few idle minutes.
6. **Instant step-aside.** On user activity, battery or a metered link the
   donor pauses and a backup donor holding the same slice in the same
   region takes over the route.
7. **Visible work.** The app shows the hosted slice and conversations
   helped; verified work counts toward priority (06 #48).

Donor cost: one slice of disk, at most the share of the PC, a few KB per
token of bandwidth (more during long prompts). Donors can read the hidden
states passing through their layers, so the Shared mode chat keeps its
donor-readable label.

## Speed beyond the basics

Structural changes that cut hops or accept more tokens per pass. Larger
tasks; estimates are not measured.

| # | Change | Effect |
|---|---|---|
| B1 | **Tree verification.** Draft a tree of likely continuations locally (Medusa/EAGLE-style) and verify the whole tree in one pass; a pass costs about the same network time for 1 or 32 positions | 3–5 accepted tokens per pass instead of 2–3 (S7) |
| B2 | *Dropped:* part-local routes. Requesters stay light | — |
| B3 | **Model-matched drafter near the route.** The model's own multi-token-prediction head or a same-tokenizer drafter on the first donor or a project server near the route | Better drafts than a generic small model; no load on the requester |
| B4 | **Overlapping passes.** Send the next draft before the previous verification returns (PipeInfer-style), rolling back on mismatch | Donors stay busy; network time is hidden behind other passes |
| B5 | **Ring loop.** With S3, the last donor samples and sends the token straight to the first donor; the requester only receives the stream | One fewer leg per token |
| B6 | **Direct donor-to-donor links** over the existing iroh transport instead of the relay | One leg of about 10–30 ms within a region instead of two; **needs a decision**: neighbouring donors see each other's IP address |
| B7 | **Bigger slices:** maintainer nodes hosting long runs of layers; 3-bit quantisation; donors choosing larger shares (06 #60) | Fewer donors per route; fewer hops as shares rise |
| B8 | **Regional cells.** The tracker groups donors into city- or region-sized cells, each holding complete copies of popular models, like a CDN; routes stay in one cell | Every hop is short; backups are close |
| B9 | **Prefill while typing (opt-in).** Open the route and process the prompt as it is typed | Near-instant first token; text leaves the PC before send, so explicit opt-in |
| B10 | **Instant local draft reply (opt-in).** A small local model answers at once, labelled as a draft; verified swarm text replaces it as it arrives | Feels near-local even when the swarm is slow; builds on draft-first downloads |
| B11 | **Swarm-suited models.** Prefer shallower models (layer pruning, ShortGPT-style, about 25% of layers) and models that emit several tokens per pass (multi-token heads, diffusion language models) | Fewer hops per model and more tokens per pass |

## Local mode speed

Most people run models locally, so local wins reach the most users. These
change only how llama.cpp uses the user's own hardware; Local mode stays
off the network.

| # | Change | Effect |
|---|---|---|
| L1 | **MoE experts in RAM, attention on the GPU** (llama.cpp `--n-cpu-moe`); check whether `--fit` already places experts this way | Large MoE models usable on 4–8 GB cards; on a 4 GB card with 16 GB RAM, gpt-oss-20b at roughly 10–20 tokens/s against a few on CPU |
| L2 | **Local speculative decoding** with a small draft model from the catalog | 1.5–2.5× faster replies on the same hardware |
| L3 | **Flash attention and a quantised KV cache** | More context in VRAM, so more layers stay on the GPU |

Automatic GPU offload with a CPU fallback shipped first (06 #3). The daemon
sets none of L1–L3 itself; it leaves placement to llama.cpp's `--fit`.

## How the network knows its capacity

Today:

- Seeders announce each model they hold to the tracker every 30 minutes
  (1 h expiry). `GET /v0/stats` reports only counts: models, peers, nodes,
  route hints.
- Inference donors announce **route hints** per model and stage: coarse
  capability class, memory allowance, context and batch limits, optional
  RTT, bandwidth and queue position, and an expiry. For stage `chain`, signed
  announcements also carry the layer range the donor holds. Requesters fetch
  them per stage when they make a request.
- **Capacity first form (built 23 Dec 2026).** `GET /v0/capacity` counts live
  signed announcements per model: layers covered, whether a route is free
  now, people waiting and an estimated number of donors still needed, plus
  totals of helping, busy, fetching and waiting donor PCs. It identifies no
  donor. Daemons cache it for 15 s at `/api/shared/capacity`; the app shows
  "Ready in Shared mode · may be slow", "Needs N more donors" or
  "Shared mode is full right now, try again soon". There is still no
  tokens/s estimate or per-stage memory/RTT/backup view, and no "tell me
  when ready" option.
- **Automatic layer assignment (built 23 Dec 2026).** On Linux, a Shared
  mode donor with a share above 0 asks `POST /v0/assign` for a run that fits
  its memory, CPU or GPU choice and runtime, verifies the answer against its
  own signed catalogue and limits, downloads only that
  [slice](slice-downloads.md), announces it and renews every 15 s. A
  hand-written `-shared-donor-config` remains for tests and maintainer
  nodes. The app shows what this PC is helping with in `/api/status.help`.
- **Planned routes and waiting line (built 23 Dec 2026).** Requesters call
  `GET /v0/chain`; the tracker returns a route of signed announcements, a
  place in line (at most 20 per model, 2 per address, 5-minute wait), or
  `full` / `no_route` with the estimated donors needed. The daemon verifies
  and streams replies, and the app shows waiting, connecting, partial replies
  and project-server labels. Line priority with priority tokens comes later
  ([12](../../12-identity-reciprocity-credits.md)).
- The tracker still has no speed estimate, so 06 #59 now shows
  "Ready · may be slow" until one exists.
- The full interactive capacity view stays in the app. A small read-only
  public status page is planned for later, once a speed estimate exists;
  public builds have exposed Shared mode since alpha.12
  ([plan](network-status-page.md)). A headless CLI for local and operator
  workflows is planned in [headless-cli](headless-cli.md).

**P6 lab (23 Dec 2026):** three automatic donors on one Linux CPU machine
covered all 36 layers of Qwen3 8B with sparse slices (1,522 / 2,490 / 3,606
MiB against 4,794 MiB full) and matched the full model on 3/3 greedy replies.
Times were 18.7–20.6 s to first text and 3.9–4.0 tokens/s; a second chat
waited in line and then answered, and a killed donor left capacity in 45 s
([P6](../../spikes/results/P6.md)). In the follow-up live development rollout,
ordinary volunteer chain stages and maintainer fallback stages served chats
through the public relay, including a requester on another network. A GPU
follow-up passed the same P6 checks on one Linux host with one Vulkan donor
and two CPU donors (GPU maximum 35 °C); cross-host GPU stages have since run
through the public relay ([P7](../../spikes/results/P7-chain-guessing.md)) and
MoE models in the lab ([moe-pipeline](moe-pipeline.md)). A Qwen3 8B chain also
ran through the daemon's Shared chat path with two GPUs on different
hosts, automatic slices, a test tracker and the public relay; draft guessing
matched text with it off and cut decode time 1.3–2.2 times. MoE models
through the whole app,
and contexts over 8,192 tokens, remain open.

Live tracker on 23 Dec 2026: 10 models seeded; Qwen3 8B has ordinary and
maintainer chain route hints, and the development rollout has shown full
coverage with a free route while donors are connected. Capacity fluctuates
with donor sessions; the app reads the live `/api/shared/capacity` view. The
assignment-enabled rollout is live, and public builds use it from
alpha.12 (06 #66).

## Capacity: changes

| # | Change | Effect |
|---|---|---|
| C1 | **Capacity map** on the tracker: per model and stage, donors covering it, backups, memory, median RTT; whether a full route exists; an estimated tokens/s. Public in aggregate only. **Built first form:** layer coverage, free route, waiting and needed with aggregate donor states; speed/memory/RTT estimates still open | Requesters and the app see whether a model is usable in Shared mode before asking |
| C2 | **Automatic slice assignment (first).** A donor reports its coarse class and share; the tracker suggests the least-covered stage that fits ("rarest stage first", like rarest-first tiles); the donor fetches that slice from the mirror or peers, verifies it, serves it and seeds it to other donors. The donor's governor still decides admission. Shared mode stops seeding the user's whole models, and the app shows "donating" only while a slice is hosted (06 #46). **Built:** layer-run assignment from memory/share with sparse slices and no donor configuration file; mirror/peer seeding of slices is not built | Shared mode in the app donates compute, as intended |
| C3 | **CPU donors first for MoE.** A default 2 GiB RAM share holds 2–5 GLM layers; most PCs can give it. GPUs add speed, not reach | Capacity without GPU owners |
| C4 | **Maintainer nodes fill gaps.** Capped CPU maintainer nodes (06 #45) host stages the swarm leaves uncovered, labelled as project servers | A route exists from day one |
| C5 | **Smaller slices.** 4-bit weights, lower GPU runtime overhead ([moe-pipeline](moe-pipeline.md) W2, W6) | More layers per donor, fewer hops |
| C6 | **Batching (S10)** | One slice serves several requesters at once |
| C7 | **"Share my downloads" in both modes** with a share ratio and contribution tiers (06 #47, #48) | More whole-model seeders; less load on the mirror |

## Testing without dozens of GPUs

- **Many donor processes per machine.** Each donor process has its own state
  directory and governor envelope; the lab already ran 11 donor processes
  on two hosts. GLM-4.7-Flash on CPU at default shares needs about 12
  donors (24 with backups): a few machines with enough RAM, no GPUs.
- **Home links emulated.** The S1 network lab (`tc netem` profiles N1–N6)
  gives each donor process its own RTT, bandwidth and loss on one host.
- **GPUs only for GPU checks.** The local GTX 1080 and GTX 1050, plus at
  most one remote GPU, cover GPU slices, overhead and VRAM caps.
- **Real homes last.** Volunteers come after S1–S5 and C1–C2 land, to
  measure what emulation cannot.

## Order of work

1. S0 timing, then S1, S11 and S5 (re-run P3n to measure),
   then S7 with prompt-lookup drafts, since it multiplies every later gain.
2. Local mode L1–L3.
3. ~~C2 automatic slice assignment with the app's Shared mode switch
   (06 #46), then the C1 capacity map.~~ Done in first form (23 Dec 2026,
   [P6](../../spikes/results/P6.md)); next is a speed estimate, then
   maintainer nodes and slice seeding.
4. S4 and S2, then S3 with the B5 ring loop (relay and protocol changes;
   09 and 08 updates); decide B6.
5. B1 tree verification and B4 overlapping passes, with the B3 drafter
   near the route.
6. As the network grows: S8 and B8 regional cells; B7 bigger slices
   and the idle boost (06 #49).
7. C7 "Share my downloads" with share ratio and contribution score; B9 and
   B10 as opt-in app features; B11 when choosing Shared mode models.
8. MoE work packages from [moe-pipeline](moe-pipeline.md) in parallel,
   measured with the emulated lab (W7 follows S7 and B1).

Decisions needed before building: B6 (donors see neighbours' IP addresses)
and B9 (text leaves before send).
