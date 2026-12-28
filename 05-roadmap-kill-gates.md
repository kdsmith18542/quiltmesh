# Roadmap and Kill Gates

Audience: ordinary people on home PCs, laptops and home connections
behind NAT, not institutions. Every gate is judged on that audience.

Each phase has gates that can kill or reshape the project; a phase
starts only on the previous gate's evidence. Numbers are starting
targets from [06](06-decisions.md); a changed number is recorded there
with the evidence. Detailed evidence lives in
[spikes/results/](spikes/results/); this page keeps status only.

- **v1 = Phases 0–2:** download, Local inference, opt-in Shared mode
  seeding.
- **v2 = Phase 3:** Shared mode inference. Volunteer donors run only
  pipeline slices within their chosen share (06 #60), with capped CPU-only maintainer
  nodes as a fallback; DeepSeek-class MoE is the long-term target (06 #45).

Released: [v0.1.0-alpha.11](https://github.com/kdsmith18542/quiltmesh/releases/tag/v0.1.0-alpha.11)
(unsigned installers; public builds keep Shared inference off).

## Pre-Phase 0 — Stack spikes

Specs: [07-phase0-spikes.md](07-phase0-spikes.md). Gate: each spike
passes or its named fallback is adopted.

| Spike | Status | Open |
|---|---|---|
| S1 tile transfer over iroh | partial pass ([S1](spikes/results/S1.md)) | loss+jitter Wi-Fi retest, symmetric/double NAT, volunteers, Windows/macOS |
| S2 HTTPS fallback and mirror | pass ([S2](spikes/results/S2.md)) | week-long allowlist re-check, more networks |
| S3 Go daemon ↔ iroh sidecar | pass on Linux, macOS, Windows ([S3](spikes/results/S3.md)) | — |
| S4 signed install | not started | code-signing certificates |
| S5 sandboxed daemon | pass on Linux, Windows, macOS ([S5](spikes/results/S5.md)) | macOS seeding speed on real hardware |
| S6 `llama-server` locked to the daemon | pass on Linux ([S6](spikes/results/S6.md)) | Windows, lifecycle |
| S7 transparency log | pass, Ed25519-in-log path ([S7](spikes/results/S7.md)) | — |
| S8 tiler and GGUF validator | pass with carry-overs ([S8](spikes/results/S8.md)) | 24 h fuzz, real split files |

## Phase 0 — Manifest and tile fetch

Signed manifests, one-click Local inference with verified HTTPS/mirror
download; Shared mode adds peer-assisted fetch and opt-in seeding.

- Never slower than plain download: Shared mode with peers + HTTPS
  completes in ≤1.1× a direct HTTPS download, on every test network.
- Peers help: with ≥5 home seeders at default caps and HTTPS off, the
  download reaches ≥80% of what the seeders may send.
- Hostile networks: with UDP and BitTorrent blocked, HTTPS still meets
  the first gate.
- 7B 4-bit first token ≤5 s after download on a mid-range Windows PC
  with an SSD. **Met with the file cached** (3.0 s first request;
  [W1](spikes/results/W1.md)); generation too slow on a 4 GiB card.
- ≥4 of 5 non-technical users install and run a model unaided. A fresh
  install is Local inference only: no peers, tracker, listener or
  donation until Shared mode is turned on.

## Phase 1 — Compiler and progressive run

Hardware profiler, cost model, quant choice, draft-first start, and the
Model requests page ([10](10-model-catalogue-and-requests.md)).

- Compiler predicts TPOT within 20% on 3 home machines incl. a budget
  laptop. **Two machines, three configs inside 20%**
  ([W1](spikes/results/W1.md), [W2](spikes/results/W2.md)); budget
  laptop still needed.
- Chosen quant ≤3 pp below full precision on the fixed eval suite
  (SPEC §12); ≤10% hard ceiling. Not measured yet.
- Draft-first first useful token ≤30% of full download. **Pass: 18.8%
  CPU, 16.0% Vulkan, 15.1% CUDA** ([PH1](spikes/results/PH1.md)).
- Progressive acquisition ends fully local without user action. **Pass,
  including resume after a restart** ([PH1](spikes/results/PH1.md)).
- Adapter-style fine-tune update downloads ≤25% of full size with the
  base present. Not measured yet.

## Phase 2 — Governor and the Local/Shared switch

Watchdog, OS caps, fail-closed leases, GPU duty cycle, meters and the
mode switch ([11](11-resource-governor-design.md),
[12](12-identity-reciprocity-credits.md)). Local inference never
donates; Shared mode is an explicit opt-in with sliding-window caps.
Shared mode donates assigned slices, not the user's model files (06 #46);
public alpha builds seed downloaded models and keep Shared inference off;
development builds can serve Shared chains.
Seeding becomes a separate "Share my downloads" switch in both modes,
with a share ratio and contribution tiers in the app (06 #47, #48).

- Foreground degradation <5% and zero VRAM-pressure events on a gaming
  PC, a budget laptop and a MacBook. One PC profiled
  ([W1](spikes/results/W1.md)); GPU requests fail closed when the
  executor holds no GPU.
- Red team per layer (03 kill gate): executor, daemon, GUI script, web
  page, malicious model, mode boundary.
- ≥4 of 5 non-technical users explain Local vs Shared, how to leave
  Shared mode, and that donors can read what they compute.

## Phase 3 — Shared mode inference (v2)

Protocol: [09](09-shared-inference-routing.md); relays:
[13](13-relay-operator-runbook.md). Shared mode donors can read what they
compute; private network mode runs only on attested confidential hardware.

### 3a — Maintainer fallback and small-model slices

Until the swarm can form a slice pipeline, a request may fall back to a
certified maintainer node (CPU-only, 25% cap, sandboxed).

- Spike first: verify a confidential VM + GPU attestation and bind the
  session key to it.
- With ≥20 donors in one region, measure p75 first token and token rate
  at default caps; set the pass line from the spike.
- Spot audits catch 100% of wrong-model or garbage donors within 20
  requests.
- Queue fairness and per-identity limits hold under scripted
  freeloading; donor duty windows stay in bounds.
- ≥4 of 5 users say correctly who can read each kind of answer.
- A donor learns no requester IP, stable key or account (packet
  capture); audits look like real requests.
- Private network mode never falls back to Shared mode silently.

### 3b — Pipeline across donors

Stage/expert slices sized to each donor's cap, coordinated by the
requester over iroh. New slice work runs on ggml layer ranges as stage
chains (06 #50, [design](docs/design/skippy-chain.md)); a three-donor run on
one machine matched unsplit output
([T1-S2](spikes/results/T1-S2-chain.md)). A donor with a layer range
downloads only its [slice](docs/design/slice-downloads.md). The tracker
assigns layers, proposes donors, keeps a waiting line and reports capacity
([design](docs/design/shared-mode-assignment.md)); daemon donors follow it
automatically, and the daemon and app request and stream planned chains.
Public builds keep Shared inference off unless development settings are used.

**P6 lab (23 Dec 2026, CPU, one Linux machine):
[P6](spikes/results/P6.md).** Three donors with no configuration files
(10/15/20% shares; sparse slices 1,522 / 2,490 / 3,606 MiB against a
4,794 MiB full file) covered all 36 layers of Qwen3 8B. A requester with no
model file matched the full model on 3/3 greedy replies, waiting
18.7–20.6 s for first text at about 3.9–4.0 tokens/s. A simultaneous chat
waited in line at position 1, then answered. Killing a donor with unique
layers was reflected in capacity in 45 s. A follow-up live development
rollout exercised the public relay and cross-network asking: ordinary
volunteer stages and maintainer fallback stages served chats, with
ordinary-donor labels on the volunteer route and project-server labels on the
maintainer route. A GPU follow-up on one Linux host with one Vulkan donor and
two CPU donors passed the same P6 checks, with GPU maximum 35 °C. A warm-stage
follow-up on a remote CPU-only Linux host kept stage workers loaded between
replies, passed the same checks, and reduced first-text time from about 38 s
on the first reply to about 11 s on warm replies. Not covered by P6: cross-host
GPU chains, Windows/macOS donors, long context, MoE models or the speed
targets. Three GPUs on separate hosts have since run a chain through the public
relay ([P7](spikes/results/P7-chain-guessing.md#three-gpus-through-the-relay)),
and two MoE models have run as chains in the lab
([moe-pipeline](docs/design/moe-pipeline.md)). A Qwen3 8B chain has also run
through the daemon's Shared chat path on two remote GPUs with automatic
slices, a test tracker and the public relay; draft guessing cut decode time
1.3–2.2 times there. Three Windows donors running the installed app have
covered the whole model and answered through the public tracker and relay
([skippy-chain](docs/design/skippy-chain.md)).

Earlier lab results: real
Qwen3 0.6B in 9 ONNX stages
matching the reference across relay donors up to a 512-slot cache
([P3b](spikes/results/P3b.md)–[P3k](spikes/results/P3k.md)), sandboxed
stage helpers on all three OSes ([P3d](spikes/results/P3d.md),
[P3o](spikes/results/P3o.md)), GPU providers
([P3l](spikes/results/P3l.md), [P3m](spikes/results/P3m.md)).

- Pipeline throughput across ≥4 home donors at default caps; a model too
  big for any single machine completes correctly. **Lab: 0.107–0.116
  tokens/s** on two and five hosts ([P3e](spikes/results/P3e.md),
  [P3n](spikes/results/P3n.md)); pass line ≥0.10 for this pipeline. ≥4
  home networks still required.
- A node killed mid-generation resumes in <10 s. **Lab: 6.2–6.9 s**
  ([P3e](spikes/results/P3e.md), [P3n](spikes/results/P3n.md)).
- Spot-check overhead ≤5% and garbage stages caught within 20 leases.
  **2.5% overhead; injected garbage caught and voided**
  ([P3f](spikes/results/P3f.md), [P3g](spikes/results/P3g.md)).
- Donor retention ≥20% at day 30; tail-model availability ≥50% without
  HTTPS.
- Sybil cost exceeds the value extractable in priority.
- Stretch: a DeepSeek-class MoE runs through a warm pipeline, starting
  with GLM-4.7-Flash from the catalog (`deepseek2` architecture; plan and
  donor counts in [moe-pipeline](docs/design/moe-pipeline.md)).

GPU stage helpers are registered with the governor's GPU monitor for
each execution: measured busy time counts against the GPU duty cap and
the helper is killed over the VRAM cap; real Qwen3 CUDA slices pass under
the monitor on a GTX 1080 ([P3p](spikes/results/P3p.md)). Open: real
DeepSeek-class partition measurements, long-context state beyond 512 slots, volunteer
diversity, a measured speed estimate
([speed-and-capacity](docs/design/speed-and-capacity.md)). Non-gating follow-ups:
[context-state-economics](docs/design/context-state-economics.md).

## Phase 4 — Sustainability

Optional paid features may follow once v1 has users. Commitments: no
tracking ads, and the free Shared mode must pass its own gates with
every paid or boosted node switched off.

## Embedding models

Local and Shared vector embeddings, both in the app; Shared runs on a project
server as a trial
([design](docs/design/embedding-models.md), 06 #44, SPEC §10.4).

- Cosine ≥0.999 against the reference. **Pass** ([E1](spikes/results/E1.md)).
- Vectors never logged or exported without user action. **Pass** (tests).
- Shared: warning covers embeddings, alternate-donor spot check,
  metadata-only receipts. **Built; cross-host checks pass**
  ([EP1](spikes/results/EP1.md), [EP2](spikes/results/EP2.md)); a
  cross-host garbage-injection run is open.

## Standing risks

Upstream hosts change terms or rate limits (the mirror mitigates);
seed health; Shared mode privacy limits and the cost of private
capacity; abuse and moderation; relay costs; home bandwidth for full
DeepSeek-class MoE; float nondeterminism limits verification to spot
checks; code-signing friction for a new publisher.
