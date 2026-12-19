# Vision

One app for ordinary people — home PCs and laptops, home connections,
non-technical users. Institutions are out of scope, not a later tier.
Search for a model, click run, and the network
figures out the rest — download it, relay it, split it, cache it — based
on your hardware, connection, quality/trust/speed preferences, and how
much you opt in to contribute back. A machine is a consumer by default;
each user can opt in to seeding, a bounded tile cache for others, and/or
compute donation, within a hard cap the user sets and the app cannot
exceed. Models are stored locally only when the user chooses to download
or run them, or explicitly opts in to cache/share them (06 #28).

## Pillars

1. **Discovery without a gatekeeper.** Signed model manifests (publisher
   identity, license, tile hashes) anchored in a transparency log;
   competing curated indexes as views; indexes' HTTPS trackers, LAN
   discovery and peer exchange only for peer lookup.
   LimeWire ease without its spam/malware/legal failure mode.
2. **Distribution as tiles.** BitTorrent-style swarming of model-aware
   tiles (verified byte ranges of the upstream files, cut at layers/
   experts) over our own encrypted QUIC protocol — not the BitTorrent
   protocol, which some ISPs block or throttle. Home LAN first, internet
   peers second, plain HTTPS from the upstream host always available as
   the fallback. Verify every chunk on arrival; seed within caps.
3. **A budget compiler as the brain.** Per request it decides: run local,
   fetch tiles, relay layers, draft+verify, queue slow on the public
   swarm, or batch volunteer-style — optimizing across memory, network,
   quality (≤10% loss budget), privacy/trust tier, and speed.
4. **The network is one shared model library and inference server.**
   A user never needs to hold the whole model — not to store it, not to
   run it. A user with a weak laptop, an ARM device or no spare disk
   picks a model and chats; the network answers. Storage is already
   split: tiles spread across seeders and opt-in caches. Inference is
   split too: a donor that holds the whole model serves the request
   (whole-model routing); a model too big for any donor runs as a
   pipeline of stages, each on a different donor holding only its
   ~1 GiB slice. Speeds: local instant; LAN/private relay; public
   swarm (whole-model routing, then pipeline, queued); BOINC-style
   batch with quorum. Slower is acceptable; that is what makes
   heterogeneous/CPU donors and churn survivable. By default a network
   chat is readable only by its user: private mode runs on attested
   confidential hardware. Community mode on ordinary donors is an
   explicit per-conversation opt-in (the donor can read the prompt),
   and every answer is labelled with who can read it.
5. **Progressive acquisition.** Relay today while the tiles you actually
   use download in the background, until the model becomes local.
   Use becomes ownership.
6. **Reciprocity without money.** Donate seeding/storage/CPU/bursty GPU
   inside your envelope; earn non-transferable, decaying priority.
   No token, no emissions, no speculation, no mercenary supply.
7. **Resource governor as social contract.** Opt-in donation, hard
   ceiling (~10% background), user can only lower it, enforced outside
   the daemon, visible meters, pause/kill anytime.
8. **Anti-hijack by construction.** No arbitrary code or workloads,
   sandboxed executors, signed threshold updates, no central control
   plane or admin keys, no liquid reward worth farming.
9. **Monetize speed, never access.** Free local unlimited; free swarm
   fair-use; ad-boost and premium servers for faster/private inference.
   Revenue funds public-good infrastructure and the maintainer; as it
   grows, surplus buys boost capacity (egress, GPU and CPU nodes) for
   the free network — never a dependency, never sold.

## Non-goals

- No cryptocurrency, token, L1, staking, slashing, or emissions.
  (Underlying distributed-systems technology only.)
- No BitTorrent wire protocol, public trackers or DHT (ISP blocking);
  no disguising traffic as something else.
- No DHT keyword search; no pickle; no gated/non-redistributable
  model redistribution; no transferable reputation/credits.
- No new inference engine; build on llama.cpp/MLX/ONNX-class runtimes.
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
