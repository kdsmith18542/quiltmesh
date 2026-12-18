# Quiltmesh

Planning docs for a token-free network and app for open AI models,
built for ordinary people (not institutions): LimeWire-style discovery,
BitTorrent-style tile distribution, tiered local/home-LAN/public
inference (slow is acceptable), compiler-aware fetch and placement,
opt-in hard-capped resource donation, reciprocity credits instead of a
token, and light monetization (sponsor zone, ad-boost, premium servers)
that never paywalls access.

Status: exploration/planning only. No code yet. Decisions recorded
from the project owner, 17 Dec 2026. These are design docs, not implementation
specs — manifest schema, wire protocol, compiler cost model and
credit-ledger format are the next layer down (see 06).

## Docs

- [00-vision.md](00-vision.md) — the unified vision and non-goals
- [01-architecture.md](01-architecture.md) — daemon, compiler, tile store, transfer, inference, roles
- [02-stack-decision.md](02-stack-decision.md) — software stack choices and rationale (web-verified; spikes pending)
- [03-security-and-governor.md](03-security-and-governor.md) — anti-hijack design, donation envelope, hard cap
- [04-monetization.md](04-monetization.md) — tiers, ads, premium, rewards, charter
- [05-roadmap-kill-gates.md](05-roadmap-kill-gates.md) — phased spikes with kill gates
- [06-decisions.md](06-decisions.md) — accepted decisions, name shortlist, open decision queue
- [07-phase0-spikes.md](07-phase0-spikes.md) — the 8 pre-Phase 0 spikes (question, method, pass line, fallback, timebox) and the Phase 0 test plan
- [SPEC.md](SPEC.md) — protocol spec v0 draft: tiles, manifest, peer discovery, transfer (own QUIC protocol + HTTPS fallback), wire messages, receipts

## Evidence base

Three deep audits, 17 Dec 2026 (reports under `~/workspace/research_notes/`,
outside this folder — copy summaries and source links in before going
public): relay-mesh compressed inference; crypto/BitTorrent tile swarm;
token-free open-weights network. Plain torrent mirroring is taken
(PirateFace/OpenFace/NostrFace); relay alone is taken
(Mesh-LLM/SwarmLLM/Prima.cpp/Parallax); the conjunction — discovery +
tile swarm + budget compiler + tiered inference + reciprocity +
governor in one mass-user app — is the unoccupied combination.

Corrections from the audits that the design depends on:
- Speculative decoding collapses below ~0.8 draft acceptance — optional,
  never load-bearing.
- On WAN, recomputing beats migrating KV cache.
- 4-bit weights + 8/4-bit KV is the quality sweet spot.
- Signed receipts don't prove correct computation; spot checks do.
- Activations leak prompts on the public tier.
- Listing count ≠ seed health.
- Decentralized paid inference is taken too: OpenWeight
  (openweight.com, checked 17 Dec 2026) runs a token-rewarded ($OPEN)
  GPU-provider network with TEE "private inference", plus data-labelling
  and training markets. Opposite bets to ours on token, audience
  (GPU miners vs home users) and local-first; it confirms the space,
  and its TEE privacy pitch is the bar our public tier will be judged
  against.
- Plain torrent mirroring is not unique (PirateFace/OpenFace/NostrFace/
  Seedvault exist).
