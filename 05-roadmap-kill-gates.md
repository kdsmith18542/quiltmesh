# Roadmap and Kill Gates

Audience (17 Dec 2026): ordinary people on home PCs, laptops
and home connections/NAT — not institutions. Every gate is judged on
that audience.

Phased spikes; each gate can kill or reshape the project. No phase
starts on vibes — previous gate evidence required. Numbers are
starting targets (06); a changed number is recorded in 06 with the
evidence that changed it.

**v1 = Phases 0–2** (download, run, share — useful on its own).
**v2 = Phase 3** (public network inference: whole-model routing, then
pipelines for models too big for one donor). Phase 4 monetization
can start once v1 has users.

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
  use; project mirror (now the dedicated server, 06 #12).
  **S2: pass** on one connection; week-long allowlist re-check,
  other networks/volunteers, Hugging Face egress question and public
  mirror TLS/hostname open ([results](spikes/results/S2.md)).
- Spike: Go daemon ↔ iroh sidecar over local IPC writing verified tiles
  straight into the store (if painful, switch to all-Rust daemon, 06 #3).
  **S3: pass** on Linux, macOS, Windows ([results](spikes/results/S3.md)).
- Spike: Tauri v2 + sidecars signed/notarized on Windows and macOS;
  SmartScreen behaviour for a new publisher. **S4: not started.**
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
  (else run a small own log). **S7: not started** (requires
  maintainer approval: public, permanent entries).
- Spike: tiler cuts real GGUF files deterministically; strict GGUF
  validator survives fuzzing. **S8: pass with carry-overs** (24h fuzz,
  wider real-file sample incl. MoE/split, expert grouping, hostile files
  in the S5 sandbox) ([results](spikes/results/S8.md)).
- Gate: each spike passes or the named fallback is adopted.

## Phase 0 — Consumer manifest + tile fetch prototype
Signed manifest for one popular Apache/MIT GGUF model family, swarm
fetch with HTTPS fallback, one-click run for non-technical users on
home connections/NAT. No compiler yet: whole-model fetch, then run.
- Gate: never slower than plain download — with peers + HTTPS
  fallback, completion time ≤1.1× a direct HTTPS download from the
  upstream host, on every network in the test mix.
- Gate: peers help — with ≥5 home seeders at default caps and HTTPS
  disabled, the download reaches ≥80% of what those seeders are
  allowed to send (sum of their capped upload, or the user's
  downstream if lower). This tests the protocol, not the caps: at the
  10% cap, 5 cable seeders can only supply ~3% of a 300 Mbit/s line
  (S1, 06 #22), so raw speed comes from many seeders plus HTTPS.
- Gate: works on hostile networks — a network blocking UDP and all
  BitTorrent traffic still completes via HTTPS with the first gate's
  numbers.
- Gate: 7B 4-bit model first token ≤5 s after the download completes
  on a mid-range Windows PC with an SSD (or with the file still in the
  OS cache; S1 measured ~28 s to load 5 GB from a cold HDD).
- Gate: non-technical user installs and runs a model unaided
  (usability test, ≥4 of 5 participants). Home-LAN sharing is a bonus,
  not a gate.

## Phase 1 — Compiler + local/progressive run
Hardware profiler, cost model, quant choice, draft-first start.
- Gate: compiler predicts TPOT within 20% on 3 heterogeneous home
  machines (incl. a budget laptop).
- Gate: picks a quant whose quality is ≤3pp below the full-precision
  model on the fixed eval suite (SPEC §12: perplexity on a fixed text
  set + MMLU subset + GSM8K + IFEval); ≤10% is the hard ceiling.
- Gate: draft-first time-to-first-useful-token ≤30% of full download.
- Gate: progressive acquisition completes — a model first run in
  draft mode ends up fully local without user action.
- Gate: fine-tune/version update downloads ≤25% of full size with the
  base present, for adapter-style fine-tunes (full fine-tunes change
  every layer and are honestly a full download).

## Phase 2 — Governor + donation
Watchdog, OS caps, lease-based fail-closed, GPU duty cycle, meters,
opt-in flow. Donation in v1 = seeding tiles (+ spot-check CPU later);
storage/cache and seeding are separate opt-ins (06 #28). No
donor-served model inference in v1 (06 #29).
- Gate: foreground degradation <5%, zero VRAM-pressure events on a
  mid-range Windows gaming PC, a budget Windows laptop and a MacBook.
- Gate: red-team, per layer (full criteria in 03 Kill gate) —
  compromised executor: cap holds (Windows/Linux), overshoot ≤2.5 s
  per incident (macOS); compromised daemon: can't raise the cap,
  escape its sandbox/OS limits, or run uncapped inference without the
  user present; injected GUI script: can't raise caps; web page:
  can't reach `llama-server` or the daemon API; malicious signed
  model: fuzzed headers rejected, planted exploit stays sandboxed.
- Gate: plain-language usability test — ≥4 of 5 non-technical users
  correctly explain what sharing does, how to pause it, and what the
  network modes (private, community) can see of their prompts.

## Phase 3 — Public network inference (v2)
The network serves inference to users who don't run models locally,
in two steps (06 #30). Legal review first (06 #10).

### 3a — Whole-model routing
A request goes to one opted-in donor that holds the whole model and
runs it in its sandboxed `llama-server`; tokens stream back over iroh.
Queue, portable receipts, spot audits, trust labels. Private mode by
default on attested confidential hardware (boost nodes, premium);
community mode on ordinary donors as an opt-in per conversation, with
the SPEC §10.2 privacy measures (06 #32). Covers every model that fits
one donor's GPU or RAM — most chat models people use.
- Spike first: client verifies a confidential-VM + GPU attestation
  against a logged image digest and binds the session key to it;
  measure the speed cost against the same GPU without it.
- Gate: in community mode, a user with no local model gets a first
  token within 10 s and ≥10 tokens/s for a 7–8B model at the 75th
  percentile, with ≥20 opted-in donors in one region (starting values;
  tune in the spike). Private mode is revenue-funded (boost nodes,
  premium); its capacity gate is at least one attested boost node in a
  region meeting the same first-token and throughput targets.
- Gate: spot audits catch 100% of injected wrong-model or garbage
  donors within 20 requests each.
- Gate: queue fairness and per-identity rate limits hold under a
  scripted freeloading load; donors' caps never exceeded.
- Gate: the trust label test — ≥4 of 5 non-technical users correctly
  say who can read a private-mode and a community-mode answer.
- Gate: a donor in community mode learns no IP address, stable key or
  account for any requester (packet capture on a test donor); audit
  requests are indistinguishable from real ones; canary audits catch a
  scripted leaking donor.
- Gate: private mode never falls back to community mode without the
  user choosing it.

### 3b — Pipeline across donors (models too big for one donor)
ONNX stage executor, requester-coordinated pipeline over iroh; each
donor holds only its stage's tiles.
Privacy rules from 3a / 06 #32 apply: private-mode stages run only on
attested confidential hardware; community-mode stages are the explicit
per-conversation opt-in with the SPEC §10.2 measures. Only opted-in
CPU/GPU donors execute community-mode stages, within the caps (ceilings;
user can lower or disable per resource). Stage work is eligible
public-swarm inference for models requested by the network (general
label by default), not arbitrary workloads; per-model donor allowlists
are an open policy question (06 #29).
- Spike first: ONNX Runtime stage executor runs one signed subgraph
  with explicit hidden-state + KV tensors, matching full-model output
  within tolerance.
- Gate: ≥2 tokens/s for a model too big for any single test machine,
  across ≥4 home donors in one region.
- Gate: node killed mid-generation resumes <10s (recompute path).
- Gate: spot-check overhead ≤5%; spot audits catch 100% of injected
  garbage-stage donors within 20 leases.
- Gate: donor retention ≥20% at day 30 among users who opted in to
  donating (at default caps); tail-model peer availability ≥50%
  without HTTPS fallback (NostrFace ~21% is the failure baseline —
  cite source).
- Gate: Sybil cost > value extractable in priority; queue fairness holds.

## Phase 4 — Monetization
Order (06 #14): static sponsor zone at launch, premium servers 1–3
months after launch (small, funded by sponsor/premium revenue), then
ad-boost last after the farming gate. Premium nodes are
maintainer-hosted; donated capacity serves the public swarm only.
- Gate: premium subscribers × net price ≥ monthly relay + index +
  mirror + signing + update-server costs (compute the subscriber
  number from real costs at Phase 4 start); ads remain supplementary
  and tracking-free.
- Gate: farming test — scripted ad-boost views and Sybil donor farms
  cannot extract premium requests worth more than their cost; ad-boost
  and credit→premium conversion stay off until this passes.
- Gate: free swarm quality not degraded by premium (charter audit).
- Network boost (06 #31) once revenue exceeds fixed costs, reserve and
  reward pool: egress/seed nodes first (useful from v1), GPU/CPU boost
  nodes once Phase 3 serves inference. Gate: the free network passes
  its own gates with every boost node switched off; published boost
  report shows queue-time and availability gains per dollar.

## Standing risks
HF/Ollama/LM Studio absorb P2P/LAN features; upstream host changes
terms or rate limits for HTTPS fallback (mirror mitigates); seed
health vs listing count; community-mode privacy limits and private-mode capacity cost; abuse/liability
for donor-served generation; relay costs; float nondeterminism limits
verification to spot-checks, not fraud proofs; consumer-only revenue
(premium must carry the project); Windows code-signing/SmartScreen
friction for a new publisher.
