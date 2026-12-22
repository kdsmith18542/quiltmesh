# Vision

One app for ordinary people — home PCs and laptops, home connections,
non-technical users. Institutions are out of scope, not a later tier.
Search for a model, click run, and the app either
downloads it for private **Local inference** or — only if the user opts
into **Shared mode** — runs it on the shared swarm or contributes
capacity back. A machine starts in Local inference: nothing is shared
or donated. Shared mode is a separate, explicit opt-in; within it each
user chooses which resources to contribute (seeding, a bounded tile
cache for others, CPU/GPU inference stages) within hard caps the user
sets and can only lower (except an opt-in idle boost to 20%, 06 #49).
Models are stored locally only when the user
chooses to download or run them, or explicitly opts in to cache/share
them (06 #28, #33).

## Pillars

1. **Discovery without a gatekeeper.** Signed model manifests (publisher
   identity, license, tile hashes) anchored in a transparency log;
   competing curated indexes as views; indexes' HTTPS trackers, LAN
   discovery and peer exchange only for peer lookup.
   LimeWire ease without its spam/malware/legal failure mode. Users
   submit/vote on model requests; maintainers review license, upstream
   and safety before tiling/signing/publishing. Arbitrary user uploads
   are not accepted into the shared catalogue (06 #35).
2. **Distribution as tiles.** BitTorrent-style swarming of model-aware
   tiles (verified byte ranges of the upstream files, cut at layers/
   experts) over our own encrypted QUIC protocol — not the BitTorrent
   protocol, which some ISPs block or throttle. Home LAN first, internet
   peers second, plain HTTPS from the upstream host or mirror always
   available as the fallback. Verify every chunk on arrival. Local
   inference uses the verified HTTPS/mirror path and shares nothing
   unless the user turns on "Share my downloads" (06 #47);
   Shared mode adds peer transfer, seeding and warm stage caches within
   caps.
3. **A budget compiler as the brain.** Per request it decides: run Local
   inference, request a warm Shared mode route (a stage/expert pipeline
   across donors, or a maintainer-node fallback), fetch tiles,
   draft+verify, queue, or batch
   volunteer-style — optimizing across memory, network, quality (≤10%
   loss budget), privacy/trust tier, and speed.
4. **The network is one shared model library and inference server.**
   In Local inference a user runs their own model, whole, at whatever rate
   and settings they choose; nothing is shared or donated, and the user is
   not a donor. In Shared mode a user can pick a model and chat without
   downloading or running it locally: Shared mode has its own chat, which
   routes to the serverless swarm and, when needed, to maintainer nodes.
   Storage is spread across opted-in caches, and inference runs as a
   requester-coordinated pipeline of stage/expert **slices** across donors —
   models are cut into pieces, like torrents, so no donor ever loads a
   whole model. Each slice is sized so a donor stays inside its caps: at
   most 10% of its own RAM/VRAM and 10% of its CPU/GPU time (up to 20%
   while idle with the opt-in boost, 06 #49). A donor may
   have the full model file on disk because they downloaded it for Local
   use, but in Shared mode it only ever loads slices. Maintainer nodes
   (project-run bootstrap capacity, CPU-only and capped at 25% CPU) fill
   missing slices while the swarm is small and serve small models when no
   pipeline can form; they are a fallback, not the inference server.
   DeepSeek-class MoE is the long-term target. Speeds: local instant;
   LAN/private relay; Shared mode pipelines queued and slower under caps;
   BOINC-style batch with quorum. Slower is acceptable; that is what makes
   heterogeneous/CPU donors and churn survivable. Local inference is the
   private option. Shared mode is explicitly labelled: ordinary donors can
   read what they compute (encrypted relays protect transit and IP
   linkage, not the donor's machine). Premium ad-backed inference servers
   come after launch; private network mode later runs only on attested
   confidential hardware (premium servers, rare donors).
5. **Progressive acquisition.** In Shared mode the swarm can serve the
   model while the tiles you actually use download in the background,
   until the model becomes local for private Local inference. Use becomes
   ownership.
6. **Reciprocity without money.** In Shared mode, donate seeding/storage/
   CPU/bursty GPU inside your envelope; earn non-transferable, decaying
   priority. No token, no emissions, no speculation, no mercenary supply.
7. **Resource governor as social contract.** Donation exists only in
   Shared mode and is opt-in per resource; sliding-window duty caps
   (~10% with bounded bursts and preemption) and a memory cap of 10% of
   the machine's own RAM/VRAM, user can only lower them (except the
   opt-in idle boost to 20%, 06 #49),
   enforced outside the daemon, visible meters, pause/kill anytime.
   Local inference is never donation.
8. **Anti-hijack by construction.** No arbitrary code or workloads,
   sandboxed executors, signed threshold updates, no central control
   plane or admin keys that can make a node run anything (a central route
   planner only suggests signed, allowlisted slices; 06 #52), no liquid
   reward worth farming.
9. **Monetize speed, never access.** Free Local inference unlimited;
   Shared mode free fair-use; ad-boost and premium servers for faster/
   private network inference. Revenue funds public-good infrastructure
   and the maintainer; as it grows, surplus buys boost capacity (egress,
   GPU and CPU nodes) for the free network — never a dependency, never
   sold.

## Non-goals

- No cryptocurrency, token, L1, staking, slashing, or emissions.
  (Underlying distributed-systems technology only.)
- No BitTorrent wire protocol, public trackers or DHT (ISP blocking);
  no disguising traffic as something else.
- No DHT keyword search; no pickle; no gated/non-redistributable
  model redistribution; no arbitrary user-uploaded models in the shared
  catalogue; no transferable reputation/credits.
- No inference engine from scratch; Local mode uses llama.cpp and Shared
  mode slice executors build on ggml (06 #50).
- No institutional product: no enterprise tier, managed LAN caches,
  support contracts or institutional revenue.
- No paywalling local use or basic distribution; no tracking ads.
- No global kill switch (it is itself a hijack target).

## Why now / why unique

Each piece alone is taken (see audits). Nobody combines discovery +
tile swarm + joint budget compiler + tiered inference + reciprocity +
governor in one mass-user app. Impact concentrates where centralized
CDN economics/availability break: release-day fan-out, low-bandwidth
and metered home users, households sharing one download, preservation,
delta updates — plus slow free access to models too big for one home
machine.
