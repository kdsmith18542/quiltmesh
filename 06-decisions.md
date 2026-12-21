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
   seeding. Shared mode inference (Phase 3: warm whole-model routes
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
   CPU; Vulkan reads prompts ~2.3× slower than CUDA. The ONNX stage executor is built in
   Phase 3, not before. (The iroh sidecar is in v1 — see #6.)
   Stack note: with BitTorrent gone, Go's "only mature BTv2 library"
   advantage is gone too; Go stays for the daemon on provenance crypto
   (stdlib Ed25519/ML-DSA, sigstore-go, go-tuf) and process
   supervision. If the Go↔iroh sidecar boundary proves painful in the
   Phase 0 spike, an all-Rust daemon is the fallback.
4. **Hard cap definition** (defaults; user can only lower):
   - CPU: ≤10% of total CPU time across all cores, 10 s window.
   - GPU: ≤10% busy duty over 10 s, and only while nothing else is
     using the GPU.
   - VRAM: ≤10% of VRAM, max 1 GiB. RAM: ≤10% of physical, max 2 GiB.
   - Disk (tile cache for others, only if storage/cache donation is
     opted in): ≤10% of free space, max 50 GiB.
   - Bandwidth: ≤10% of measured up and down capacity;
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
    only), so liability is that of a downloader/seeder of permissively
    licensed models: only manifests with `redistribute: true`, honour
    tombstones. Before Phase 3 opens Shared mode inference: legal
    review, donors serve only `general`-labelled models by default,
    abuse report button on every Shared mode answer, 18+ to donate.
    Shared mode serves only the curated signed catalogue; arbitrary
    user uploads are rejected (06 #35).
11. **Telemetry:** opt-in, aggregate, published schema, never prompts
    or model names tied to a user. Ask once, in plain words, at first
    run. Gate metrics (retention, fetch times) come from opt-in users
    plus usability studies.
12. **Infrastructure in v1:** maintainer runs one bootstrap index +
    HTTPS tracker, two iroh relays (connection setup only), and the
    update server. HTTPS fallback is the upstream host; a project
    mirror keeps models available if upstream deletes them. **Mirror
    (S2, 18 Dec 2026):** the project's existing dedicated server in its own
    container with its own upload cap, at no extra cost; Cloudflare R2
    (~US$4.50/month for 300 GB, no egress fees) is the standby if the
    server is lost or saturated. The same server can host one of the
    two iroh relays.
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
14. **Monetization launch order:** static sponsor zone at launch; premium
    servers 1–3 months after launch, starting small and only when early
    sponsor revenue and paid demand justify server cost; ad-boost last
    and only after the Phase 4 farming gate passes. Premium servers are
    maintainer-hosted GPU-backed nodes and funded separately, never from
    donated resources. Starting premium price: about US$8/month (revise
    with real server costs); reward pool 10% of revenue; credit→premium
    conversion off until the farming gate passes. Revenue beyond fixed
    costs, reserve and reward pool funds free network boost (#31).
15. **Business shape:** sole maintainer to start; take payments
    through a merchant-of-record payment provider so it handles
    global sales tax/VAT; GitHub Sponsors/Open Collective for
    donations. Form a company only once revenue justifies it.
16. **Governance:** monetization charter (04) lives in the repo;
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
    identifiers use `quiltmesh` / `qm` (SPEC). Before public launch:
    trademark search (US, EU, UK) and buy quiltmesh.com/.org/.app; if
    either fails, fall back to PitchIn.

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
    lower or disable any resource type. v1 donation is seeding
    (+ spot-check CPU later), with no donor-served inference. Phase 3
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
    Details in 04. *Why:* revenue should make the free network faster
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
      serving, no listener or router port mapping, no swarm traffic.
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
    public-good infrastructure funded under 04/06 #12/#31.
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
    on the manifest; Local `POST /api/embeddings` + `qm-embed` first; Shared
    mode later with dedicated `embed_*` messages, P5-sealed vector frames and
    donor warnings that cover embedding work. Vectors never appear in
    activity logs or receipts. Gate: cosine ≥ 0.999 vs a reference on a fixed
    sentence set (Q8_0 tolerance from S9, not bitwise). Tiler `embed`/`head`
    roles already exist (SPEC §2.1). Full design
    `docs/superpowers/specs/2026-12-20-embedding-models-design.md`; plan
    `docs/superpowers/plans/2026-12-20-embedding-models.md`. Not in v1/v2.
45. **Shared mode is slices only; maintainer nodes are a capped fallback**
    (20 Dec 2026; supersedes the whole-model clauses of #30/#34).
    - **Local mode:** the user runs the whole model privately at full
      resources. The user is not a donor; donation switches off.
    - **Shared mode:** the user is a donor under caps. They may have the
      full model file on disk because they downloaded it for Local use,
      but a volunteer donor never loads a whole model. It only loads
      model **slices** (pipeline stages/experts, cut like torrent pieces),
      each sized so the donor stays within 10% of its own RAM/VRAM and
      10% of its CPU/GPU time. Memory caps are a share of the machine's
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
## Still open

Blocking before Phase 0 development starts:

- **S4 signed install** and **S7 Rekor acceptance** are not started.
  **S5 sandboxed daemon** passes on Linux; on Windows isolation and caps
  pass, including seeding to peers on other machines; on macOS it passes
  with caps enforced by the governor's watchdog. S7 requires maintainer approval because
  entries are public and permanent. Code-signing certificates have lead
  time and should be ordered before S4.
- **S1:** symmetric/double NAT and the direct-path rate (a seeder
  behind carrier-grade NAT now works once fetches use the stable port;
  S5 real-internet run); volunteer
  connections; Windows/macOS runs; N6 with a reorder-free jitter model
  and real Wi-Fi (BBRv3 still fails loss+jitter in the netem lab);
  fixed-port/router-mapping and relay-migration behavior in the product
  path; capped multi-seeder behavior beyond N1.
- **S2:** week-long CDN allowlist re-check; N1–N3 and volunteer
  connections; reply on Hugging Face's anonymous egress allowance;
  public hostname/TLS exposure and a Caddy validation pass for the
  mirror.
- **S6:** Windows socket/loopback path and lifecycle; a browser pass
  beyond Chromium. (Same-user boundary: closed on Linux by S5.)
- **S5:** the desktop app/governor must report idle time
  (`PUT /api/idle`) and the power source (`PUT /api/power`) once the
  daemon runs sandboxed; UPnP mapping must be
  done by the governor or allowed through (S5 finding 3); Windows: daemon API over a named pipe when sandboxed,
  job memory-limit watchdog in the governor, an installer firewall rule
  for the container SID (unsolicited inbound is untested), GPU inside
  the AppContainer; macOS: the 2 s lease (a crashed governor leaves the daemon
  running), sandboxed seeding throughput and Metal on real hardware,
  App Sandbox entitlements on a signed build (S4); a tighter executor-only sandbox; UDP port limits on
  Landlock ABI 10 kernels; distributions without user cgroup
  delegation.
- **Donation policy:** whether donors get per-model allowlists for
  Phase 3 inference donation (beyond content-category opt-ins) is
  undecided (06 #29).
- **S8:** 24 CPU-hour fuzz run; wider real-file sample including MoE and
  split GGUF; per-model expert group-size tuning (`experts/<i>/<g>`
  grouping is implemented in tiler 0.3.0); hostile files fed to
  `llama-server` inside the S5 sandbox; ggml type-table comparison on each
  llama.cpp bump.
- **Protocol/product open items:** hosted bootstrap index publishing and
  production key custody / public Rekor acceptance and log deployment (S7), public tracker deployment with
  TLS, and legal review before Phase 3. Signed manifests/tiler
  lists/tombstones, signed tracker announces, multi-file manifests, the resume
  journal, parallel peer+HTTPS scheduling, battery/idle-only/metered pausing
  (metered where OS/tooling reports it), automatic UPnP/NAT-PMP/PCP mapping for
  the stable peer port, tracker health/stats probes and the live monthly
  upload meter are implemented in the MVP. Transparency inclusion-proof
  verification, hybrid-signed checkpoints and optional signed-catalogue proof
  enforcement (`internal/transparency`, `qm-sign verify-inclusion`,
  `qm-daemon -transparency-roots`) are implemented locally; the public Rekor
  SPIKE, production log and key custody remain open. The Local inference / Shared mode
  master switch (default Local; Shared gated and warning-confirmed; leaving
  stops seeds/sidecar and clears contribution flags) is implemented in the
  daemon/store/API and UI. The metadata-only model request/vote backend
  (`qm-requests`), v1 pairwise receipt/local reciprocity ledger primitives
  (`internal/reciprocity`, now used by the transfer scheduler for peer
  weighting and upload-slot tit-for-tat) and Phase 2 governor primitives
  (`internal/governor`) are implemented with tests; the separate `qm-governor`
  watchdog owns the persisted Shared-mode envelope and native approval token
  outside daemon state, authorizes short-lived leases over authenticated
  loopback IPC with fresh guard reports, daemon/transfer/executor paths fail
  closed when it is absent or dies, and an offline lower-only kill switch
  queues/reconciles leave-Shared updates; it launches the daemon through OS
  supervisor adapters with live envelope-linked limits and honest per-layer
  degraded reporting: Linux cgroup v2 CPU/memory/tasks + Landlock + seccomp
  with a separate uncapped Local-inference executor cgroup, Windows Job
  Object CPU/memory + memory-limit watchdog + AppContainer with named-pipe
  daemon API/watchdog IPC, Tauri loopback-to-pipe bridge and a separate
  uncapped local-executor helper Job, and macOS Seatbelt + QoS + libproc/cgo
  watchdog with a watchdog-excluded local-executor helper over an inherited
  socketpair fd; governor envelope/lease/guards/duty/
  admission are evaluated by the watchdog IPC and wired into seeding transfer,
  `ChatShared` donor execution and `/api/status`; the watchdog GPU/VRAM
  resource monitor samples `nvidia-smi` busy/VRAM (injectable sampler in
  tests), debits measured donor GPU-busy time into the GPU duty bucket, kills
  tracked donors largest-first above the VRAM cap (revoking leases), fails
  closed when metering/attribution is unavailable for active GPU donation, and
  never charges or kills untracked/Local GPU processes; separate upload and
  download network caps (`upPct`/`downPct`/Kbit/s overrides) are enforced by
  the sidecar's shared token buckets and restored on restart, and HTTPS
  fallback tile/shared-piece reads are paced by the same envelope down cap
  with a 250 ms burst (Local/unlimited mode unthrottled); operator
  role-certificate/revocation/possession primitives and daemon route labels
  are implemented in `internal/rolecert`, `qm-sign` and `qm-daemon` (hybrid
  roots, bounded fields/TTL, fail-closed revocation, node possession proofs,
  fail-closed per-request route labels in `/api/status` and chat SSE; Shared
  warm-route handshake/routing and seeding tracker-announce role
  certificate/possession verification implemented); the donor cache manager
  (`internal/cache`) enforces envelope `disk.maxBytes`/`maxFreePct` quotas with
  verified copies, strict 0600 metadata, LRU eviction and free-space reserve
  behind `/api/cache`, `/api/status` and Share & donate cache meters; verified
  donor slice population from successful Shared executor runs and partial
  cache-slice seeding are implemented; transparency inclusion
  proofs (`internal/transparency`) verify RFC 6962 paths against
  hybrid-signed pinned-log checkpoints, with `qm-sign verify-inclusion` and
  optional `-transparency-roots` signed-catalogue proof enforcement (public
  Rekor S7 spike/log deployment pending); Phase 3 protocol/state/relay-session
  primitives (`internal/cbor`, `internal/sharedproto`, `internal/sharedflow`,
  `internal/relaywire`) and audit/spot-check primitives (`internal/audit`) are
  implemented with tests, and threshold update verification with 48 h
  delay/rollback protection (`internal/update`, `qm-sign release`/
  `verify-update`/`denylist`/`verify-denylist`) is implemented (separate-host
  Shared executor evidence/iroh relay deployment/P4-P5 end-to-end evidence and
  update installer/key custody remain pending); production TLS HTTPS relay
  transport
  (`internal/sharednet` + `qm-relay`), separate requester/donor protocol
  drivers (`internal/sharednode`), `infer.ChatSharedTokens` and optional
  daemon single-session donor wiring (`-shared-donor-config`), daemon
  requester API (`POST /api/shared/chat`) with warmroute selection and
  over-wire signed receipt proposal/countersign exchange, ephemeral
  conversation-key ledger credit (`ApplyAsRequester`) and denylist lease
  voiding integration are implemented with loopback TLS P4/P5 tests (including
  a real two-daemon TLS relay acceptance test); warm-route/pipeline/shared-session/relay-config
  primitives (`internal/warmroute`, `internal/pipeline`,
  `internal/sharedsession`, `internal/sharedrun`, `internal/relayconfig`) plus
  local transparency log proof publication (`transparency.LocalLog`, `qm-sign
  log-append`/`log-proof`), verified catalogue publishing/index policy
  (`catalog.PublishSignedDir`, `catalog.IndexPolicy`), maintainer requests CLI
  + tombstone automation (`qm-requests-admin`, `/v0/admin/tombstone`) and the
  embedded `qm-requests /admin` maintainer console (same-origin CSP assets,
  token only in page memory) and metadata-only reciprocity meter
  (`/api/reciprocity` + Share & donate UI) are implemented with tests;
  in-process encrypted whole-model/pipeline protocol harness
  (`internal/sharedrun`), signed manifest tokenizer assets/local
  tokenize-detokenize and bounded chat-template rendering (`internal/tokenizer`,
  `/api/models/{id}/shared-chat`), sequential pipeline-stage requester
  tokenization/chat-template path with per-stage receipts, and the app Shared
  requester chat UI with placeholder protect/restore are implemented with
  tests; loopback TLS network P4/P5 tests cover
  `internal/sharednet`/`sharednode`
  and the governed llama-server `ChatSharedTokens` path; `POST /api/shared/chat`
  exposes over-wire signed receipt exchange and inbound ledger/denylist
  integration; signed tracker warm-route discovery is wired into donor
  announcing and requester selection, and manifests with validated optional
  pipeline descriptors drive a sequential token-ID pipeline-stage requester
  over relay-only `stage_*` sessions (separate-host packet capture, iroh
  relay/rendezvous deployment, advanced route/operator requester UI, and
  real GPU provider execution (non-CPU provider requests fail closed) and
  real-model MoE scale remain pending; resumable chunked stage streaming up to
  256 MiB per side is implemented);
  cache-backed seeding (StorageCache consent required, immediate stop, and
  verified donor-slice subsets seeded from populated slice entries) +
  automatic donor-slice cache population after successful Shared whole-model
  or pipeline-stage execution under the Disk opt-in + `qm-cache` CLI
  (including `prune` retention),
  recipient receipt collection at `POST /api/reciprocity/receipts`, pinned-
  auditor daemon denylist store (`-auditor-keys`/`-denylist-state`,
  `GET/POST /api/denylist`) with startup reconciliation + `OnRevoke` lease
  voiding in the ledger, `-activity-retention` metadata pruning, update
  lifecycle CLI/daemon `/api/update` state API, app SSE trust-label
  consumption, local sensitive-content warning + explicit chat export (plain
  warning/download; no Web Storage), AMD sysfs GPU fallback sampler,
  warm-route churn re-planning (`warmroute.Replan`/`Cache.Replan`) +
  `qm-route` CLI, private-network attestation policy/image-record primitives
  (`internal/attest`, `qm-sign image-record`/`verify-image-policy`), the
  `internal/attested` nonce-bound HTTPS attestation endpoint/client runtime
  with pluggable report issuer/`ReportVerifier`, attested X25519 key pinning
  in `sharednet` and whole/stage protocol sessions inside attested channels
  (vendor quote parsers and private-route daemon/UI wiring remain pending)
  and `qm-sign verify-relay-config` are implemented, with daemon `-relay-config`
  request-time relay certificate/revocation route filtering; P2/P8/P10
  privacy acceptance
  tests are wired into daemon/app CI; the daemon
  persists a bounded metadata-only 0600 activity log (fixed validated fields,
  no free text) merged with the watchdog's own bounded 0600 activity log
  (envelope updates, guard transitions, monitor kills without PIDs) in
  `/api/activity` and `/api/status`, with local fallback if the watchdog is
  unreachable; the app shows live CPU/GPU duty/VRAM meters, live RAM/disk and
  session peer-download meters, independent lower-only upload/download sliders
  and recent activity on Share & donate; the Tauri shell spawns the
  watchdog, shows an OS-native
  confirmation dialog, and the app Model requests page is wired through a
  daemon proxy to `qm-requests`. Hosted request-board deployment, manual
  cross-OS dialog validation and remaining protocol/UI wiring remain Phase 1–3
  work. The embedded maintainer console is served by `qm-requests /admin` when
  an admin token is configured.
  Warm-route whole-model/pipeline executor runtime (including DeepSeek-class
  MoE; protocol in `09`), production vendor-parser/route-deployed private
  network mode, and hosted third-party curated index workflow are not yet in
  the MVP. The remaining
  privacy requirements and tests in `08-privacy-and-data-protection.md`
  (cross-OS network capture P1, relay-only Shared inference transport,
  vendor attestation quote parsers/daemon private-route deployment,
  swap/runtime-wipe tests and full OS memory-wipe tests) are likewise not yet implemented
  or passing, except where noted in that document; local sensitive-content
  warning, explicit opt-in chat export and metadata/cache retention pruning
  are implemented.
- **ONNX stage executor runtime boundary (19 Dec 2026):** implemented
  `internal/onnx` strict bounded ONNX graph validation (op allowlist equality,
  control-flow/subgraph/function/training/sparse rejection, dtype/shape bounds,
  embedded tensor caps, external-data refs restricted to signed stage weight
  names), `internal/stageexec` verified stage file/tensor binding and strict
  bounded helper-process stdio framing with timeouts/buffer zeroization, and
  `cmd/qm-stage-exec` a separate CPU ONNX Runtime helper (dynamic output
  tensor, content-free errors, discarded stderr). `qm-daemon
  -shared-donor-config` accepts an optional `stage` field with
  `-stage-executor`/`-stage-onnxruntime`, verifies the signed stage
  graph/weights and descriptor binding at startup, announces tracker hints for
  that stage id, and serves `ServeStageDonor` with descriptor-pattern input
  validation, dynamic output spec, governor admission/duty/lease renewal and
  receipts. `sharednode.StageDonor` supports lease-aware dynamic executors.
  Tests cover hostile/oversize ONNX graphs, forged/mismatched ops and
  external-data paths, stage file tamper, helper protocol/timeout/output
  bounds, real ONNX Runtime Add execution, stage config validation and real
  daemon TLS-relay stage execution with receipt verification and tensor
  canary scans of logs/activity/state. Multi-tensor and chunked stage framing
  are now implemented: `tensor_index`/`tensor_count` name up to 64 inputs/
  outputs per step and `stage_input_chunk`/`stage_output_chunk` split/
  reassemble tensors up to 256 MiB total per side over ≤1 MiB wire frames with
  per-chunk hashes, sequence checks and full-tensor validation; preempted
  outputs resume on an alternate donor from optional `resume_tensor`/
  `resume_offset` offer boundaries while receipt validation binds the merged
  full output, and relay 429 back-pressure retries without dropping frames. A warm
  persistent `qm-stage-exec` process keeps up to 4 ONNX Runtime sessions
  cached per stage policy and restarts on error/timeout/daemon close while
  still re-validating signed files before each request. Descriptor-
  driven branching DAG orchestration (single prompt root, single token sink,
  multi-output stages, fan-in joins) is implemented with relay tests and a
  real-daemon multi-input ONNX join stage in a branching pipeline.
  Descriptor-driven MoE expert-group execution is implemented: optional
  `routing_tensor`/`top_k` metadata on `experts`, router-output integer
  selection (fail closed on out-of-range/duplicate/invalid routing), selected
  expert-slice fan-out to distinct donors, zero-fill synthesis for unselected
  slices, combine-stage aggregation and per-executed-stage receipts, covered
  by a TLS relay MoE routing test. Runtime donor queue/priority control is
  also implemented: bounded `queue_join`/`queue_pos`/`queue_leave` handshakes
  in `sharednode`, per-donor/per-session caps, active/ready reservations,
  optional priority verifier with fair round-robin, sliding-window rate
  limits, `Queue` wiring in whole/stage donors and daemon donor config,
  daemon requester `-shared-request-queue`, and TLS relay/unit tests;
  `internal/blindtoken` now also implements RFC 9474 blind-token issuance/
  redemption (device-authenticated TLS endpoint, pluggable `IssueAuthorizer`,
  per-device caps, pinned-key/epoch/denomination/expiry verification, bounded
  local spent set, <=512-byte proofs and queue `PriorityVerifier` adapter),
  and daemon `-shared-priority-issuers FILE` wires pinned token verifiers
  into donor `queue_join`; optional strict private 0600 `StatePath`
  persistence keeps issuer caps and verifier spent digests across restarts
  with atomic rollback, while public issuer service deployment/governance and
  multi-instance/HA state remain pending. Runtime whole-model
  spot checks are also implemented: whole-model donor top-k logprobs from
  llama-server (`ChatSharedTokensLogprobs`, bounded frames, fail-closed to
  tokens-only if mapping is not exact), bounded in-memory scheduling/replay
  loop with withheld data wiped after use, alternate-donor replay with a fresh
  ephemeral key and non-double-counted receipt, bounded top-k divergence
  comparison, metadata-only results, `Ledger.VoidLease` on mismatch,
  `-shared-spot-checks` daemon wiring, `GET /api/spot-checks` and a real
  two-donor TLS relay test; pipeline stage hidden-state/logit spot checks are
  implemented with bounded in-memory alternate-donor replay, cosine/exact
  comparison, lease voiding and transient tensor wipe. Real-model tolerance
  calibration and signed denylist publication remain pending. Remaining: real-model
  accuracy vs llama.cpp, real-model hidden/KV state behavior and tolerance
  (metadata checkpoint refs, stage retry/recompute on churn and fixed-shape
  hidden/KV `states` bindings with requester-driven multi-step decode are
  implemented), real GPU/accelerator execution-provider support (allowlisted
  `cuda`/`tensorrt`/`coreml`/`dml`/`openvino`; unknown names and missing ORT
  EPs fail closed with no silent CPU fallback; real-GPU measurements open) and real
  DeepSeek-class MoE
  scale/placement measurements
  (Phase 3 gates in 05 still unpassed). Warm `qm-stage-exec` process/session
  reuse (bounded LRU of 4 CPU sessions, revalidation per request) is
  implemented and tested.
- **Shared mode inference measurements:** set Phase 3 throughput targets
  from spikes under default 10% duty caps; measure full DeepSeek-class MoE
  home-swarm bandwidth/latency (start co-located/boost, then volunteers);
  resolve `09-shared-inference-routing.md` §9 (arbitrary tokenizer formats,
  formal pipeline manifest version/full DAG and MoE scale fields,
  KV/checkpoint rules, warm-route ticket format, relay cost/performance,
  blind-token credits, DeepSeek partition sizes, relayed streaming framing).
- **Catalogue/request operations:** the metadata-only request-board service
  (`qm-requests`) is implemented, but hosted deployment, app page and
  maintainer moderation UI are not built; final request/vote anti-abuse
  tuning, moderation SLA/runbook and whether optional third-party curated
  indexes are offered in-app remain operational decisions (`10` §6–8).
- **Brand/legal:** trademark search and domain purchase for Quiltmesh
  before any public release (06 #19).

Non-blocking for development: credit-ledger format, compiler cost-model
calibration and real-model/MoE scale ONNX pipeline runtime remain scheduled
for Phase 1/3 per 05; the baseline compiler cost model and plan generator
exist in `internal/compiler` / `qm-plan`, and the multi-tensor/branching/MoE
CPU ONNX Runtime helper boundary exists in `internal/onnx`,
`internal/stageexec`, `cmd/qm-stage-exec` and `internal/sharedrequester`.

## Name research

Research record (17–18 Dec 2026; search results not re-verified since):
- Taken/crowded: Seedloom, TileLoom, MeshLoom, ShardLoom, Peerloom,
  SwarmMesh, OpenMesh, Seedvault, Hearthloom, Patchloom; Seedcommons
  (Seed Commons loan-fund network), Hearthseed (household app + RPG),
  Hyphamesh (HyphaMESH networking products).
- Survivors: Quiltmesh (no exact-name product found), Tessmesh (no
  exact name, but "Tessera" crowded in AI inference), Weightcommons
  (no collision notes recorded — check).
- "Open Weights Network" / "Open Weights Layer" (OWL), checked 17 Dec
  2026: no exact-name product found, but "open weights" is a generic
  industry term (OSI, Microsoft, NVIDIA, OpenAI use it; OSS Capital
  runs an Open-Weights Definition project) — descriptive, hard to
  protect or rank for. Fine as a tagline. "OWL" as the product name is
  crowded: W3C Web Ontology Language; CAMEL-AI's OWL open-source agent
  framework; several 2026 US AI-software trademark filings (OWL, OWL.I,
  OWLLO — the last covers software for running ML models); Owlto
  Finance's OWL crypto token (clashes with token-free positioning).
  OK as an internal codename only. Also: OpenWeight (openweight.com,
  checked 17 Dec 2026) is an active decentralized open-weight-model
  network — anything "Open Weight(s)…" now risks direct confusion.
- Plain-English batch, checked 18 Dec 2026 (web search only):
  - **PitchIn** — "everyone pitches in"; no exact-name product found.
    Near names: Pitchit (AI sales), PitchIntel. Best plain-English option.
  - **Stone Soup** — folk tale of everyone adding an ingredient; perfect
    metaphor, but taken by the UK Dstl open-source tracking framework and
    the game Dungeon Crawl Stone Soup; tale not known everywhere.
  - **Commonpot** — no exact name; "Our Pot" shared-expense app nearby;
    "pot" reads as cannabis in the US. Weak.
  - Rejected: Potluck (crowded, incl. a local-AI knowledge platform and an
    AI recipe app); Barnraiser (food crowdfunding site; BarRaiser AI
    hiring); Hearthshare/Kinshare (no exact hits, but Hearth*/Kin*
    family-care apps crowd them); Allotment (UK-only meaning, generic);
    ChipIn (reads as hardware amid AI-chip companies).
  - Quiltmesh re-check: still no exact name, but "Quilt" is busy in AI
    and one Quilt product does container mesh networking.
- AMAN ("Agent Mesh All Network"), checked 18 Dec 2026: rejected.
  Aman Group (Aman Resorts) holds AMAN marks across many classes and
  has enforced them against unrelated businesses; several AI/software
  products already use the name (legal AI, a compliance platform, an AI
  sales assistant); common given name, so weak search ranking. "Agent
  mesh" also misdescribes the product (we don't run agents) and is a
  crowded term (Solace Agent Mesh, Google Agent Mesh, several AgentMesh
  projects).
- Retro names (SoulInfer, NapsTensor, KaZaaM, LimeInfer, NapstAI,
  OpenGnutella, …): rejected — piracy-era names read as risk to
  ordinary users, app stores and code-signing reviewers. Ultrapeer
  kept as internal role term. Generic Swarm*/Peer*/Node* names: weak
  ownability, crowded.
