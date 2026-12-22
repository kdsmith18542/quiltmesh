# Shared mode speed and capacity review

Status: review and plan, 21 Dec 2026. Covers the pipeline (3b) path in
[09](../../09-shared-inference-routing.md), the relay transport, the donor
executor and discovery. MoE specifics are in [moe-pipeline](moe-pipeline.md).

## Where a pipeline hop's time goes today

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
| S7 | **Several tokens per pass** (prompt-lookup drafting, later a small draft with the same tokenizer); rejected positions are overwritten in the KV state | Divides hops per accepted token |
| S8 | **Latency-aware routes.** Route hints already carry `rtt_ms`; order routes so neighbouring slices sit near the same relay | Shorter relay legs |
| S9 | **Chunked prefill sized to the duty burst** | Long prompts do not stall on the 250 ms burst |
| S10 | **Batch across requesters at each donor** | More tokens per second per donor (throughput, not single-user latency) |

Rough target after S1–S5, not measured: about 30–60 ms per hop (one donor
round trip to the relay plus a few milliseconds of compute for a GLM
layer). A 10–46-hop route is then roughly 0.5–3 s per token, and S7 brings
it toward 1 token/s or better.

## How the network knows its capacity

Today:

- Seeders announce each model they hold to the tracker every 30 minutes
  (1 h expiry). `GET /v0/stats` reports only counts: models, peers, nodes,
  route hints.
- Inference donors announce **route hints** per model and stage: coarse
  capability class, memory allowance, context and batch limits, optional
  RTT, bandwidth and queue position, and an expiry. Requesters fetch them
  per stage when they make a request.
- Nothing adds these up. There is no per-model view of which stages are
  covered, by how many donors, or what speed a route could reach. A
  requester finds out a stage is missing only when its request fails.
- **Donors do not get slices automatically.** An inference donor needs a
  hand-written `-shared-donor-config` naming its model and stage. The app
  cannot donate inference: in Shared mode it seeds the models the user
  downloaded and reports "donating", which is not what Shared mode is for
  (06 #46).

Live tracker on 21 Dec 2026: 10 models seeded by one node (the project
seeder), no inference route hints.

## Capacity: changes

| # | Change | Effect |
|---|---|---|
| C1 | **Capacity map** on the tracker: per model and stage, donors covering it, backups, memory, median RTT; whether a full route exists; an estimated tokens/s. Public in aggregate only | Requesters and the app see whether a model is usable in Shared mode before asking |
| C2 | **Automatic slice assignment (first).** A donor reports its coarse class and share; the tracker suggests the least-covered stage that fits ("rarest stage first", like rarest-first tiles); the donor fetches that slice from the mirror or peers, verifies it, serves it and seeds it to other donors. The donor's governor still decides admission. Shared mode stops seeding the user's whole models, and the app shows "donating" only while a slice is hosted (06 #46) | Shared mode in the app donates compute, as intended |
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
  most one rented GPU, cover GPU slices, overhead and VRAM caps.
- **Real homes last.** Volunteers come after S1–S5 and C1–C2 land, to
  measure what emulation cannot.

## Order of work

1. S0 timing, then S1 and S5 (small, local changes; re-run P3n to measure).
2. S4 and S2, then S3 (relay and protocol changes; 09 and 08 updates).
3. C2 automatic slice assignment with the app's Shared mode switch
   (06 #46), then the C1 capacity map.
4. C7: the "Share my downloads" switch in both modes, share ratio and
   contribution score in the app; Shared queue priority tokens after.
5. MoE work packages from [moe-pipeline](moe-pipeline.md) in parallel,
   measured with the emulated lab.
6. S7 multi-token passes once a real MoE route runs.
