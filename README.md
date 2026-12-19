# Quiltmesh

Quiltmesh is a token-free network and desktop app for open AI models,
built for ordinary people on home PCs, laptops and home connections
(institutions are out of scope): LimeWire-style discovery,
BitTorrent-style tile distribution, private Local inference and opt-in
Shared mode inference (no model download needed; warm whole-model and
stage/expert warm routes, with DeepSeek-class MoE as the long-term
target), opt-in hard-capped resource donation, reciprocity credits
instead of a token, and light monetization (sponsor zone, ad-boost,
premium servers) that never paywalls access.

**Status (18 Dec 2026): local + LAN/tracker P2P MVP working.** Design
documents, the protocol draft (v0.3) and six of the eight pre-Phase 0
spike reports (S1, S2, S3, S5, S6, S8; with open follow-ups
recorded in their reports and in 06; S5 also covers Windows and macOS) are in
place; S4 signed install
and S7 transparency log are not started. Throwaway spike
code lives under `spikes/`, the loopback-only mirror under
`infra/mirror/`, the Tauri v2 + React/TypeScript desktop UI under `app/`,
the Go daemon MVP under `daemon/` (preview catalogue, verified HTTPS tile
downloads, GGUF validation, local CPU llama-server supervisor with
streaming chat, loopback API with token/Host/Origin checks), the
productized iroh transfer sidecar under `sidecar/`, and a minimal Go peer
tracker under `daemon/cmd/qm-tracker`. A two-daemon local test downloaded
Qwen3 0.6B with peers+HTTPS in parallel in 11.4s with **73% of bytes from
the peer** and matching SHA-256; LAN mDNS discovery was verified between
two sidecars; a five-seeder loopback lab at the default 10% upload cap
reached 98.8% of allowed supply with HTTPS off (peer pieces 256 KiB, a
crash-restarting sidecar automatically reseeds opted-in models). DSSE
Ed25519 + ML-DSA-65 manifests, signed tiler lists and tombstones load via
`-signed-catalog` + pinned `-trust-roots`; tracker announces are
Ed25519-signed; seeding enforces a persistent 50 GiB/month cap, pauses on
battery, on metered connections where detected, and while the user is active
(idle-only; unknown idle/power state fails closed, with supervisor reports via
`PUT /api/idle` and `PUT /api/power`), uses a stable UDP port (`-p2p-port`)
for seeding and fetching with automatic UPnP/NAT-PMP/PCP router mapping, and
can use configured iroh relays for hole punching while refusing relayed bulk.
Single- and multi-file manifests download, resume, verify and seed per file.
The separate `qm-governor` watchdog owns the persisted Shared-mode envelope in
a governor-owned directory, authorizes short-lived donor leases over
authenticated loopback IPC with fresh guard reports, enforces lower-only UI
updates vs native-token approvals, and supervises the daemon on Linux
(cgroup v2 CPU/memory/tasks limits linked to live envelope updates + Landlock/
seccomp, with Local inference in a separate uncapped executor cgroup), Windows
(Job Object CPU/memory + completion-port memory-limit watchdog + AppContainer
with named-pipe daemon API/watchdog IPC and a separate uncapped local-executor
helper Job) and macOS (Seatbelt + background QoS + libproc/cgo process-tree
watchdog with a watchdog-excluded local-executor helper over an inherited
socketpair fd), with honest degraded-layer reporting; `qm-daemon`
fails closed to Local-only when the watchdog is unavailable and the Tauri shell
starts it alongside the daemon. Production signing-key custody,
transparency-log proofs (S7), capped cgroup wiring for the
future shared donor executor (Linux S5 adapter + local split are implemented),
signed
installers, Shared mode warm-route inference, private network mode, the
curated model request/vote hosted deployment/maintainer console (the
metadata-only request/vote API/CLI and app page are implemented), v1 receipt/ledger
protocol and UI wiring (deterministic-signed receipt and local ledger
primitives are tested), manual cross-OS native-dialog validation (persisted
governor-owned envelope, lower-only UI updates, Tauri OS-native approval
dialog and token-gated native raise/enable path are wired into seeding, donor
`ChatShared` execution and status metadata) and the remaining privacy
acceptance tests (08; Linux daemon process/socket-capture P1 regression now
covered, cross-OS packet capture/real-network evidence still pending) are
still pending. Local inference is the default; Shared mode is an explicit
opt-in that gates seeding and P2P/sidecar traffic. Decisions are recorded in
[06-decisions.md](06-decisions.md).

## Docs

- [00-vision.md](00-vision.md) — the unified vision and non-goals
- [01-architecture.md](01-architecture.md) — daemon, compiler, tile store, transfer, inference, roles
- [02-stack-decision.md](02-stack-decision.md) — software stack choices and rationale (verified; see spike results)
- [03-security-and-governor.md](03-security-and-governor.md) — anti-hijack design, donation envelope, hard cap
- [04-monetization.md](04-monetization.md) — tiers, ads, premium, rewards, charter
- [05-roadmap-kill-gates.md](05-roadmap-kill-gates.md) — phased spikes with kill gates
- [06-decisions.md](06-decisions.md) — accepted decisions, name research, open items
- [07-phase0-spikes.md](07-phase0-spikes.md) — the 8 pre-Phase 0 spikes (question, method, pass line, fallback, timebox), status and the Phase 0 test plan
- [08-privacy-and-data-protection.md](08-privacy-and-data-protection.md) — normative privacy/data-handling requirements and acceptance tests (mode boundary, logging, retention, Shared relay path, donor/relay duties)
- [09-shared-inference-routing.md](09-shared-inference-routing.md) — Shared mode whole-model/pipeline protocol, warm routes, DeepSeek-class MoE slicing, duty-window execution, receipts and acceptance plan
- [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md) — curated signed catalogue, advisory model requests/votes workflow, review/moderation, no-upload policy and third-party indexes
- [11-resource-governor-design.md](11-resource-governor-design.md) — Shared mode envelope, duty-window/burst scheduler, admission control, per-OS enforcement, metering and Phase 2 work packages
- [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md) — identity layers, pairwise reciprocity ledger, receipts/work weighting, portable receipts, blind priority tokens, anti-farming and acceptance tests
- [13-relay-operator-runbook.md](13-relay-operator-runbook.md) — iroh relay operational/privacy runbook: topology, TLS/deploy, retention, capacity/SLOs, incidents, third-party onboarding and acceptance checklist
- [SPEC.md](SPEC.md) — protocol spec v0 draft: tiles, manifest, peer discovery, transfer (own QUIC protocol + HTTPS fallback), wire messages, receipts
- [spikes/results/](spikes/results/) — measurement reports for completed spikes (S1, S2, S3, S5, S6, S8)
- [infra/mirror/README.md](infra/mirror/README.md) — project HTTPS mirror deployment notes
- [app/README.md](app/README.md) — Phase 0 desktop UI (Tauri v2 + React/TypeScript, wired to daemon API)
- [daemon/README.md](daemon/README.md) — Phase 0 Go daemon MVP (catalogue, verified downloads, local llama-server API)
- [sidecar/README.md](sidecar/README.md) — productized iroh transfer sidecar (verified pieces, seeding, LAN/tracker discovery)

## Evidence base

The design rests on three background research reviews (17 Dec 2026):
relay-mesh compressed inference; crypto/BitTorrent tile swarm; and
token-free open-weights networks. Research notes and source links are
kept in the project archive and must be checked into this repository
before any public release.

Plain torrent mirroring is taken (PirateFace/OpenFace/NostrFace); relay
alone is taken (Mesh-LLM/SwarmLLM/Prima.cpp/Parallax); the conjunction —
discovery + tile swarm + budget compiler + tiered inference + reciprocity
+ governor in one mass-user app — is the unoccupied combination.

Findings from the research that the design depends on:
- Speculative decoding collapses below ~0.8 draft acceptance — optional,
  never load-bearing.
- On WAN, recomputing beats migrating KV cache.
- 4-bit weights + 8/4-bit KV is the quality sweet spot.
- Signed receipts don't prove correct computation; spot checks do.
- Activations leak prompts on the public tier.
- Listing count ≠ seed health.
- Decentralized paid inference is also established: OpenWeight
  (openweight.com, checked 17 Dec 2026) runs a token-rewarded ($OPEN)
  GPU-provider network with TEE "private inference", plus data-labelling
  and training markets. It makes opposite bets on token, audience
  (GPU miners vs home users) and local-first; it confirms the space,
  and its TEE privacy pitch is the bar the public tier will be judged
  against.
- Plain torrent mirroring is not unique (PirateFace/OpenFace/NostrFace/
  Seedvault exist).

## License

GNU Affero General Public License v3.0 or later (AGPL-3.0-or-later) — see
[LICENSE](LICENSE). The code, client and protocol documentation are
copyleft so a modified network service must offer its users the
corresponding source (06 #36). Third-party code vendored under `spikes/`
keeps its own license headers; the Quiltmesh name is subject to
trademark search before public release (06 #19).
