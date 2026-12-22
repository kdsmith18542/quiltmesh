# Roadmap and Kill Gates

Audience (17 Dec 2026): ordinary people on home PCs, laptops
and home connections/NAT — not institutions. Every gate is judged on
that audience.

Phased spikes; each gate can kill or reshape the project. No phase
starts on vibes — previous gate evidence required. Numbers are
starting targets (06); a changed number is recorded in 06 with the
evidence that changed it.

**v1 = Phases 0–2** (download, Local inference, opt-in Shared mode
seeding — useful on its own).
**v2 = Phase 3** (Shared mode inference: slice pipelines across donors
within their 10% caps, with capped CPU-only maintainer nodes as a
fallback; DeepSeek-class MoE is the long-term target; 06 #45). Phase 4 monetization can start once v1 has users.

## Pre-Phase 0 — Specs and stack spikes
Full spike specs, test lab and calendar: [07-phase0-spikes.md](07-phase0-spikes.md).
- Protocol spec — draft in [SPEC.md](SPEC.md); close its open items.
- Spike: tile transfer over iroh — iroh-blobs vs a small custom tile
  protocol. Measure throughput, direct-path % on real home NATs,
  time-to-first-byte, and behaviour on networks that block UDP.
  **S1: partial pass** — own protocol chosen; N6 loss+jitter
  real-Wi-Fi retest, symmetric/double NAT, volunteers, Windows/macOS,
  fixed-port mapping and selected-path monitoring open
  ([results](spikes/results/S1.md)).
- Spike: HTTPS fallback — range requests to the upstream host
  (Hugging Face) for tile-sized ranges: speed, rate limits, terms of
  use; project mirror (a project server, 06 #12).
  **S2: pass** on one connection; week-long allowlist re-check,
  other networks/volunteers, Hugging Face egress question and public
  mirror TLS/hostname open ([results](spikes/results/S2.md)).
- Spike: Go daemon ↔ iroh sidecar over local IPC writing verified tiles
  straight into the store (if painful, switch to all-Rust daemon, 06 #3).
  **S3: pass** on Linux, macOS, Windows ([results](spikes/results/S3.md)).
- Spike: Tauri v2 + sidecars signed/notarized on Windows and macOS;
  SmartScreen behaviour for a new publisher. **S4: not started** (code-signing certificates must be ordered first; lead time is outside the spike).
- Spike: governor launches the daemon inside a Job Object +
  AppContainer (Windows) / cgroup + Landlock (Linux) / App Sandbox
  (macOS) and iroh, the tile store and GPU access still work.
  **S5: pass on Linux** (UDP/listen-address gaps recorded); **Windows:
  pass**: isolation and caps hold, sandboxed seeding to another machine
  works, the API moves to a named pipe; **macOS: pass** with
  governor-enforced caps (sandboxed seeding about half speed on CI,
  to be measured on real hardware)
  ([results](spikes/results/S5.md)).
- Spike: `llama-server` over a Unix socket / named pipe; otherwise
  loopback random port + API key behind the daemon.
  **S6: pass on Linux**; Windows, other browsers, lifecycle handling
  open; same-user boundary closed on Linux by S5 ([results](spikes/results/S6.md)).
- Spike: public Sigstore Rekor accepts our manifest/release entries
  (else run a small own log). **S7: pass on the Ed25519-in-log path**
  (Rekor accepts a DSSE entry with a PEM PKIX Ed25519 verifier; the hybrid
  ML-DSA-65 signature stays local and is verified offline;
  [results](spikes/results/S7.md)).
- Spike: tiler cuts real GGUF files deterministically; strict GGUF
  validator survives fuzzing. **S8: pass with carry-overs** (24h fuzz,
  real split files, per-model expert group size; hostile files in the
  sandbox closed 22 Dec: 37/37 rejected by sandboxed `llama-server`)
  ([results](spikes/results/S8.md)); 8 real starter-line
  MoE GGUFs tiled and all 8 load/generation smokes recorded ([details](spikes/results/S8.md#starter-line-loadgeneration-smoke-21-dec-2026)).
- Gate: each spike passes or the named fallback is adopted.

## Phase 0 — Consumer manifest + tile fetch prototype
Signed manifest for one popular Apache/MIT GGUF model family, one-click
Local inference for non-technical users on home connections/NAT, with
verified HTTPS/mirror download. Shared mode adds peer-assisted tile
fetch and opt-in seeding on top. No compiler yet: whole-model fetch,
then run.
- Gate: never slower than plain download — in Shared mode with peers +
  HTTPS fallback, completion time ≤1.1× a direct HTTPS download from
  the upstream host, on every network in the test mix.
- Gate: peers help — in Shared mode with ≥5 home seeders at default
  caps and HTTPS disabled, the download reaches ≥80% of what those
  seeders are allowed to send (sum of their capped upload, or the
  user's downstream if lower). This tests the protocol, not the caps:
  at the 10% cap, 5 cable seeders can only supply ~3% of a 300 Mbit/s
  line (S1, 06 #22), so raw speed comes from many seeders plus HTTPS.
- Gate: works on hostile networks — a network blocking UDP and all
  BitTorrent traffic still completes via HTTPS with the first gate's
  numbers.
- Gate: 7B 4-bit model first token ≤5 s after the download completes
  on a mid-range Windows PC with an SSD (or with the file still in the
  OS cache; S1 measured ~28 s to load 5 GB from a cold HDD).
  **Evidence (21 Dec 2026):** `qwen3-8b-q4km` (4.68 GiB Q4_K_M) on the
  profiled Windows PC (i5-4690K / 16 GB / GTX 1050 Ti 4 GiB / NVMe):
  model load ~6 s from OS cache, first token **3.0 s** (first request)
  and **1.2 s** (subsequent) — inside the 5 s gate with the file cached.
  Counting model load in the same window gives ~9 s. Generation is only
  ~2 t/s (the 4 GiB card cannot hold the 4.68 GiB model), so the
  conversational target for 7–8B is not met on this hardware
  (`spikes/results/W1.md`).
- Gate: non-technical user installs and runs a model unaided
  (usability test, ≥4 of 5 participants). Fresh install is Local
  inference: no peer transfer, tracker traffic, donor listener or port
  mapping and no donation until Shared mode is explicitly enabled.
  Home-LAN sharing is a Shared mode bonus, not a gate.

## Phase 1 — Compiler + local/progressive run
Hardware profiler, cost model, quant choice, draft-first start. Add the
Model requests page (submit/vote; advisory; maintainer review before
tiling/signing; no arbitrary uploads, 06 #35 and
[10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md)).
- Gate: compiler predicts TPOT within 20% on 3 heterogeneous home
  machines (incl. a budget laptop). **Evidence (21 Dec 2026):** two real
  machines / three device configurations all inside 20%
  (`spikes/results/W1.md`, `W2.md`): i5-4690K 4-core CPU +5.9%, Azure
  Xeon 8370C 2-core VM CPU -15.2%, GTX 1050 Ti GPU -2.7%. A third
  physical machine (budget laptop) is still required before the gate is
  claimed as passed.
- Gate: picks a quant whose quality is ≤3pp below the full-precision
  model on the fixed eval suite (SPEC §12: perplexity on a fixed text
  set + MMLU subset + GSM8K + IFEval); ≤10% is the hard ceiling.
- Gate: draft-first time-to-first-useful-token ≤30% of full download.
  **Built (22 Dec 2026):** the daemon downloads the compiler's draft first
  (Qwen3 0.6B for Qwen3 8B, gpt-oss 20B for gpt-oss 120B), chat answers on
  it with every reply labelled, and switches to the full model on its own
  (`internal/api/progressive.go`, app chat/model views). Size-only ratio for
  the Qwen3 pair is 0.64 GB / 5.03 GB = 12.7%.
  **Measured (21 Dec 2026), passes:** real daemon, fresh state, Qwen3 8B
  Q4_K_M from the project mirror over HTTPS (~400 Mbit/s), CPU-only
  `llama-server` b13559. Draft ready 14.0 s after the download request,
  first useful token from the draft at 19.2 s (reply labelled as the
  Qwen3 0.6B draft); the full model then took 101.8 s. Ratio 19.2 / 101.8 =
  **18.8%** (gate ≤30%). The ratio includes draft load and first-token
  time, so it is above the size-only 12.7%; on slower links download time
  dominates and the ratio moves toward 12.7%.
  Same files and machine, draft load to first token by backend (GTX 1080,
  `-gpu`): CPU 4.1 s, Vulkan (b13465) 2.3 s, CUDA 12.4 (b12845) 1.4 s.
  With the measured 14.0 s draft download and 101.8 s full download that
  gives 16.0% on Vulkan and 15.1% on CUDA. Backend throughput on the same
  card is in S6.
- Gate: progressive acquisition completes — a model first run in
  draft mode ends up fully local without user action.
  **Built:** the pending plan is persisted and resumed after a restart
  (unless the user paused it) and clears when the full model is local
  (`TestProgressiveDraftFirstLifecycle`, `TestProgressivePauseCancelAndResume`).
  **Measured (21 Dec 2026), passes:** in the run above chat switched to the
  full Qwen3 8B on its own once it was local, and the pending plan cleared.
  In a second run the daemon was stopped with the full download at 20.4%
  and started again with no download request: it resumed from the 5
  journaled tiles (11.0%; tiles still in flight were fetched again) and
  finished, and the plan cleared. That run found scratch files of the
  in-flight tiles left behind (~0.5 GB); they are now removed when a run
  restarts.
- Gate: fine-tune/version update downloads ≤25% of full size with the
  base present, for adapter-style fine-tunes (full fine-tunes change
  every layer and are honestly a full download).

## Phase 2 — Governor + Local inference / Shared mode switch
Watchdog, OS caps, lease-based fail-closed, GPU duty cycle, meters,
Local inference / Shared mode switch (detailed spec/work packages in
[11-resource-governor-design.md](11-resource-governor-design.md); identity,
pairwise reciprocity and receipts in
[12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md)). Local inference is private and
never donates; Shared mode is an explicit opt-in with per-resource
toggles and caps that are sliding-window duty ceilings with bounded
bursts and foreground eviction (06 #33/#34). Donation in v1 = seeding
tiles (+ spot-check CPU later); storage/cache and seeding are separate
opt-ins (06 #28). No donor-served model inference in v1 (06 #29).
- Gate: foreground degradation <5%, zero VRAM-pressure events on a
  mid-range Windows gaming PC, a budget Windows laptop and a MacBook.
  **Evidence (21 Dec 2026):** one mid-range Windows gaming PC profiled
  (`spikes/results/W1.md`); the daemon now fails closed when GPU is
  requested but the executor holds no GPU compute resources (the
  silent CPU fallback llama.cpp exhibits with a missing CUDA runtime,
  first seen on that PC).
- Gate: red-team, per layer (full criteria in 03 Kill gate) —
  compromised executor: cap holds (Windows/Linux), overshoot ≤2.5 s
  per incident (macOS); compromised daemon: can't raise the cap,
  escape its sandbox/OS limits, or run uncapped inference without the
  user present; injected GUI script: can't raise caps or enable Shared
  work; web page: can't reach `llama-server` or the daemon API; malicious
  signed model: fuzzed headers rejected, planted exploit stays sandboxed;
  mode boundary: Local inference opens no listener/mapping/tracker
  announce and switching to Local stops Shared work/leases/listeners.
- Gate: plain-language usability test — ≥4 of 5 non-technical users
  correctly explain Local inference vs Shared mode, how to leave Shared
  mode, and that Shared mode donors can read what they compute.

## Phase 3 — Shared mode inference (v2)
Shared mode serves inference to users who don't download or run models
locally, in two routes (06 #30/#33/#34; protocol/warm-route design
[09-shared-inference-routing.md](09-shared-inference-routing.md); relay
operations [13-relay-operator-runbook.md](13-relay-operator-runbook.md)).
Legal review first (06 #10).
Requesters need no local model; ordinary donors run only in Shared
mode with the donor-readable warning, while private network mode runs
only on attested confidential hardware (boost/premium/rare donors;
06 #32).

### 3a — Maintainer fallback and small-model slices
Volunteer donors never load a whole model (06 #45). Until the swarm can
form a slice pipeline for a model, a Shared mode request may fall back to
a certified maintainer node: CPU-only, capped at 25% CPU and RAM, running
a small model in sandboxed `llama-server`, or filling a missing pipeline
slice. Tokens stream back over iroh. Queue, portable receipts, spot
audits, trust labels. Ordinary donors run with the SPEC §10.2 Shared
mode measures; no silent downgrade from private network mode. All other
models use 3b. Premium ad-backed inference servers come after launch.
- Spike first: client verifies a confidential-VM + GPU attestation
  against a logged image digest and binds the session key to it;
  measure the speed cost against the same GPU without it.
- Gate: in Shared mode, with ≥20 opted-in donors in one region, measure
  first-token and sustained token rate at the 75th percentile under
  the default 10% caps; set the pass line from the spike's measured
  achievable rate (no full-GPU-speed assumption). Premium and
  private-network nodes (after launch) must meet a conversational
  target: first token ≤10 s and ≥10 tokens/s for a 7–8B model at the
  75th percentile, with at least one attested node in a region. CPU-only
  maintainer nodes at a 25% cap are not expected to meet it.
- Gate: spot audits catch 100% of injected wrong-model or garbage
  donors within 20 requests each.
- Gate: queue fairness and per-identity rate limits hold under a
  scripted freeloading load; donors' duty windows/bursts stay within
  declared bounds and foreground eviction works.
- Gate: the trust label test — ≥4 of 5 non-technical users correctly
  say who can read a Local inference chat, a Shared mode answer and a
  private-network answer.
- Gate: a donor in Shared mode learns no IP address, stable key or
  account for any requester (packet capture on a test donor); audit
  requests are indistinguishable from real ones; canary audits catch a
  scripted leaking donor (after-the-fact deterrence, not prevention).
- Gate: private network mode never falls back to Shared mode without
  the user choosing it.

### 3b — Pipeline across donors (DeepSeek-class and oversized models)
ONNX stage executor, requester-coordinated warm-route pipeline over
iroh; each donor holds only stage/expert slices sized to its RAM/VRAM
cap (and disk/cache opt-in). The requester downloads and runs nothing
locally. Stage work is eligible Shared mode inference for models
requested by the network (general label by default), not arbitrary
workloads; per-model donor allowlists are an open policy question
(06 #29). Shared mode stages use the SPEC §10.2 warning/measures;
private-network stages run only on attested confidential hardware.
- Spike first: ONNX Runtime stage executor runs one signed subgraph
  with explicit hidden-state + KV tensors, matching full-model output
  within tolerance. **Status (19 Dec 2026):** the single-tensor CPU
  boundary exists (`internal/onnx` strict graph policy,
  `internal/stageexec` verified stage binding/stdio framing,
  `cmd/qm-stage-exec` ONNX Runtime helper, governed
  `-shared-donor-config` stage donor and real-daemon TLS relay test with
  receipts/canary checks, including chunked tensors >1 MiB up to the 256 MiB
  stage cap (including a >16 MiB real-daemon tensor and a >64 MiB resumable
  relay transfer), a branching
  multi-input/multi-output stage DAG with a real
  daemon join stage, and descriptor-driven synthetic MoE expert-group
  routing/fan-out/combine with per-stage receipts, metadata checkpoint refs
  + retry/recompute on stage donor churn, and explicit fixed-shape
  hidden/KV `states` bindings carried across requester-driven decode steps).
  **Real-model status (21 Dec 2026):** Qwen3 0.6B was exported into 9 ONNX
  stage slices (embed, seven 4-layer slices, tied lm_head) with external
  weights and ran through the real `qm-stage-exec` helper, 9 distinct relay
  donors, and across two hosts through the project TLS relay with per-stage
  receipts. Final hidden/KV/top-1 outputs matched the S9 GGUF reference
  within calibrated tolerances (`spikes/results/P3b.md`). Stateful stage
  graphs with fixed-shape KV-cache/position state bindings then completed 4
  greedy decode steps across 9 distinct relay donors, matching the S9
  reference tokens `[9707, 9, 2303, 9707]` (`spikes/results/P3c.md`). The
  stateful export was then scaled to `state_len=64`/`max_seq=64` and
  calibrated with a 20-token prompt + 4 decode steps: prefill hidden min
  cosine 0.988480, 56 KV tensors min cosine 0.999326, unwritten cache tail
  zero, and relay decode matched S9 reference `[9, 9707, 198, 9]`
  (`spikes/results/P3h.md`). Scaling again to a 128-slot cache with a
  125-token prompt + 4 decode steps filled **128/128 cache slots** and
  matched S9 reference `[9, 9707, 198, 9]` across 9 distinct relay donors
  (prefill hidden min cosine 0.988480, 56 KV tensors min cosine 0.999243,
  zero prefill tail) (`spikes/results/P3i.md`). A 256-slot cache fully filled
  by a 254-token prompt + 3 decode steps matched S9 `[9, 9707, 198]` across
  9 relay donors with 1 MiB KV state tensors traversing chunked transport;
  hidden min cosine 0.988480, KV min cosine 0.999182, logprob mean 0.0513
  and calibrated longer-context max 0.1648 (limit 0.20 for seq >128)
  (`spikes/results/P3j.md`). A 512-slot cache with a 256-token prompt + 3
  decode steps crossed the 256-token boundary (positions 0–257) and matched
  S9 `[198, 9, 9707]` across 9 relay donors with 2 MiB chunked KV states;
  hidden min cosine 0.988480, KV min cosine 0.999185, logprob mean 0.0562
  and calibrated tail-token max 0.2654 (limit 0.30 for seq >=256)
  (`spikes/results/P3k.md`). A tighter Linux `qm-stage-exec` sandbox
  (Landlock read-only allowlist +
  seccomp denying sockets, writes, child exec, ptrace and admin syscalls)
  passed escape probes and real Qwen3 stage execution (`spikes/results/P3d.md`).
  Windows and macOS stage helpers are confined from outside: a
  zero-capability stage AppContainer plus a one-process Job on Windows, and a
  no-network, no-write, no-fork Seatbelt stage profile on macOS. Under
  `qm-governor` the unconfined governor launches them through a stage
  broker, because Seatbelt cannot nest and an AppContainer cannot start a
  tighter one. Any failure refuses the stage, and the helper verifies its own
  confinement. Escape probes and a real ONNX stage pass inside the sandbox
  on Windows and macOS CI runners (`spikes/results/P3o.md`).
  **Multi-donor lab status (21 Dec 2026):** 11 real donor processes across
  two Linux hosts under default 10% CPU/RAM volunteer envelopes served
  tracker-discovered stateful 4-step Qwen3 0.6B decode requests (9 distinct
  stage donors per request, receipts, exact S9 reference tokens) at a
  measured **0.107 tokens/s** (37.4 s mean per 4-token request), and a
  `SIGKILL` mid-step-2 primary head donor resumed on an alternate donor in
  **6.206 s** (<10 s) with later steps staying on the alternate
  (`spikes/results/P3e.md`). The topology was widened to nine distinct
  stage-donor primaries plus a backup head across five administered hosts
  (two Linux, one home-LAN Windows desktop, two Azure cloud Windows spot VMs) under
  default 10% envelopes: **0.116 tokens/s** for 4-step decode and **6.859 s**
  churn resume on the remote backup head (`spikes/results/P3n.md`). Long-context/large-model state decode beyond
  the 512-slot calibration, real-GPU
  measurements for TensorRT/CoreML/OpenVINO and governed GPU-duty/VRAM
  caps (DirectML was measured on real Windows consumer GPU hardware in
  `spikes/results/P3l.md`; CUDA was measured on a real Linux RTX 3090 in
  `spikes/results/P3m.md`, including the Linux Landlock GPU device-node
  allowlist fix and sandboxed CUDA revalidation; allowlisted providers fail
  closed when the ORT build lacks the EP, no silent CPU fallback), real DeepSeek-class MoE
  partition/placement measurements and target-audience ≥4-home-network
  volunteer diversity remain open; stage spot audits also detected injected
  garbage on an alternate second-host relay donor (`spikes/results/P3f.md`).
- Gate: measure pipeline throughput under default 10% caps across ≥4
  home donors in one region and set the pass line from that spike
  (starting targets are not full-GPU speed). A model too big for any
  single test machine must complete with correct output. **Lab evidence
  (21 Dec 2026):** 11 donor processes across two lab Linux hosts under
  default 10% CPU/RAM caps measured 0.107 tokens/s over 3×4-step stateful
  decode requests (9 distinct donors/request, receipts, reference tokens);
  pass line set at ≥0.10 tokens/s for this Qwen3 0.6B CPU slice pipeline
  (`spikes/results/P3e.md`); a five-host, nine-distinct-donor run measured
  0.116 tokens/s (`spikes/results/P3n.md`). ≥4 distinct home networks/volunteer machines in
  one region remain required before this is claimed on the target audience.
- Gate: node killed mid-generation resumes <10s (recompute path). **Lab
  evidence (21 Dec 2026):** `SIGKILL` of the primary head donor during
  decode step 2 resumed on an alternate donor in **6.206 s**, stayed on it
  for steps 3–4, and matched all four reference tokens
  (`spikes/results/P3e.md`); a five-host run resumed on a remote VPS backup
  head in **6.859 s** with exact tokens and 36 stage receipts
  (`spikes/results/P3n.md`).
- Gate: spot-check overhead ≤5%; spot audits catch 100% of injected
  garbage-stage donors within 20 leases. **Evidence (software):** embed
  spot sampling is 2% of established-donor leases (new-donor window is a
  one-time 20-lease cost) — `TestEmbedSpotSamplingOverheadStaysUnder5Pct`;
  garbage/wrong-model donors fail the embed spot gate in unit tests
  (`TestEmbedSpotCatchesGarbageDonorWithinNewDonorWindow`,
  `TestEmbedSpotCatchesWrongModelDim`). The stage path samples 2% of
  established-donor leases and audits all first 20 leases
  (`TestStageSpotSamplingOverheadStaysUnder5Pct`,
  `TestStageSpotCatchesGarbageDonorWithinNewDonorWindow`), and
  `TestRequestPipelineSharedStageHiddenSpotCheck` replays a real TLS-relay
  pipeline stage on an alternate donor, detects hidden-state divergence and
  voids the lease. **Cross-host real-model evidence (21 Dec 2026):** a
  stateful Qwen3 0.6B four-step decode with 36 real stage leases replayed all
  four `embed` leases to a separate garbage donor process on a second host via
  the external TLS relay; all four failed with `hidden_state_divergence`
  (min cosine -0.005853), all four leases were voided, the replay donor was
  not credited, and request tokens/receipts stayed valid
  (`spikes/results/P3f.md`). **Established-donor real-model overhead
  (21 Dec 2026):** 15 × 4-step requests drove 60 leases per donor across the
  same 9-stage Qwen3 0.6B pipeline; with the default 2% sampler, 9 of 360
  established leases were audited (**2.500% established overhead**, ≤5%
  gate), while all 180 first-window leases and all 9 established samples
  passed real-tensor comparison (`spikes/results/P3g.md`).
- Gate: donor retention ≥20% at day 30 among users who opted in to
  donating (at default caps); tail-model peer availability ≥50%
  without HTTPS fallback (NostrFace ~21% is the failure baseline —
  cite source).
- Gate: Sybil cost > value extractable in priority; queue fairness holds.
- Stretch milestone: a DeepSeek-class MoE model runs through a warm
  pipeline. Start with DeepSeek distills/smaller MoE; prove full
  671B-class MoE first on co-located boost/high-bandwidth nodes, then
  extend to volunteer slices as measurements allow.
- Non-gating context/state follow-ups (after the gates above):
  [docs/design/context-state-economics.md](docs/design/context-state-economics.md)
  tracks KV-state profiling and compact-state experiments, per-envelope
  context/state budgets, verified public-prefix caches on operator mirrors,
  optional app-layer long-document map-reduce/RAG orchestration, and
  operator-tier speculative/aggregation experiments. Existing privacy,
  relay-only, 10%-cap and spot-check rules are unchanged; blanket 5–10%
  auditing, direct P2P inference, DHT discovery, untrusted donor KV
  persistence and global slashing are explicitly not adopted.

## Phase 4 — Monetization
Order (06 #14): static sponsor zone at launch, premium servers 1–3
months after launch (small, funded by sponsor/premium revenue), then
ad-boost last after the farming gate. Premium nodes are
maintainer-hosted; donated capacity serves Shared mode only.
- Gate: premium subscribers × net price ≥ monthly relay + index +
  mirror + signing + update-server costs (compute the subscriber
  number from real costs at Phase 4 start); ads remain supplementary
  and tracking-free.
- Gate: farming test — scripted ad-boost views and Sybil donor farms
  cannot extract premium requests worth more than their cost; ad-boost
  and credit→premium conversion stay off until this passes (identity/
  blind-credit/farming tests in
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md)).
- Gate: Shared mode quality not degraded by premium (charter audit).
- Network boost (06 #31) once revenue exceeds fixed costs, reserve and
  reward pool: egress/seed nodes first (useful from v1), GPU/CPU boost
  nodes once Phase 3 serves inference and for private network mode.
  Gate: the free Shared mode passes its own gates with every boost node
  switched off; published boost report shows queue-time and
  availability gains per dollar.

## Post-v2 — Embedding models (planned, not a v1/v2 gate)

Local + Shared **vector embeddings** for RAG/search/clustering. Catalogue
class `embedding` with signed pooling; Local API first; Shared `embed_*`
messages later. Design:
[docs/design/embedding-models.md](docs/design/embedding-models.md);
decision 06 #44. SPEC §10.4.

- Gate: cosine(Ours, Reference) ≥ 0.999 mean on a fixed sentence set
  (Q8_0 tolerance; see S9). **Evidence (20 Dec 2026): pass** — single-token
  mean 0.999995 and multi-token mean/cls/last/max mean 0.999884, min
  0.999738 (`spikes/results/E1.md`).
- Gate: Local embeddings API never logs or exports vectors without an
  explicit user action; activity is model id / token count / dim only.
  **Evidence:** local `POST /api/embeddings` + Shared APIs return vectors
  only to the loopback caller; receipts/activity metadata-only (tests).
- Gate (when Shared ships): donor-readable warning covers embedding work;
  spot check = alternate-donor re-embed, cosine ≥ 0.999; receipts hold no
  vectors; P5 padding on the sealed vector frame. **Runtime + daemon
  wiring built** (`mode: "embedding"` donor, `ServeEmbedDonor`/`RequestEmbed`
  with queue + sealed `output_dim` frames); the warning covers embedding
  work. Alternate-donor re-embed spot check is implemented
  (`audit.EmbedSpotRuntime`, cosine ≥ 0.999) and passed **cosine 1.0 across
  two independent embed donor hosts** (`spikes/results/EP2.md`). Cross-host
  P-style capture passed 6/6 (`spikes/results/EP1.md`). Garbage/wrong-model
  donors fail the spot gate in unit tests (new-donor window samples the
  first 20 leases); a cross-host garbage-injection run remains open.
- Local + Shared embed runtime built; the **user-facing** gate stays with
  the rest of post-v2 (Phase 3 chat gates first). Depends on nothing in
  v1/v2 except keeping manifest `class` backward compatible (`chat` default).

## Standing risks
HF/Ollama/LM Studio absorb P2P/LAN features; upstream host changes
terms or rate limits for HTTPS fallback (mirror mitigates); seed
health vs listing count; Shared mode privacy limits (donors can read
what they compute) and private-network capacity cost; abuse/liability
for donor-served generation and catalogue moderation; relay costs;
home-swarm bandwidth/latency for full DeepSeek-class MoE; 10% cap vs
bounded-burst inference semantics; float nondeterminism limits
verification to spot-checks, not fraud proofs; consumer-only revenue
(premium must carry the project); Windows code-signing/SmartScreen
friction for a new publisher.
