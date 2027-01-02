# Decisions

Everything here is decided unless it sits under "Still open". Numbers
are starting values: spikes and gate results may revise them, and a
revision is recorded here with its evidence.

## Accepted 17 Dec 2026

- **Audience:** ordinary people only — a network and app for home
  users. Institutions are out of scope entirely (no institutional
  tier, roles or revenue, not even "later"). Home-LAN cache is a
  feature, not the wedge.
- **Relay:** iroh sidecar (S1 and S3 passed, 18 Dec 2026; go-libp2p
  stays the fallback only if symmetric-NAT results turn out poor).
- **Repo/license:** public, AGPL-3.0-or-later protocol + client (switched
  from Apache-2.0 before any release; 06 #36), trademark held separately.
- **Platforms:** Windows first, macOS second, Linux daemon/donor
  support alongside.
- **Foundations:** token-free; inference included, slow acceptable;
  opt-in donation, hard cap users can only lower; anti-hijack by
  construction; monetize speed not access; leaderboard opt-in
  profile/anonymous, no consumption shaming; Go core + Tauri + two
  executors.

## Decided 17 Dec 2026

Guiding rule for these: ship the smallest thing ordinary people will
actually use, with the fewest moving parts, and add the hard parts
only behind passed gates.

1. **What v1 is.** v1 = Phases 0–2: verified download + one-click
   Local inference + progressive acquisition + opt-in Shared mode
   seeding (superseded by #46: Shared mode donates slices). Shared mode inference (Phase 3: warm whole-model routes
   where they fit, then pipelines including DeepSeek-class MoE;
   #30/#33) is v2. v1 must be worth installing on its
   own — "the easiest way to get and run open models, downloads get
   faster the more people use it" — so the project survives even if
   shared inference disappoints.
   *Why:* relay is the hardest, slowest and leakiest part; making it a
   launch dependency is the most likely way the project never ships.
2. **Tile format:** data-only formats only (safetensors, GGUF, ONNX
   external data, allowlisted ONNX graphs; never pickle or code), and
   clients never convert numbers. Tiles are verified byte ranges of
   the upstream model files themselves, cut at layer boundaries
   (SPEC §2) — no repacking. The assembled file is byte-identical to
   upstream, so `llama-server` loads it as-is, there is no second
   copy on disk, and the upstream host (e.g. Hugging Face) is a free
   HTTPS fallback. v1 ships GGUF models only; ONNX stage variants
   arrive with Phase 3.
3. **Executors in v1:** `llama-server` only. Backends: CPU + Vulkan
   by default (covers NVIDIA/AMD/Intel GPUs on Windows with one
   build), Metal on macOS, CUDA as an optional download for NVIDIA
   users who want the speed (must be a CUDA 12.x build: CUDA 13 dropped
   Pascal/GTX 10-series). Evidence (S6 side result, GTX 1080, Qwen3-8B):
   Vulkan writes 41.9 tok/s vs 32.5 for an older CUDA build and 4.5 on
   CPU; Vulkan reads prompts ~2.3× slower than CUDA. Packaging: the CPU
   llama-server plus the Vulkan backend library in `llama/gpu/`, loaded
   only for GPU offload; Local inference offloads as many layers as fit
   by default (`-local-gpu auto`) and retries on CPU, without the GPU
   backend, if the GPU start fails. GPUs are detected from the Windows
   display driver registry, `nvidia-smi`, or the unsandboxed governor.
   The ONNX stage executor is built in
   Phase 3, not before. (The iroh sidecar is in v1 — see #6.)
   Stack note: with BitTorrent gone, Go's "only mature BTv2 library"
   advantage is gone too; Go stays for the daemon on provenance crypto
   (stdlib Ed25519/ML-DSA, sigstore-go, go-tuf) and process
   supervision. If the Go↔iroh sidecar boundary proves painful in the
   Phase 0 spike, an all-Rust daemon is the fallback.
4. **Hard cap definition** (defaults; user can only lower, except the
   opt-in idle boost, #49; the compute and memory caps below are
   superseded by the 0-100% share, #60):
   - CPU: ≤10% of total CPU time across all cores, 10 s window.
   - GPU: ≤10% busy duty over 10 s, and only while nothing else is
     using the GPU.
   - VRAM: ≤10% of VRAM, max 1 GiB. RAM: ≤10% of physical, max 2 GiB.
   - Disk (tile cache for others, only if storage/cache donation is
     opted in): ≤10% of free space, max 50 GiB.
   - Bandwidth: ≤10% of measured up and down capacity (replaced by #64);
     data/month 50 GiB upload default, 0 on connections Windows/macOS
     mark as metered.
   - Battery: zero donation. Default hours: idle-only.
   - Governor lease: 2 s; macOS watchdog sample: 250 ms.
   - Caps apply only in Shared mode; Local inference is private and
     never donates (06 #33). They are sliding-window duty/throughput
     ceilings with bounded bursts/overshoot and foreground eviction,
     not instantaneous per-moment limits (06 #34): CPU work is quota'd,
     GPU work is chunked/preempted/queued through a duty token bucket,
     and whole-model/stage execution must fit the RAM/VRAM cap with
     KV/activation headroom. Network caps have separate upload/download
     speed toggles (BitTorrent-style, user-lowerable) plus the monthly
     upload cap.
5. **Code-signing and distribution:** budget for it before Phase 0
   ships to testers. Windows: a cloud code-signing service or OV
   certificate (check current individual-eligibility and price);
   distribute via direct download + winget; Microsoft Store later
   if it helps reach. macOS: Developer ID + notarization, direct
   download (not the Mac App Store — its sandbox fights a background
   daemon). Linux: signed tarball/AppImage + package repo later.
6. **No BitTorrent protocol** (17 Dec 2026: some ISPs block or
   throttle torrent traffic regardless of content). We keep the ideas —
   content addressing, verified pieces, rarest-first, many sources —
   and drop the BitTorrent wire protocol, trackers, DHT and
   anacrolix/torrent. Transport, best first:
   1. Home LAN peers (local discovery).
   2. Direct encrypted QUIC to internet peers (iroh), UDP.
   3. Upstream/mirror HTTPS download (TCP 443) — always works where
      the web works.
   Peer-to-peer is an accelerator, never a requirement: if peers are
   unreachable or slow, the download is never worse than a plain
   HTTPS download. Bulk tiles are never pushed through our relays
   (too costly); relays carry only connection setup and, in Phase 3,
   activations. No disguising traffic as something else — standard
   QUIC/HTTPS on 443 is simply ordinary web traffic.
   Peer discovery: HTTPS trackers run by indexes (anyone can run one)
   + LAN discovery + peer exchange. No PirateFace bridge.
   *Why:* removes the ISP blocking problem, the MPL dependency and the
   two riskiest spikes (canonical torrent metainfo, gguf-split), and
   gives one transport (iroh) for tiles now and activations later.
   Consequence: the iroh sidecar is in v1's core path, not Phase 3.
7. **Credit ledger:** local pairwise receipts only in v1. Portable
   signed receipts come with Phase 3, when there is remote work worth
   crediting. Detailed identity/reciprocity/blind-credit design and tests:
   `12-identity-reciprocity-credits.md` (06 #41).
8. **Identity:** anonymous leaf (no account to download or run),
   device key created silently for donors, passkey only for optional
   profile, rewards, premium and publishing. Detailed layers/rules:
   `12-identity-reciprocity-credits.md` (06 #41).
9. **No dedicated-node mode** in the consumer app. If ever, a separate
   explicit product.
10. **Content policy:** v1 has no donor-served generation (seeding
    only; since #66 public builds have it), so liability is that of a downloader/seeder of permissively
    licensed models: only manifests with `redistribute: true`, honour
    tombstones. Shared mode donors serve only `general`-labelled models
    by default, every Shared mode answer has an abuse report button, and
    donation is 18+. Shared mode serves only the curated signed
    catalogue; arbitrary user uploads are rejected (06 #35).
11. **Telemetry:** opt-in, aggregate, published schema, never prompts
    or model names tied to a user. Ask once, in plain words, at first
    run. Gate metrics (retention, fetch times) come from opt-in users
    plus usability studies.
12. **Infrastructure in v1:** maintainer runs one bootstrap index +
    HTTPS tracker, two iroh relays (connection setup only), and the
    update server. HTTPS downloads try the project mirror first (by
    content hash), then the upstream host; the mirror is faster than
    upstream and keeps models available if upstream deletes them. **Mirror
    (S2, 18 Dec 2026):** a project server, in its own container with
    its own upload cap, at no extra cost; Cloudflare R2 (~US$4.50/month
    for 300 GB, no egress fees) is the standby.
    Transparency anchoring uses the public Sigstore
    Rekor log (verify it accepts our DSSE entries) instead of running
    our own log and witnesses. Self-hosted log only if Rekor can't do
    what SPEC needs. More regional relays come with Phase 3. Relay
    deployment/privacy/capacity/incident runbook and acceptance checklist:
    `13-relay-operator-runbook.md` (06 #42).
13. **Signing keys:** 2-of-3 threshold for updates and for the
    project's own tiler/index keys, with **no person holding two
    keys**: the maintainer holds one hardware key, two trusted people
    hold one each (separate places), so malware on one machine or
    pressure on one person can't ship a release. Releases are built
    reproducibly and co-signed by an independent rebuilder, logged
    publicly, and clients auto-install only after 48 h in the log;
    emergency releases skip the wait only with all 3 signatures.
    Written succession note. Rotation and rollback protection via TUF
    root metadata (go-tuf).
14. **Paid features:** optional and introduced gradually after launch.
    Premium servers are maintainer-hosted and never use donated
    resources; no tracking ads; anything that could be farmed stays off
    until the Phase 4 farming gate passes. Surplus funds free network
    boost (#31).
15. **Business shape:** sole maintainer to start; donations through
    GitHub Sponsors or Open Collective.
16. **Governance:** the funding charter ([README](README.md#charter)) lives in the repo;
    protocol changes go through public numbered proposals in the repo
    with a comment period; maintainer decides until there are other
    regular contributors; forks are explicitly welcome (AGPL-3.0-or-later).
17. **Project priority:** spike-sized commitment until the Phase 0
    gates pass, then decide what pauses (the project owner may override).

18. **Security hardening** (from the 17 Dec 2026 review; details in
    03 and SPEC): signer trust policy — run only manifests from tilers
    approved by followed indexes; strict fuzzed GGUF validator before
    llama.cpp; daemon itself sandboxed and OS-limited; uncapped local
    inference only with the user present; GUI can only lower caps
    (raising needs a native dialog from the governor); `llama-server`
    and the daemon API unreachable from web pages; HTTPS download
    sources limited to an allowlist.

19. **Name: Quiltmesh** (decided 18 Dec 2026). A quilt is a patchwork of pieces sewn together — the
    network is a patchwork of ordinary people's computers. Chosen over
    PitchIn because a coined word is a much stronger trademark and is
    findable in search ("pitch in" is an everyday phrase anyone can
    use), and over PitchInfer because "infer" is jargon. Tagline does
    the explaining, e.g. "Quiltmesh — run AI models together." Protocol
    identifiers use `quiltmesh` / `qm` (SPEC). Trademark search done
    with no conflict found; quiltmesh.com is registered and in use.

20. **Phase 0 test model** (S2, 18 Dec 2026): Qwen3, official
    `Qwen/` GGUF repos, Apache-2.0 (repo `LICENSE` file and card),
    not gated. Small: `Qwen3-0.6B-Q8_0.gguf` (640 MB, commit
    `23749fef`). Realistic: `Qwen3-8B-Q4_K_M.gguf` (5.03 GB, commit
    `7c41481f`).
21. **HTTPS fallback settings** (S2): resolve each file once per hour
    (signed CDN URLs last 1 h), then fetch tiles straight from the CDN
    with **8 parallel ranges** on one HTTP/2 connection. Allowlist:
    `huggingface.co` and `*.hf.co` (re-check for a week before
    Phase 0 ships).

22. **"Peers help" gate measures the protocol, not the caps**
    (18 Dec 2026, after S1): ≥5 home seeders at default caps,
    HTTPS off, must deliver ≥80% of their allowed supply (sum of
    capped uploads, or the downstream if lower). The old line (≥50% of
    the downloader's downstream) was impossible at the 10% upload cap:
    5 cable seeders supply ~3% of 300 Mbit/s. Caps stay as they are.

23. **Transfer layer = own messages on raw iroh streams** (S1, 18 Dec
    2026), not iroh-blobs. Same speed; iroh-blobs keeps its own store,
    so every model would sit on disk twice (breaks #2), and its
    downloader used 490–725 MiB RAM vs ≤58 MiB. bao-tree (the
    verified-streaming library iroh-blobs uses) does the proofs.
24. **Congestion control = BBRv3** (18 Dec 2026, after S1): on
    1% random loss CUBIC (the QUIC stack's default) reached 49% of the
    link, BBRv3 81%; equal on the real internet (477 Mbit/s). Known
    weakness: heavy packet reordering (lab jitter) drops BBRv3 to 73%;
    re-check on real Wi-Fi with volunteers.
25. **Work unit = 1 MiB piece inside a tile** (S1): whole tiles as the
    unit left 5 seeders at ~30% of supply (the slowest last tile
    decides); 1 MiB pieces reach 83–93%. `have` stays per tile.
26. **Fixed peer port + router port mapping** (S1): hole punching
    worked from a home router in 152 ms, but a firewalled public peer
    on a random port was unreachable. Each install keeps one stable UDP
    port and asks the router to open it (UPnP-IGD / NAT-PMP / PCP),
    only while sharing is on.
27. **Stall rule** (S1): a peer that delivers no verified bytes for
    5 s is dropped and its pieces re-queued (QUIC's idle timeout alone
    took 32 s). Scale the limit with measured RTT if bufferbloat
    causes false drops.
28. **Storage consent** (18 Dec 2026; refined by #33): users' machines
    store only models/tiles they chose to download or run, or
    explicitly opted in to seed/cache. No unsolicited background
    download or retention of models for other users. Local inference
    stores/serves nothing for others. Shared mode adds separate opt-ins
    for seeding, tile cache for others, CPU and GPU donation; local
    models are visible and deletable; leaving Shared mode stops
    seeding/cache/leases/listeners/router mapping but does not silently
    delete the user's chosen files.
29. **Donation scope** (18 Dec 2026; refined by #33/#34): donation
    exists only in Shared mode; Local inference never donates. The
    ≤10% caps are windowed ceilings, not usage targets; users can
    lower or disable any resource type. (Superseded by #46: donation is
    assigned slices, not seeding the user's models.) Phase 3
    opted-in CPU/GPU donation serves eligible Shared mode inference
    (whole-model requests where they fit or pipeline stage/expert
    slices, #30/#33/#34) within caps, for curated models requested by
    the network (`general` label by default), not arbitrary workloads
    and not restricted to the donor's own selected model. Donated
    capacity is never used for premium servers; premium is
    maintainer-hosted and funded from premium/sponsor revenue. Donation
    remains for Shared mode even if that revenue later covers hosting;
    surplus expands free capacity. Per-model donor allowlists remain an
    open policy question.

30. **Shared mode inference: warm whole-model where it fits, pipelines
    for DeepSeek-class models** (18 Dec 2026; refined by #33/#34;
    **superseded by #45**: volunteer donors run slices only, never a
    whole model).
    Goal: Shared mode acts as one model library and inference server,
    so a user who can't or won't run a model locally still picks a
    model and chats without downloading or running it locally, and no
    user needs to hold the whole model. Phase 3a routes a request to
    one opted-in donor that holds the whole model only when it fits
    that donor's donation envelope (or to an operator boost/premium
    node): sandboxed `llama-server`, daemon messages only. Phase 3b
    splits models too big for one donor into stage/expert slices sized
    to the donor's memory cap, run as requester-coordinated pipelines
    with warm routes over iroh; DeepSeek-class MoE is the long-term
    target (start with smaller models). In Shared mode, when the
    requester runs no layers, the first and last donors see the prompt
    and answer, and the label says so. Privacy follows #32; donors hold
    models or slices only under opt-in (#28). *Why:* most chat models
    fit one gaming GPU, so whole-model routing is simplest where memory
    allows; memory caps and home-uplink latency make pipelines necessary
    for large MoE. Trade-off: Shared mode ordinary donors can read what
    they compute; Local inference is the private option and private
    network mode requires attested confidential hardware.
31. **Network boost from revenue** (18 Dec 2026; refined by #33):
    as revenue grows, surplus funds maintainer-run boost nodes for the
    free Shared mode — extra egress/seed nodes (rare tiles, new models;
    the mirror is already fixed infrastructure), GPU nodes (free
    whole-model requests where they fit and pipeline/expert capacity
    including DeepSeek-class MoE; operator nodes are outside the
    volunteer 10% envelope) and CPU nodes (audits, small models, relays,
    CPU stages). Funding order: fixed costs, reserve, reward pool, then
    boost. Boost nodes are ordinary peers in the Shared mode queue and
    rules, labelled as project servers; the free Shared mode must work
    with all of them off; boost never serves premium and is never sold.
    *Why:* revenue should make the free network faster
    for everyone, as the charter promises ("surplus expands free
    capacity"), without making it depend on the maintainer or turning
    free speed into a paid product.
32. **Privacy: Local inference is private; Shared mode explicit opt-in;
    private network mode requires attestation** (18 Dec 2026; refined
    with #33). Rule: Local inference is the private default — nothing
    leaves the machine and nothing is donated. Shared mode is an
    explicit opt-in mode; it runs on ordinary donors and may be readable
    by them: encrypted tunnels/relays protect transit and IP linkage but
    cannot hide the prompt/activations from a host that computes on
    ordinary hardware, and a malicious host can inspect or modify its
    client. Private network mode (when offered) runs only on attested
    confidential hardware (confidential VM + confidential-computing GPU,
    published measured image in the transparency log, session key bound
    to attestation; boost/premium servers and rare donors; vendor/hardware
    trust and side-channel limits apply) (SPEC §10.1). Shared mode is
    an explicit mode opt-in and each shared conversation is labelled,
    with the SPEC §10.2 measures:
    unlinkability (fresh key per conversation, relays hide IP linkage),
    blind-token credits, placeholder swap, sensitive-content warning,
    random donors/split exposure, local first/last layers where possible,
    content-free donor defaults, canary audits and size/timing padding.
    These reduce casual exposure and linkage and can detect/deter some
    scripted leakers after the fact; they do not protect a chat from a
    malicious donor. No silent downgrade from private network mode to
    Shared mode. Rejected: banning Local inference (it is the only fully
    private option; open weights are public anyway); role-based donor
    vetting as protection (roles are enforced by software the donor
    controls); homomorphic encryption / multi-party computation (far too
    slow for chat today). Trade-off: Shared mode capacity/speed grows
    with opted-in donors within caps; fast/private network capacity
    grows with revenue-funded boost/premium nodes.
33. **Local inference and Shared mode** (18 Dec 2026). Two user-facing
    modes, enforced by the daemon/governor:
    - **Local inference** (default): private; verified HTTPS/mirror
      downloads and local execution at whatever rate/settings the user
      chooses; no donation of any kind, no tracker announce, no peer
      serving, no listener or router port mapping, no swarm traffic,
      unless the user turns on "Share my downloads" (#47).
      Switching back to Local inference stops all Shared work, leases,
      listeners and mappings; chosen local files remain.
    - **Shared mode** (explicit opt-in after a plain-language warning):
      unlocks shared inference (request without downloading/running the
      model locally; warm whole-model or stage/expert pipeline routes),
      peer downloads, seeding/caching and resource contribution.
      Contribution is opt-in per resource within caps (06 #4/#34); the
      user can lower or disable any resource. Requesting shared inference
      does not require contributing; contribution earns priority. Shared
      mode includes requester and donor roles; donors serve warm routes
      from opted-in model/stage slices under caps. Leaving Shared mode
      cancels jobs and stops serving immediately.
    *Why:* clean privacy story and a safe default — users who only want
    a local AI app never open ports or serve others; users who want
    models too big for their PC opt into Shared mode with clear
    disclosure.
34. **Shared mode inference caps: duty windows with bounded bursts**
    (18 Dec 2026; whole-model and operator-node clauses superseded by
    #45). The ≤10% donation caps are sliding-window duty/
    throughput ceilings, not instantaneous maximum use. A forward pass
    or kernel is a burst; inference work is chunked, preempted, queued
    and evicted on foreground/battery/metered/lease loss, and the
    governor reports the window, burst bound and measured overshoot
    honestly (CPU quota via cgroup/Job Object or macOS watchdog; GPU
    duty token bucket because consumer GPUs lack hard % caps). Local
    inference is never donation and runs at the user's chosen rate.
    Stage/expert slices in Shared mode must fit the donor's RAM/VRAM cap
    with KV/activation headroom; whole-model inference runs only where
    the model fits the donor envelope or on operator boost/premium
    nodes. Phase 3 throughput gates are calibrated under default caps;
    operator nodes carry the conversational target. Implementable envelope,
    scheduler, admission and test design: `11-resource-governor-design.md`
    (#40).
35. **Model catalogue: curated with advisory requests/votes; no
    arbitrary user uploads** (18 Dec 2026). Shared mode serves only
    manifests tiled/signed by trusted maintainers/indexes (project index
    by default; optional third-party curated indexes only if the user
    adds their trust root). Users cannot upload arbitrary weights into
    Shared mode: illegal/copyrighted/poisoned files, legal/moderation
    burden, and P2P takedown is delisting, not erasure. The app offers
    a Model requests page (submit/vote by upstream model/link/license;
    votes advisory, deduplicated/rate-limited with rotating anonymous
    tokens, no account or voter identity); maintainers review license,
    upstream and safety before tiling,
    signing, mirroring and publishing. Local-only import of a user's own
    model may come later behind validation/sandbox/warning and is never
    offered to Shared mode. *Why:* retains the signed/curated trust
    model and avoids becoming an unmoderated file host.
36. **License: AGPL-3.0-or-later** (18 Dec 2026). Before any release, the
    project is relicensed from Apache-2.0 to GNU Affero General Public
    License v3.0 or later for the code, client and protocol docs.
    AGPL's network-use clause requires anyone running a modified version
    as a network service to offer users the corresponding source,
    closing the closed-SaaS-fork loophole that plain GPLv3 leaves open.
    Third-party code vendored under `spikes/` keeps its own notices; the
    Quiltmesh name/branding, curated catalogue and signing keys are
    separate. *Why:* the project must not be enclosed by a large
    platform/cloud operator before network effects exist; direct
    download and notarised builds are compatible, while App Store DRM
    distribution is not. The protocol spec stays public for independent
    verification; copyleft code does not prevent clean-room protocol
    implementations, so trademark/catalogue/keys/service remain the
    practical moats.
37. **Privacy and data-handling requirements** (18 Dec 2026). Adopt
    `08-privacy-and-data-protection.md` as the normative privacy spec
    and acceptance-test plan for the gaps in 03/SPEC: the Local
    inference mode boundary (no listener/tracker/mDNS/port mapping/P2P/
    donation), prompt-free logs/errors/telemetry/crash reports, no local
    chat persistence without explicit user save, relay-only Shared
    inference transport when IP unlinkability is claimed, padding and
    metadata limits, donor no-content disk/log/swap/crash/UI defaults and
    best-effort session wipe, opt-in aggregate telemetry with a published
    schema, local API/CSP/sandbox requirements, and attestation
    fail-closed/no-silent-downgrade for private network mode. Each has
    an acceptance test in that document; none is claimed shipped until
    the test passes.

38. **Shared inference routing and protocol spec** (18 Dec 2026). Adopt
    `09-shared-inference-routing.md`: warm-route placement and state
    machines; concrete `gen_*`/`stage_*`/`queue_*`/receipt/spot-check/
    denylist messages; tokenizer/config assets; pipeline/ONNX stage and
    DeepSeek-class MoE expert slicing sized to donor memory caps;
    relay-only Shared mode transport and duty-window scheduling;
    failure/recompute/churn and privacy/abuse requirements; Phase 3
    spikes/acceptance plan. Open items in §9 are resolved by those spikes;
    no Shared inference guarantee is claimed before the gates pass.
39. **Model catalogue and request/vote workflow** (18 Dec 2026). Adopt
    `10-model-catalogue-and-requests.md`: project-curated signed catalogue
    by default; metadata-only Model requests/vote API and app page with no
    account/voter identity and advisory votes; maintainer license/upstream/
    safety/tiling review before signing/publishing; no user weight uploads;
    optional third-party curated indexes only with explicit user trust-root
    opt-in and donor cache/share opt-in; future local-only import rules;
    abuse/tombstone/transition and C1–C8 acceptance tests.
40. **Resource governor and duty scheduler design** (18 Dec 2026). Adopt
    `11-resource-governor-design.md`: the Shared mode envelope and
    effective-cap rules; sliding-window/bounded-burst token-bucket
    accounting; preemptible inference quanta, fair admission and leases;
    per-resource/per-OS enforcement and honest overshoot reporting; private
    metadata-only meters; failure/recovery; Phase 2 work packages and
    red-team/load test plan. Local inference stays outside donation caps.
41. **Identity, reciprocity and blind credits design** (18 Dec 2026). Adopt
    `12-identity-reciprocity-credits.md`: identity layers (ephemeral
    conversation key, silent local donor/device key, optional passkey
    profile, no per-request stable ID), deterministic receipt fields and
    verified-work weighting/decay, pairwise local ledger in v1 with no
    global identity, portable receipts and issuer rules in Phase 3,
    Privacy Pass-style blind priority tokens (short-lived small
    denominations, verifier/epoch scoped, unlinkable issuance/spending,
    never access-gating, no cash/transfer/premium conversion), issuer
    governance without central control, privacy/anti-Sybil controls and
    acceptance tests I1–I7. Pairwise receipt/ledger, portable receipt
    bundle/issuer primitives (`internal/reciprocity`) and RFC 9474
    blind-token runtime (`internal/blindtoken`) are shipped as local
    primitives with no cash/transfer; optional private 0600 persistence across
    restarts is implemented, while public issuer deployment/multi-instance
    state and premium conversion remain gated on the Phase 4 farming test.
42. **Relay and operator runbook** (18 Dec 2026). Adopt
    `13-relay-operator-runbook.md`: relays carry connection setup and
    Phase 3 Shared mode inference/control traffic only, never bulk tiles
    or admin control; at least two independent relays, pinned compatible
    iroh-relay build, TLS/firewall/hardened isolation; no payload logging,
    capture or MITM, metadata-retention/minimization and 08 §5 split-trust
    unlinkability; capacity/egress cost/SLOs; deploy/config/update/
    certificate/incident/decommission runbooks; third-party relay
    onboarding and acceptance checklist. Maintainer relays are fixed
    public-good infrastructure funded under 06 #12/#31.
43. **Operator node identity and trust labels** (19 Dec 2026). Project and
    third-party boost, premium and relay nodes use unique per-node,
    role-scoped short-lived certificates signed by offline/threshold
    project/operator roots, separate from user identities, node signing/
    admin keys, billing entitlements and per-request keys (`12` §2.1).
    Daemon-derived labels show operator provenance, who can read content
    and verification as separate dimensions; "maintainer-run" never implies
    private, operator labels grant no ranking/moderation/control powers,
    free Shared mode works with all operator nodes off, and unknown/
    expired/revoked certificates fall back to ordinary donor status or
    fail closed. Relay and compute nodes use distinct keys and disclose
    joint-operation/collusion caveats. Certificate issuance/verification
    primitives (`internal/rolecert`, `qm-sign`) and daemon-derived route
    labels (`/api/status`, chat SSE) are implemented; the metadata-only
    reciprocity meter is exposed in the API/UI. Signed Shared warm-route
    hints and seeding tracker announces bind optional role certificates with
    session/announce-scoped node-key possession proofs; daemons publish only
    locally verified certificates, and requesters/trackers verify pinned
    roots, revocations and possession independently. Shared route-label
    responses are wired into the APIs/app; relay split-trust config
    verification is exposed via `qm-sign verify-relay-config`, and daemon
    `-relay-config` pinning rejects unlisted/expired/revoked relay endpoints
    at Shared request time.
44. **Embedding models (20 Dec 2026).** Plan first-class embedding models
    after v2: signed `class=embedding` + `pooling` (`mean`/`cls`/`last`/`max`)
    on the manifest; Local `POST /api/models/{id}/embeddings` + `qm-embed` first; Shared
    mode later with dedicated `embed_*` messages, P5-sealed vector frames and
    donor warnings that cover embedding work. Vectors never appear in
    activity logs or receipts. Gate: cosine ≥ 0.999 vs a reference on a fixed
    sentence set (Q8_0 tolerance from S9, not bitwise). Tiler `embed`/`head`
    roles already exist (SPEC §2.1). Full design
    `docs/design/embedding-models.md`. Not in v1/v2.
    *Amended 24 Dec 2026:* built early. The app offers both; Shared runs on a
    project server as a trial.
45. **Shared mode is slices only; maintainer nodes are a capped fallback**
    (20 Dec 2026; supersedes the whole-model clauses of #30/#34).
    - **Local mode:** the user runs the whole model privately at full
      resources. The user is not a donor; donation switches off.
    - **Shared mode:** the user is a donor under caps. They may have the
      full model file on disk because they downloaded it for Local use,
      but a volunteer donor never loads a whole model. It only loads
      model **slices** (pipeline stages/experts, cut like torrent pieces),
      each sized so the donor stays within 10% of its own RAM/VRAM and
      10% of its CPU/GPU time (20% while idle with the opt-in boost,
      #49). Memory caps are a share of the machine's
      measured RAM/VRAM, not fixed byte sizes; an unmeasured total fails
      closed.
    - **Shared mode chat** routes to the serverless swarm (slice
      pipelines across donors) and, when needed, to maintainer nodes.
    - **Maintainer nodes** are project-run bootstrap capacity: seeding,
      mirror, relay and tracker first. For inference they are CPU-only,
      capped at 25% CPU and 25% RAM, fill missing pipeline slices while
      the swarm is small, and may run a small model whole only as a last
      resort. A whole-model route is accepted only with a verified
      maintainer (boost/premium) role certificate; trackers refuse
      uncertified whole-model announcements.
    - **Premium ad-backed inference servers** come after launch.
    *Why:* loading a whole model already exceeds a 10% donation on most
    machines, so a whole-model volunteer route cannot respect the cap.
    *Consequence:* Shared embeddings and small models need slice support
    (or the maintainer fallback) until embedding/small-model pipelines
    exist.
46. **Shared mode donates slices, not model files** (21 Dec 2026;
    supersedes the "v1 donation is seeding" clauses of #1 and #29).
    Turning on Shared mode makes the machine a slice donor: the network
    assigns it slices that fit its caps, it fetches and verifies them,
    serves inference on them and seeds those slice files to other
    donors. It does not seed the whole models in the user's library, and
    what it donates does not depend on which models the user downloaded
    for Local use. Distributing whole model files is the job of the
    mirror and the project seeders.
    *Why:* donation means compute for the Shared mode network; a donor
    holding nothing assignable should not appear to donate.
    *Consequence:* the app needs automatic slice assignment
    ([speed-and-capacity](docs/design/speed-and-capacity.md) C2) before
    Shared mode donates anything; until then it must not report
    "donating". The alpha still seeds downloaded models in Shared mode.
47. **"Share my downloads" is its own switch, in both modes** (21 Dec
    2026; amends #33 and #46). Seeding the user's downloaded models is a
    separate opt-in, off by default, available in Local and Shared mode
    alike, like a torrent client.
    - Downloads always start from the mirror (more mirrors later) and
      add peers in parallel only when that is faster; peers never make a
      download slower than the mirror alone. The mirror serves files by
      digest and never re-packs them; the manifest's tiles are the
      pieces.
    - When a download finishes, the app offers to share it. Defaults:
      share only while the app is open and the machine is idle, pause on
      battery and metered networks, the existing upload/download limits
      and 50 GiB monthly upload cap; all adjustable.
    - The switch discloses that peers and the tracker see the user's IP
      address and which models they share. Local inference stays
      private either way.
    - Later: suggest sharing models with few seeders; super-seeding on
      the mirror for launch-day spikes of a new model.
    *Why:* only Local users hold complete models, so a Shared-only
    switch would leave the mirror carrying every download; off by
    default keeps Local mode's "nothing leaves unless you choose".
48. **Share ratio and contributor rewards** (21 Dec 2026). The app shows
    a share ratio and a contribution score; contribution, not ratio,
    earns priority, including a contributor lane on premium servers
    ([12 §3.4](12-identity-reciprocity-credits.md#34-share-ratio-contribution-score-and-rewards)).
    - **Share ratio** (uploaded ÷ downloaded bytes, per model and total)
      is shown locally like a torrent client. It is a display, never a
      gate or a priority input.
    - **Contribution score:** verified work only (12 §3.2): receipted
      tile bytes uploaded, receipted slice steps, audits; weighted for
      rare models, decayed, capped per device per day. Slice compute and
      seeding of models with few seeders weigh more than seeding popular
      models, which the mirror already serves well.
    - **Impact stats** in the app from day one, from the local ledger:
      people helped to download, bytes shared, tokens computed for
      others this week. Recognition only, nothing to redeem.
    - **Rewards, in order:** download priority from peers (local
      tit-for-tat); Shared mode queue priority; then, once premium
      servers exist and the Phase 4 farming gate passes, a contributor
      lane on premium servers for the highest tiers.
    - **Tiers, not a ranking.** Published thresholds per epoch, set so
      the lane is not oversubscribed. A public leaderboard is opt-in and
      pseudonymous.
    - Free Shared mode inference stays available to everyone at fair
      use; contribution improves position, never access.
    - The app does not advertise a reward until it exists and its gate
      has passed; the premium lane is not promised before then.
    *Why:* ratio alone punishes people who download a lot and rewards
    nothing in Shared mode compute; verified work covers both seeding
    and slices and resists farming.
49. **Opt-in idle boost to 20%** (21 Dec 2026; the 20% limit is superseded
    by #60, whether a boost stays is open). The default share stays
    at 10% (#4). A donor may turn on "Give more while idle", off by
    default, which raises the share to at most 20% only while the PC is
    idle.
    - **Covers** CPU time, GPU duty, RAM and VRAM (caps 4 GiB RAM and
      2 GiB VRAM). Disk, bandwidth and the monthly data cap are
      unchanged.
    - **Only while idle:** the existing guards apply (idle time, no
      foreground full-screen app, not on battery, not metered). On user
      activity the donor drops to 10% at once; if its slice needs more
      than the 10% memory share it steps aside and unloads within one
      governor lease, and a backup donor takes over (C2).
    - The governor enforces the 20% ceiling; nothing goes higher.
    - The tracker may assign a larger slice to a boosted donor, with a
      backup that fits at 10%.
    *Why:* twice the layers per boosted donor means about half the hops
    on a route, while the default 10% promise that makes people
    comfortable donating stays in place for everyone else.

50. **Shared mode slices run on ggml** (22 Dec 2026; [design-gaps](docs/design/design-gaps.md) A1).
    Pipeline slices are contiguous layer ranges (and expert sets) of the
    catalog GGUF, run by a slice executor built on ggml, replacing ONNX
    subgraphs for new work. The executor keeps the stage helper's
    sandbox, governor admission, duty metering and relay messages; its
    trust rests on fixed architecture code in the signed executor, an
    architecture allowlist and data-only weights. Existing ggml stage
    runtimes (Mesh LLM's Skippy, prima.cpp) are evaluated before writing
    one. ONNX stays where it is built (embeddings, current tests) until
    the ggml path reaches parity. Supersedes the 02 Shared mode pipeline
    choice. *Why:* no per-model export, K-quants and every llama.cpp
    architecture natively, slices are already tiles, and the same GPU
    kernels Local mode ships.
51. **Donors hold conversation state** (22 Dec 2026; A2). Each donor
    keeps its layers' KV for a session in memory, within its memory
    share, with an idle timeout, zeroized on drop and never written to
    disk. The requester keeps the inputs it sent to each stage (about
    4 KiB per token per hop) so a replacement donor rebuilds its state
    without rerunning the route. Requester-carried state remains only for
    tiny models and tests. *Why:* carrying KV on every token grows with
    context (about 32 MiB per stage each way at 512 slots in P3c's stage).
    *Amended 22 Dec 2026:* stage chains (09 §5.3.2) keep KV inside the
    stage process for one reply only, and a failed chain is rebuilt from the
    start instead of replacing one stage.
    *Amended 27 Dec 2026:* a chain may keep a chat's KV in the memory of its
    stage processes until the next reply, so that only new text is computed.
    It is found again only with a random key made for that chat, which the
    requester gives to the first donor alone. It is dropped and overwritten
    after five idle minutes, and dropped when Shared mode stops, a chain fails or
    the stage unloads. A chain keeps nothing unless every donor in it can do
    this ([design](docs/design/warm-chats.md)).
52. **The tracker plans routes** (22 Dec 2026; A3). The tracker may plan
    centrally: slice assignments, routes and backups from signed hints
    and measured latencies. Its limits are privacy and security, not
    decentralization. Privacy: it sees no content and builds no per-user
    or per-donor profiles. Security: it can only suggest signed,
    allowlisted model slices; it cannot make a node run code, a workload
    or more than its governor allows, so a compromised tracker cannot
    turn donors into a botnet (00 pillar 8). Requesters verify routes; when no tracker answers
    they plan from hints. Amends "no central scheduler" in 01 and 09 §3.
53. **Speculation is load-bearing, lossless only** (22 Dec 2026; A4).
    Multi-token passes are the main Shared mode speed lever. Acceptance
    is standard speculative sampling; relaxed acceptance is rejected.
    Amends 01's "never load-bearing". Measured 24 Dec 2026: checking
    several tokens in one pass rounds differently, so answers do not always
    match plain decoding
    ([P7](spikes/results/P7-chain-guessing.md#replies-that-guessing-changes)).
54. **Padding with multi-token passes** (22 Dec 2026; A5). Draft tree
    sizes are padded to fixed buckets and the cadence of 08 §5 / SPEC
    §10.2 applies per pass, not per token; the latency cost is measured
    and reported.
55. **Hedging limits** (22 Dec 2026; A6). A stage is hedged only after it
    exceeds its 95th-percentile time, to a project node where possible;
    a hedge to a second donor counts toward the route's exposure.
56. **Availability prediction stays on the donor** (22 Dec 2026; A7).
    Each donor predicts its own availability locally and reports only a
    coarse class in its signed hint; trackers keep no donor history.
57. **Requester kit: dropped** (2 Jan 2027; A8; adopted 22 Dec 2026).
    A Shared mode requester downloads the model's tokenizer files only.
    In a CPU test on Qwen3 0.6B, a donor that knew the public weights
    recovered nearly all of the text from the values it received, even
    when the requester ran every layer. 09 §1 amended.
58. **Project-made model artifacts** (22 Dec 2026; A9). Draft heads,
    pruned variants and similar derivatives are published only when the
    upstream license permits derivatives, as separate signed manifests
    with the project as publisher and `qm-eval-0` results attached; they
    never replace the upstream model in the catalog.
59. **Shared mode targets and availability** (22 Dec 2026; design-gaps
    B1–B2). Starting targets: first token ≤3 s on a warm follow-up and
    ≤10 s for a new conversation; ≥5 tokens/s for a GLM-4.7-Flash-class
    model on a regional route. The app offers a model in Shared mode only
    when the capacity map (C1) estimates a full route meeting them;
    other models show how many more donors they need and a "tell me when
    ready" option. Targets are revised with lab and field evidence.
    - 23 Dec 2026: no speed estimate exists yet. The first version offers a
      model when its layers are fully covered and a route is free, labelled
      "Ready in Shared mode · may be slow". A fully covered but busy model
      gives a place in the waiting line; a model without full coverage shows
      how many more donors it still needs. Revisit this once a speed
      estimate exists.
    - 27 Dec 2026: "Tell me when ready" on a model's page shows a notice in the
      open app once the model is ready. The choice is stored on that PC only;
      no one else is told.
60. **Donation is a slider from 0 to 100%** (22 Dec 2026). The on/off
    donation toggle becomes a slider that starts at 0 (nothing donated)
    and goes up to 100% of the machine. This replaces the fixed 10% share
    (#4) and the 20% idle boost (#49) as the upper limit; the user picks
    the share. The chosen share sets the envelope's duty and memory
    percentages, and the governor enforces exactly that share.
    - Lowering takes effect at once from the app. Raising goes through
      the governor's native approval dialog, as every raise does (03).
    - Unchanged: donors still host slices only, never a whole model (#45);
      the sandbox, the guards (idle, battery, metered, foreground) and
      leaving Shared mode stopping all donated work still apply.
    - A donor whose share is too small to host any slice gets no
      assignments and is told so in plain words (for example "at this
      level your PC can't hold a model piece yet").
    - Built (22 Dec 2026): one slider for CPU time, GPU time, RAM and
      VRAM. The envelope carries `sharePct`; volunteer duty is the lower
      of the duty setting and the share, and the memory ceiling is the
      lower of the byte limit and the share of the machine. Operator
      envelopes ignore it. Bandwidth and the monthly data
      cap keep their own limits (#64).
    - When donated work may run is #62, which also replaces the idle boost.
    - Full-screen and game detection are not built. Public builds have had
      Shared inference on since alpha.12 (#66), so the share slider controls
      donated work there as well as seeding.
    - Built 23 Dec 2026: the "share too small"
      message ("At this level your PC can't hold a model piece yet") is shown
      from the donor's `too_small` help status.
61. **Memory between chats** (24 Dec 2026). Local chats can use short facts
    the user has written or approved, kept as text files on their PC
    ([design](docs/design/chat-memory.md)). Off by default, and never used in
    Shared mode. A Shared mode switch and questions about a folder of notes
    are possible later.
62. **Share when idle, or always** (25 Dec 2026; replaces the idle boost of
    #49 and the idle-only default hours of #47 as the only choice). "When
    idle" is the default: donated work waits for 5 minutes without input and
    stops when the user comes back. "Always" goes on while the PC is in use.
    - The switch sets only when work runs. How much is up to the governor in
      both: the chosen share (#60) and the internet limits (#64).
    - Battery and metered connections pause everything in both.
    - Choosing "Always" goes through the governor's native approval dialog;
      going back to "When idle" does not.
63. **Peer relay on by default in the app** (25 Dec 2026). Many home
    providers put customers behind a shared public address, where router port
    mapping (#26) cannot help. While sharing or fetching from peers, the app
    uses the project's iroh relay for introductions and address discovery;
    model data still needs a direct path. From behind such a provider, a
    20 MB transfer to a firewalled server went from no connection to a direct
    one at about 107 Mbit/s. Two homes, and providers that change the port for
    each destination, are not measured.
64. **Internet limits are the user's choice** (28 Dec 2026; replaces the 10%
    bandwidth ceiling of #4). Upload and download each get a slider from 0 to
    100%, and the monthly upload limit can be changed or lifted.
    - Sharing stays off until the user turns it on. The sliders then start at
      10% up, 50% down and 50 GiB a month.
    - The percentages are of the measured connection. The app times random
      data to and from the project's download server, using at most 200 MB. It
      does so while the PC shares and the guards allow it, again after a week,
      and when the user asks. Until then it assumes 20 Mbit/s each way.
    - The upload limit covers sharing downloaded models. The download limit
      covers model pieces fetched to help others. The user's own downloads are
      never slowed.
    - At 0% nothing is uploaded, or no pieces are fetched. A donor that
      already has its piece keeps helping.
    - Raising a limit goes through the native approval dialog; lowering does
      not.
    - The prompts and answers of Shared chats are small and count towards
      neither limit.
65. **Windows firewall: no installer rule** (28 Dec 2026; corrects the S5
    note that the installer adds an inbound rule for the container SID).
    Measured on a Windows 10 PC with Windows Firewall on and allow-all
    rules disabled: an unsolicited incoming connection from another machine
    to a listener inside the daemon's AppContainer is blocked; an inbound
    allow rule for the container SID lets it through. Hole punching works
    without a rule because the sandboxed peer also sends outbound first
    (S5). The normal installer is per-user; adding the rule would require
    administrator rights and a UAC prompt, so it is not added. Direct
    transfers rely on hole punching. A user who wants unsolicited direct
    connections (public address or router port mapping) can add an inbound
    rule for the Quiltmesh AppContainer SID.
66. **Shared inference is on in public builds** (29 Dec 2026), from
    v0.1.0-alpha.12. Shared mode itself stays off until the user turns it on,
    and a PC helps only within the share its owner approved (#60). The rules
    of #10 apply: donors are 18 or over, which the approval dialog says, only
    models of the signed catalogue are served, and every Shared answer has an
    abuse report control. Installers stay unsigned during the alpha.

## Still open

Status per spike and gate is in [05](05-roadmap-kill-gates.md); this
list keeps the open decisions and work.

- **S4 signed install:** not started; code-signing certificates have
  lead time. Release installers are unsigned until then.
- **S1:** symmetric/double NAT and the direct-path rate; volunteer
  connections; Windows/macOS runs; N6 with a reorder-free jitter model
  and real Wi-Fi; router-mapping and relay-migration behaviour in the
  product path; capped multi-seeder behaviour beyond N1.
- **S2:** week-long CDN allowlist re-check; N1–N3 and volunteer
  connections; Hugging Face's anonymous egress allowance.
- **S5:** GPU inside the AppContainer; macOS lease behaviour when the
  governor crashes, sandboxed seeding speed and Metal on real hardware,
  entitlements on a signed build; UDP port limits on newer Landlock ABIs;
  distributions without user cgroup delegation.
- **S6:** Windows socket path and lifecycle; browsers beyond Chromium.
- **S8:** 24 CPU-hour fuzz run; split GGUF files; per-model expert
  group-size tuning.
- **Donation policy:** whether donors get per-model allowlists for
  Phase 3 inference donation (06 #29).
- **Operations:** hosted bootstrap index publishing, production key
  custody and transparency-log deployment.
- **Design gap follow-ups** ([design-gaps](docs/design/design-gaps.md)
  B3–B7): long context, mixed backends in one route, model update
  rollover, donor-to-donor slice seeding and a mirror egress budget, and
  an opt-in field metric set.
- **MoE slices** ([moe-pipeline](docs/design/moe-pipeline.md#proposals-needing-a-decision-06)):
  per-route context limits. The ONNX proposals
  there are superseded by #50.
- **Shared mode inference:** set Phase 3 throughput targets from
  measurements under default caps; measure DeepSeek-class MoE bandwidth
  and latency (co-located first, then volunteers); resolve
  [09](09-shared-inference-routing.md) §9.
- **Catalogue and requests:** anti-abuse tuning and a moderation runbook
  for the request board
  ([10](10-model-catalogue-and-requests.md) §6–8).
