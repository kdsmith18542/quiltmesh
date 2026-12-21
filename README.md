# Quiltmesh

Quiltmesh is a token-free network and desktop app for open AI models,
built for ordinary people on home PCs, laptops and home connections
(institutions are out of scope): LimeWire-style discovery,
BitTorrent-style tile distribution, private Local inference and opt-in
Shared mode inference (no model download needed; its own chat routes to
a swarm of donors each running only slices of a model inside 10% caps,
with capped CPU-only maintainer nodes as a fallback; DeepSeek-class MoE is
the long-term target), opt-in hard-capped resource donation, reciprocity credits
instead of a token, and light monetization (sponsor zone, ad-boost,
premium servers) that never paywalls access.

Public project infrastructure (20 Dec 2026): `https://mirror.quiltmesh.com`,
`https://tracker.quiltmesh.com`, `https://requests.quiltmesh.com`,
`https://catalog.quiltmesh.com`, `https://updates.quiltmesh.com`,
`https://relay1.quiltmesh.com` and `https://relay2.quiltmesh.com`, plus an operator seed node announcing the two
built-in preview models to the tracker (see `infra/server/README.md`).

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
updates vs native-token approvals, runs the GPU/VRAM resource monitor (NVIDIA
`nvidia-smi` sampler with injectable tests; measured GPU-busy duty debit for
registered donors and tracked-donor VRAM limit kill/lease revocation),
persists a metadata-only local activity log (fixed validated fields, no free
text) merged with the watchdog's envelope-update/guard/monitor-kill log,
enforces separate upload/download sidecar token buckets from envelope
speed toggles/overrides and paces HTTPS fallback reads to the Shared-mode
download cap; enforces donor cache quotas/eviction in `internal/cache`; provides
operator role-certificate/revocation/pinned-root primitives in
`internal/rolecert` and `qm-sign` with fail-closed daemon route labels
(`/api/status` and chat SSE), transparency inclusion-proof verification in
`internal/transparency` (optional signed-catalogue proof enforcement, local
`LocalLog` checkpoints/proof bundles via `qm-sign log-append`/`log-proof`),
Phase 3 protocol/session/padding/audit primitives (`internal/cbor`,
`internal/sharedproto`, `internal/sharedflow`, `internal/relaywire`,
`internal/audit`), warm-route/pipeline/shared-session/relay-config/attestation
primitives (`internal/warmroute` with churn re-planning + `qm-route`,
`internal/pipeline`, `internal/sharedsession`,
`internal/sharednet` TLS relay transport + `qm-relay` + `internal/sharednode`
requester/donor drivers + `infer.ChatSharedTokens`, daemon
`-shared-donor-config` single-session donor wiring (signed ONNX pipeline
stage via `internal/stageexec` + `qm-stage-exec` CPU ONNX Runtime helper with
strict `internal/onnx` graph validation; whole-model only on certified
maintainer nodes, 06 #45),
`POST /api/shared/chat`
requester API with warmroute selection + over-wire signed receipt exchange +
ephemeral-conversation-key ledger credit/denylist voiding,
`internal/sharedrun` in-process encrypted whole/pipeline protocol harness,
`internal/relayconfig` + `qm-sign verify-relay-config` and daemon
`-relay-config` relay-role/revocation route pinning, private-network
nonce/session-key attestation handshake + pinned attested relay peers
(`internal/attested` + `internal/sharednet`), bounded
donor-queue/rate/fairness runtime (`sharednode` queue + daemon `queue` config
/ `-shared-request-queue`), RFC 9474 blind-token issuance/redemption and
daemon donor queue priority verification (`internal/blindtoken` +
`-shared-priority-issuers`), runtime whole-model and pipeline-stage
hidden-state/logit spot-check scheduling/replay (`internal/audit` +
`infer.ChatSharedTokensLogprobs` + daemon `-shared-spot-checks`/
`GET /api/spot-checks` with metadata-only results, in-memory tensor wipe and
lease voiding on mismatch), `internal/attest` +
`qm-sign image-record`/`verify-image-policy`), verified catalogue
publication/index-policy primitives, maintainer
`qm-requests-admin`/tombstone automation + embedded `qm-requests /admin`
maintainer console (same-origin CSP assets, token only in page memory),
metadata-only reciprocity meter API/UI + daemon receipt-collection API +
pinned-auditor denylist lease voiding (`/api/reciprocity/receipts`,
`/api/denylist` plus canonical bundle import, `/api/reciprocity/portable`),
`qm-cache` (add/list/stats/remove/enforce/prune) and
cache-backed seeding, activity/cache retention pruning, Linux AMD sysfs
fallback GPU metering, daemon update verification API, app consumption of
daemon SSE trust labels, local sensitive-content warning + placeholder-swap
helper + explicit per-chat export, and threshold update/delay/rollback
verification (`internal/update`); and
serves live CPU/GPU duty/VRAM/RAM/disk/peer-download meters plus recent
activity in the app, and supervises the daemon on Linux
(cgroup v2 CPU/memory/tasks limits linked to live envelope updates + Landlock/
seccomp, with Local inference in a separate uncapped executor cgroup), Windows
(Job Object CPU/memory + completion-port memory-limit watchdog + AppContainer
with named-pipe daemon API/watchdog IPC and a separate uncapped local-executor
helper Job) and macOS (Seatbelt + background QoS + libproc/cgo process-tree
watchdog with a watchdog-excluded local-executor helper over an inherited
socketpair fd), with honest degraded-layer reporting; `qm-daemon`
fails closed to Local-only when the watchdog is unavailable and the Tauri shell
starts it alongside the daemon. Production signing-key custody and public
Rekor S7 acceptance/log deployment, signed
installers, Shared mode warm-route/executor runtime wiring (Phase 3 wire/
session/padding/audit/update/attestation primitives exist in `internal/` with
tests; loopback TLS production transport/requester/donor drivers, governed
llama-server token executor (Shared execution remains in the daemon's capped
scope and never uses the uncapped Local executor helper/cgroup), daemon
requester API and over-wire signed receipt ledger/denylist wiring are
implemented and loopback-tested; signed tracker warm-route discovery,
sequential donor session rotation, signed manifest tokenizer assets with
bounded chat-template rendering, local tokenize/detokenize and the app Shared
requester chat with in-memory placeholder protect/restore are wired, plus a
manifest-descriptor sequential pipeline-stage requester path; operator role-certificate and
session-bound possession verification on Shared warm-route hints with
per-route labels and on daemon seeding tracker announces verified by pinned
tracker roots; cross-host P4 relay-only transport evidence passed on 20 Dec
2026 (`spikes/results/P4.md`) and cross-host P5 padding/cadence/steady-stream
evidence passed 7/7 the same day (`spikes/results/P5.md`) and the iroh
connection-setup relay is deployed at `https://relay1.quiltmesh.com/iroh/`
(`infra/server/quiltmesh-iroh-relay.toml`; a second independent iroh relay
is still open); meanwhile advanced route/operator requester UI and
real GPU-provider ONNX pipeline runtime (allowlisted `cuda`/`tensorrt`/
`coreml`/`dml`/`openvino` providers with fail-closed unknown names and
no silent CPU fallback; real-GPU measurements still open),
real-model transformer hidden/KV validation and real-model MoE
scale remain pending (metadata checkpoint refs, stage retry/recompute on
churn, explicit fixed-shape hidden/KV state bindings across
requester-driven decode steps and bounded per-tensor zstd/lz4 stage wire
compression with raw fallback are implemented); public blind-token issuer
deployment/multi-instance state remain pending (optional private 0600
persistence across restarts is implemented, as are canonical signed denylist
publication bundles with CLI/API atomic import); external denylist
distribution channels and real-model stage hidden-state tolerance calibration
remain pending),
vendor attestation quote parsers/daemon
private-route wiring and attested image deployment, the
curated model request/vote workflow (the metadata-only request/vote API/CLI,
app page and embedded `qm-requests /admin` maintainer console are implemented
and hosted at `requests.quiltmesh.com`), portable receipt issuer deployment and blind priority credits
(whole-model/stage signed receipt exchange, donor receipt wallet/API/UI
redemption, daemon receipt collection/denylist lease voiding, local ledger,
RFC 9474 blind-token runtime and portable receipt bundle/issuer primitives
with TLS-only redemption and privacy-preserving distinct-requester caps are
implemented and tested), manual cross-OS native-dialog
validation (persisted governor-owned envelope, lower-only UI updates, Tauri
OS-native approval dialog and token-gated native raise/enable path are wired
into seeding, donor `ChatShared` execution and status metadata),
real-device/cross-vendor GPU metering validation, relay/P4/P5/P9 privacy
acceptance tests (Linux daemon process/socket-capture P1 and P2/P8/P10
acceptance tests are wired into CI; cross-host P4 passed with a real
donor and cross-host P5 passed 7/7 including the steady-stream checks; cross-OS/IPv6 capture still pending) are
still pending. Local inference is the default;
Shared mode is an explicit opt-in that gates seeding and P2P/sidecar traffic.
Decisions are recorded in [06-decisions.md](06-decisions.md).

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

**Status (20 Dec 2026): embedding models (post-v2) specified and landed.**
Manifest `class=embedding` with signed pooling, local `POST /api/embeddings`
+ `qm-embed`, Shared `embed_*` donor/requester runtime, daemon donor
`mode: "embedding"`, `POST /api/shared/embeddings` and
`POST /api/models/{id}/shared-embeddings`. First `class=embedding` catalogue
entry is nomic-embed-text v1.5 Q4_K_M (84 MB). Eval gate cosine ≥ 0.999
passes on single-token and multi-token mean/cls/last/max vs llama.cpp (see
`spikes/results/E1.md`); the donor-readable warning covers embedding work.
The user-facing Shared embeddings gate stays with the rest of post-v2 (05).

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
