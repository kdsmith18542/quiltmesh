# Quiltmesh daemon (Phase 0 MVP)

Go daemon behind the Tauri UI.

## What works in this MVP

- Loads real, validated built-in manifests from pinned Hugging Face URLs:
  the original preview models (Qwen3 0.6B Q8_0, Qwen3 8B Q4_K_M and
  nomic-embed-text v1.5 Q4_K_M) and the maintainer-approved starter-line
  MoE lineup (Gemma 4 26B A4B QAT Q4_0, GLM-4.7-Flash Q4_K_M, Nemotron 3
  Nano Omni 30B A3B Q4_K_M, Qwen4 35B A3B Q4_K_M, gpt-oss 20B/120B MXFP4,
  Mistral Small 4 Q4_K_M and Nemotron 3.5 Super VL 120B A12B Q4_0).
- Downloads each file **first from the project mirror**
  (`https://mirror.quiltmesh.com/m/<sha256>`; `-mirror URL` or
  `QUILTMESH_MIRROR`, empty disables), then from its manifest sources,
  which must be on `huggingface.co` / `*.hf.co`. Bytes are verified against
  the manifest either way, so the mirror cannot substitute content. Follows
  allowlisted HTTPS redirects (HEAD resolve refreshed hourly and on 401/403,
  then up to 8 parallel range workers). Single-file and multi-file manifests are supported: each file is
  downloaded/resumed independently and verified against its own SHA-256;
  complete files are skipped on resume.
- Verifies every tile with BLAKE3 before writing it into the sparse model
  file(s), syncs the file before journalling a completed tile (`<file>.have`),
  resumes from the journal, and finally verifies the whole-file SHA-256.
  Tiles that were still in flight when the daemon was killed are fetched
  again; their scratch files are removed when the run restarts.
- Strict GGUF validation from the S8 rules is run before an executor starts
  (`internal/gguf`).
- Manages a local `llama-server` on a private Unix socket inside a 0700
  directory with a per-session API key passed in the environment
  (`LLAMA_API_KEY`), never argv. **CPU-only (`-ngl 0`) is the default** in
  the MVP for safe development on the 8 GB GTX 1080; pass `-gpu` to allow
  GPU offload, with context capped at 4096.
- Pipeline-stage donor boundary (`cmd/qm-stage-exec`, `internal/stageexec`,
  `internal/onnx`): validates a signed ONNX stage graph's ops, subgraph/
  function/training/sparse/embedded-data policy and external-weight
  references, then runs one tensor through CPU ONNX Runtime in a separate
  process over a bounded stdin/stdout frame. `qm-daemon -shared-donor-config`
  with a `stage` field serves that signed stage slice under governor
  admission/duty/leases; stderr is discarded, errors are fixed metadata codes
  and tensor buffers are not logged/persisted.
- Streams OpenAI-compatible chat completions from llama-server over SSE to
  the UI. Prompts are never logged. Privacy hygiene: `llama-server` runs
  with `--log-disable`, runtime stdout/stderr is discarded after startup,
  executor error bodies are not echoed, sensitive log/prompt-dump args are
  rejected, and Linux/macOS disables core dumps (`RLIMIT_CORE=0`) for the
  daemon and its children; canary tests check the chat API/executor paths.
- Draft-first progressive start (Phase 1): `POST /api/models/{id}/download`
  downloads the compiler's draft for a chat model first (same family/arch/
  format, ≤¼ the parameters, fits the device; e.g. Qwen3 0.6B for Qwen3 8B),
  then the full model; `?draft=0` opts out. While the full model is not local,
  `/api/models/{id}/chat` answers on the local draft, and every local chat
  stream carries an `answeredBy` event (`modelId`, `name`, `draft`,
  `forModelId`) so the UI labels draft replies. The pending plan is kept in
  `state.json`, resumes after a restart (unless paused) and clears once the
  full model is local; cancel/delete drops it. The model view reports the
  full job as `queued` until the draft finishes, plus a `draft` section.
- Persistent local library state, Local inference / Shared mode switch and
  donation settings (`state.json` for the MVP; SQLite metadata index is the
  planned replacement). **Local inference is the default** (`sharedMode:
  false`): no donation, no sidecar/P2P fetch, no tracker query/announce, no
  mDNS, no listener or port mapping. Shared mode is an explicit opt-in after
  the UI warning; leaving it stops seeds/sidecar immediately and clears
  contribution flags. The UI/API donation update path can only lower caps or
  disable resources; enabling Shared mode/resources/cache or raising caps
  requires the governor-owned native approval path (`/api/governor/native`
  with the native token, never exposed to the webview).
- **P2P transfer sidecar (`sidecar/`, `qm-transfer`):** verified piece
  fetching and seeding over iroh QUIC (ALPN `quiltmesh/0`, BBRv3, direct IP
  paths; optional relay URLs for hole punching/connection setup with bulk
  bytes still refused over relays), JSON-lines IPC, LAN mDNS discovery
  (`_quiltmesh._tcp.local.`) and tracker announces. It also exchanges peer
  tickets for a manifest (`peers` message, capped at 20 per manifest):
  connected peers return known endpoint tickets, fetched peers are cached
  in the in-memory manifest-scoped directory, and `DiscoverPeers` merges
  tracker, sidecar peer-exchange and LAN results. The sidecar fetch scheduler
  queries peers' tile `have` bitsets and schedules pieces by optional
  compiler/plan tile priorities (`-tile-plan FILE` or `QUILTMESH_TILE_PLAN`,
  tiers header/draft/needed/rest) with rarest-first order within a tier and
  manifest order as tie-break, plus reciprocity-weighted peer assignment;
  seeding prioritizes waiting uploads from higher-reciprocity peers
  (tit-for-tat) with FIFO fallback. The plan file is JSON:
  `{"default":{"draft":false,"needed_tiles":["tile:..."],"needed_roles":["layer/0"]},"manifests":{"man:<hex>":{"draft":false,"needed_tiles":[],"needed_roles":["layer/0"]}}}`
  (`default` and each field are optional).
- **Peer+HTTPS parallel scheduler (Shared mode only):** when Shared mode is
  on and peers are discovered (tracker, else LAN), the sidecar fetches peer
  pieces concurrently with HTTPS workers. For multi-piece tiles with a
  resolvable HTTPS source and a peer outboard proof (`outboard` command), the
  scheduler splits 256 KiB pieces by parity: the sidecar fetches even pieces
  from peers and HTTPS workers fetch odd pieces, verifying each HTTPS piece
  with Bao `VerifyChunk` against the signed BLAKE3 tile root before writing;
  the tile completes and journals only when both halves finish. Non-shared
  tiles keep whole-tile HTTPS alongside peer fetch, peer-only mode fetches
  every piece from peers, and remaining tiles fall back to whole-tile HTTPS
  if sharing or a peer fails, so a slow or missing peer never delays a
  download. Pause cancels both; resume uses the completed-tile journal.
- **Opt-in seeding (Shared mode only):** with Shared mode and **Share models
  I downloaded** enabled, the daemon starts seeding only local library files
  already chosen by the user. The
  upload cap is `uploadCapPct` × `-uplink-mbit` (conservative default
  20 Mbit/s assumption -> 2 Mbit/s at 10%; real uplink measurement is
  pending), and peer-fetch downloads are capped separately by `downCapPct` ×
  `-downlink-mbit` (also 20 Mbit/s assumed -> 2 Mbit/s at 10%) or the
  envelope's Kbit/s overrides; HTTPS fallback tile and shared-piece range
  downloads are paced by a 250 ms-burst limiter derived from the same
  Shared-mode envelope down cap, while Local mode leaves the sidecar stopped
  and unlimited. Uploaded bytes are reported by the sidecar, persisted per UTC
  calendar month, and seeding stops at the 50 GiB/month hard ceiling (it
  resumes automatically in the next month). Pausing/removing a model stops
  its seeder; no other files are served. Multi-file models seed each file's
  tiles through the same shared sidecar endpoint/port. The stable port is
  `-p2p-port` (default 41641; 0 = random), shared by seeding and fetching so
  NAT'd seeders can hole-punch; asks the router for a matching UDP forwarding
  rule (UPnP-IGD/NAT-PMP/PCP) while seeding is active, pauses
  while the machine runs on battery power (a supervisor report through
  `PUT /api/power` takes precedence for 90 s; when the power source can't
  be determined, the machine counts as on battery), and pauses during idle-only mode
  until the user has been inactive for 5 minutes (Windows/macOS; Linux via
  X11 `xprintidle` or GNOME Wayland IdleMonitor when available; a
  supervisor report through `PUT /api/idle` takes precedence for 90 s).
  When idle time can't be determined, the machine counts as **not** idle,
  so idle-only seeding waits; headless donors opt in with `-assume-idle`.
  It also pauses
  on metered connections when detected (Linux NetworkManager `nmcli`,
  Windows WinRT connection cost, or `QUILTMESH_METERED=1` override; cached
  30 s).
- **Signed catalogue path:** `-signed-catalog DIR -trust-roots FILE` (or
  `QUILTMESH_SIGNED_CATALOG` / `QUILTMESH_TRUST_ROOTS`) adds
  manifests verified with the DSSE hybrid Ed25519 + ML-DSA-65 layer
  (`internal/provenance`) against a signed, unexpired tiler list pinned to
  the configured index keys. Trusted mirror hosts in that list join the
  HTTPS source allowlist. Add `-transparency-roots FILE` (or
  `QUILTMESH_TRANSPARENCY_ROOTS`) to require a strict inclusion-proof bundle
  at `manifests/<name>.json.proof.json` for every signed manifest; proofs
  verify RFC 6962 Merkle paths against hybrid-signed checkpoints pinned to the
  configured log roots (`internal/transparency`), and missing/invalid/expired
  proofs reject the whole catalogue. Seeding only runs for manifests whose
  license has `redistribute: true` (both preview and signed entries).
- **Donor disk cache quota/eviction (`internal/cache`):** `<state-dir>/cache`
  is a private donor-managed cache (0700, strict 0600 index, SHA256-verified
  copies, symlink/path rejection) bounded by the envelope `disk.maxBytes` and
  `maxFreePct` free-space reserve with LRU eviction; user local model files
  are never eviction candidates. `GET /api/cache` lists entries/stats,
  `DELETE /api/cache/{id}` removes by validated ID, envelope updates push disk
  limits and evict excess, and `/api/status` + Share & donate show cached
  bytes/disk cap. Successful Shared executor runs (`ChatShared`/
  `ChatSharedTokens`) and pipeline-stage donor executions populate verified
  whole-model or stage graph/weight slices into this cache when Shared mode
  and Disk/StorageCache are enabled; `cache.Manager.PopulateSlice` supports
  pipeline-stage graph/weight subsets and transfer seeds verified cached
  slices (manifest-file subsets) alongside full entries. Population failures are metadata-only `cache` activity events
  (`populated`/`failed`, fixed reasons such as `quota`, `free_space`,
  `verify_failed`, `not_local`) and never affect inference. The `qm-cache`
  CLI/API remain available for explicit add/list/stats/remove/enforce/prune
  control.
- **Operator route labels from role certificates:** `qm-daemon
  -operator-roots FILE [-operator-cert FILE] [-operator-revocation FILE ...]`
  re-verifies the pinned-root hybrid certificate and signed revocation lists on
  each request and derives the three independent labels (operator provenance,
  content readability, verification) in `/api/status` and as the first event
  of Local chat SSE. Unknown/expired/revoked/tampered certificates fail closed
  to ordinary-donor labels; Local routes are always local-private. The same
  verifier attaches the daemon's locally verified certificate and possession
  proof to Shared warm-route hints and seeding tracker announces, and verifies
  peers' credentials against pinned roots/revocations.
- **Model requests proxy + page:** `qm-daemon` proxies public
  `GET/POST /api/requests`, `GET /api/requests/{id}`,
  `POST /api/requests/{id}/vote` and `POST /api/requests/{id}/report` to the
  configured `qm-requests` base URL (`-requests-url` or
  `QUILTMESH_REQUESTS_URL`, default `https://requests.quiltmesh.com`; empty
  disables with 503). Admin routes are never proxied and the local bearer token is not
  forwarded. The app **Model requests** page uses this proxy with a
  metadata-only form, advisory voting, private report form and in-memory
  anonymous bucket. The project-hosted instance runs at
  `https://requests.quiltmesh.com` behind Caddy with a private admin token.
- **Metadata-only Model requests/votes service (`qm-requests`):** implements
  `GET/POST /v0/requests`, `GET /v0/requests/{id}`,
  `POST /v0/requests/{id}/vote`, `POST /v0/requests/{id}/report`, plus
  admin-token-protected maintainer `PATCH /v0/requests/{id}` and
  `GET /v0/admin/reports` from `10-model-catalogue-and-requests.md`. It accepts
  JSON metadata only (no multipart/raw weight uploads or unknown fields),
  validates and normalizes upstream/license fields, merges normalized
  duplicates into a canonical request (unioning wanted variants and keeping
  votes/status), stores aggregate vote counts only, and keeps anonymous
  per-bucket dedupe/rate-limit state in memory under an HMAC key (raw bucket
  tokens are never stored, logged or returned). Accepted requests can only
  link validated `man:<64 hex>` manifest digests; the service never creates,
  publishes or serves model files. Report notes/contacts are private admin
  data. Maintainer endpoints are disabled when no admin token is configured.
  With an admin token configured, `GET /admin` serves a self-contained
  same-origin console (strict CSP, same-origin JS/CSS assets, plain-text
  rendering, admin token only in page memory) for reports, review patches and
  tombstones; it is hidden/404 when admin is disabled.
- **Tracker:** `qm-tracker` implements `POST /v0/announce` per SPEC §6 plus
  `GET /v0/peers?man=...` for lookups; run it with
  `go run ./cmd/qm-tracker -addr 127.0.0.1:8787` and pass
  `-tracker https://tracker.quiltmesh.com` (or `-tracker http://127.0.0.1:8787`
  locally) to daemons. The packaged desktop shell passes the public tracker;
  Local mode does not contact it. Announces are Ed25519-signed
  with the daemon's persistent node key (`<state-dir>/node.key`, 0600) and
  include a timestamp (15-minute skew window); the tracker rejects unsigned,
  tampered, wrong-key or stale announces. It also rate-limits each signed node
  (10 burst, 12/min sustained) and caps stored peers/manifests (1024 per
  manifest, 10000 manifests), returning HTTP 429 when exceeded. Active seeds
  re-announce at the tracker's returned interval (30 min default) and stop
  when seeding stops or Shared mode is left. A daemon configured with
  `-operator-roots` and a valid `-operator-cert` for its node key attaches
  the certificate and an announce-bound possession proof (binding manifest,
  relay URL, have mode, timestamp and canonical ticket/certificate digests)
  to each seeding announce. `qm-tracker -operator-roots FILE` (or
  `QUILTMESH_OPERATOR_ROOTS`) with repeatable `-operator-revocation FILE`
  (`QUILTMESH_OPERATOR_REVOCATIONS`) verifies pinned-root certificates,
  revocations and possession and rejects invalid credentials, while plain
  ordinary-donor announces remain accepted; peer records echo the signed
  announce and credentials so clients can verify them independently.
  Operational probes are `GET /healthz` and `GET /v0/stats` (counts/limits
  only, no peers or addresses).
- **Warm-route discovery (tracker hints):** `qm-tracker` also serves
  metadata-only warm-route hints at `POST /v0/routes/announce`,
  `POST /v0/routes/withdraw` and `GET /v0/routes?man=...&stage=...`.
  Donor hints carry manifest/stage, node id, relay URL/ticket/session id,
  coarse capability class, admission bounds, optional telemetry and short
  expiry; announcements/withdrawals are Ed25519-signed and timestamped and
  clients re-verify signatures/expiry independently of the tracker. When
  configured with operator roots/revocations, `qm-tracker` also verifies
  optional route-hint role certificates and session possession proofs and
  rejects invalid credentials. A daemon
  with `-shared-donor-config` and configured `-tracker` URLs keeps no relay
  connection or hint while Local, publishes signed hints only while Shared
  mode and its CPU/RAM or GPU resource are enabled, cancels the relay session
  and withdraws hints when Shared mode is left, and withdraws the hint when a
  session ends. With trackers configured the donor serves sequential sessions,
  rotating its relay session id and publishing a fresh signed hint after each
  completed session (without tracker discovery it stays single-session).
  `POST /api/shared/chat` accepts explicit `routes` or, when omitted,
  discovers hints from the daemon's configured trackers (denied donors are
  filtered before selection); no prompt/request content enters tracker data.
- **Verified in local two-node test:** tracker + Node A seeding local Qwen3
  0.6B (opted in) -> Node B downloaded with peers+HTTPS in parallel in 11.4s
  with 73% of bytes from the peer and matching SHA-256. LAN mDNS discovery
  was verified directly between two `qm-transfer` processes.
- **Local five-seeder gate lab:** five seeders on one machine, each capped
  by the default 10% setting (20 Mbit/s assumed uplink -> 2 Mbit/s each),
  HTTPS disabled: a 16 MiB model downloaded in 13.6s at 9.88 Mbit/s, 98.8%
  of the seeders' 10 Mbit/s allowed supply, with matching SHA-256. Pieces
  were reduced to 256 KiB so all five seeders stayed busy instead of one
  sitting out on a low-piece-count file. This is a loopback lab gate, not
  the five-volunteer-connection Phase 0 gate. The seeders run in Shared
  mode with seeding on; the downloader runs in Shared mode with seeding
  off, since peer fetching is Shared mode only. Run with
  `QUILTMESH_SIDECAR=/path/to/qm-transfer go test -tags gate -v ./internal/transfer -run TestFiveSeedersGate`
  (the test skips if no built `qm-transfer` is found). The **P2P Gate**
  workflow (`.github/workflows/p2p-gate.yml`) builds the release sidecar
  and runs this test on every push touching `daemon/` or `sidecar/`.
  Run on a machine behind a home router, the seeders ask it for
  UPnP/NAT-PMP/PCP port mappings while the test runs and release them
  when they stop.

## Known MVP limits

- Built-in preview and maintainer-approved starter-line manifests are
  **not signed/transparency-logged yet** (S7/S4 pending) and are labelled
  as built-in preview/starter data in the UI. Signed catalogues can require
  transparency inclusion proofs with `-transparency-roots`, but the public
  Sigstore Rekor S7 spike and production log/key custody remain operational
  follow-ups.
- Multi-piece tiles with a peer outboard proof split 256 KiB pieces between
  peers (even) and Bao-verified HTTPS range workers (odd) with joint tile
  completion; single-piece tiles and fallback paths can still fetch a tile
  from both peers and HTTPS (duplicate tile-level work can occur). Piece-level
  scheduling for all remaining paths and measurement of real uplink capacity
  are follow-ups.
- OS supervisor adapters (`qm-governor -supervise-daemon`) now exist on
  Linux, Windows and macOS: Linux uses cgroup v2 CPU/memory/tasks limits via
  a transient `systemd-run --user` service plus Landlock filesystem/TCP rules
  and seccomp MPTCP refusal, with daemon/background limits following live
  envelope updates and Local `llama-server` processes moved to a separate
  uncapped scope cgroup; Windows uses a Job Object (suspended start, hard CPU
  rate, job memory limit, completion-port memory-limit kill, kill-on-close,
  no breakaway, UI restrictions, live updates) plus an AppContainer profile
  with narrow filesystem ACLs and a named-pipe daemon API/watchdog IPC; macOS
  uses a deny-by-default Seatbelt profile + background QoS + cgo/libproc
  process-tree watchdog
  (CPU pause/resume, memory kill, tracked-orphan sweep, live updates). On
  both platforms Local inference is brokered through a sandboxed uncapped
  `local-executor-helper` (separate uncapped Job on Windows; watchdog-excluded
  subtree over an inherited socketpair fd on macOS), while Shared execution
  stays on the capped direct path and never uses the helper. Degraded layers
  are reported honestly in logs, `/v1/status`, `/api/status` and the app.
  Shared donor execution runs directly inside the daemon's capped scope
  (Linux cgroup / Windows Job / macOS watchdog-managed tree) and never uses
  the uncapped Local executor helper or cgroup. Manual cross-OS dialog
  validation remains pending; the Shared protocol, tracker warm-route
  discovery, daemon requester API, signed tokenizer assets and app Shared
  requester chat and seeding tracker-announce role/possession verification are
  implemented at the loopback-tested level. The
  separate
  `qm-governor` watchdog owns the persisted envelope/
  lease authority and native token; `internal/governor` is wired into seeding
  leases/guards, the `ChatShared` donor executor path, daemon mirror/status
  API and Tauri native approval dialog.
  Rate limiting is the sidecar upload/download token buckets (and the daemon's
  250 ms-burst HTTPS fallback pacer for the envelope down cap) plus governor
  lease/preemption, and a restarted sidecar gets its last upload/download rates
  re-sent before it can seed again. Donor cache quota/eviction lives in
  `internal/cache` with `/api/cache` and envelope enforcement; `qm-cache
  prune -max-age` and daemon `-activity-retention` provide metadata/cache
  retention hygiene; successful Shared executor runs populate verified donor
  slices under the Disk/StorageCache opt-in and cached slices are seedable.
- The Local inference / Shared mode master switch is implemented for the
  daemon's current P2P/seeding boundary (default Local inference disables
  sidecar/P2P fetch, seeding, tracker and mDNS; Shared mode is explicit).
  Shared mode warm-route selection, the requester API and single-session
  donor execution are implemented and loopback-tested (sharednet/sharednode +
  governed `ChatSharedTokens` + over-wire receipt exchange/credit); signed
  tracker warm-route discovery is wired into donor announcing and requester
  selection, and the app has a Shared requester chat path (signed tokenizer
  assets tokenize/detokenize locally, with in-memory placeholder masking).
  Advanced route/operator UI, real GPU ONNX pipeline runtime and
  real-model MoE scale, private-network runtime and separate-host/real-OS
  Phase 2/3 gate evidence (08) remain pending
  (06 #33–#37). The `qm-requests`
  maintainer console is implemented (`/admin` with the server-side admin
  token configured) and hosted at `https://requests.quiltmesh.com`; public
  moderation/SLA policy remains pending.
- v1 pairwise receipt and local reciprocity ledger primitives exist in
  `internal/reciprocity` (deterministic CBOR receipts with dual Ed25519
  signatures/ids, strict decode, metadata-only local ledger with decay/caps/
  bounded dedupe; see `12-identity-reciprocity-credits.md` §10), and the
  daemon loads it (`<state-dir>/reciprocity.json`), projects peer balances
  into sidecar fetch weighting and upload-slot priority (tit-for-tat), exposes
  metadata-only stats/UI, and accepts dual-signed receipts at
  `POST /api/reciprocity/receipts`. The optional pinned-auditor denylist
  (`-auditor-keys`, `-denylist-state`) exposes `/api/denylist` and atomic
  canonical bundle import `/api/denylist/bundle`, reconciles persisted records
  at startup and voids matching lease IDs in the ledger via `OnRevoke` so
  future receipts carrying those leases fail closed. Receipt
  generation is wired into `sharednode`/`-shared-donor-config` and the daemon
  requester API (`POST /api/shared/chat` applies inbound credit via
  `Ledger.ApplyAsRequester`); RFC 9474 blind-token issuance/redemption is
  implemented in `internal/blindtoken` and `-shared-priority-issuers` wires
  donor queue verification (public issuer deployment/multi-instance state
  remain pending; optional strict private 0600 `StatePath` persistence keeps
  issuer caps and verifier spent digests across restarts with atomic
  rollback); `internal/reciprocity` implements portable receipt deterministic-
  CBOR bundles and an issuer with a TLS-only `/v1/receipts/redeem` handler
  (atomic signed redemption, manifest/lease/spot-check policy hooks, bounded
  spent/device tables, metadata-only responses and optional strict private
  0600 `StatePath` persistence across restarts), plus donor `ReceiptWallet`
  collection, `-portable-issuer` TLS redemption client, daemon
  `/api/reciprocity/portable` API and app redemption UX; public issuer
  deployment and multi-instance/HA state remain pending.
- Operator role-certificate and revocation primitives exist in
  `internal/rolecert` and `qm-sign` (`role-cert`, `role-revoke`,
  `verify-role-cert`; see `12-identity-reciprocity-credits.md` §2.1/§10) with
  hybrid root signatures, strict canonical payloads, bounded TTLs/fields,
  fail-closed revocation and node-key possession proofs. Daemon route labels
  are derived per request via `RouteVerifier`/`RouteLabeler` and exposed in
  `/api/status` and chat SSE. Shared warm-route hints carry optional donor
  role certificates and session-bound node-key possession proofs; requesters
  verify pinned roots/revocations/possession, reject relay roles for compute
  routes and return derived labels in Shared API responses/app chat, falling
  back to ordinary-donor labels on any invalid credential. Seeding tracker
  announces bind the same optional role certificate with an announce-scoped
  possession proof; daemons attach only locally verified certificates matching
  their node key, and pinned `qm-tracker` roots/revocations verify them.
- Transparency-log inclusion-proof verification exists in
  `internal/transparency` (RFC 6962 Merkle paths, hybrid-signed checkpoints
  with pinned log roots, strict proof bundles; `qm-sign verify-inclusion`,
  optional `catalog.LoadSignedDirWithProofs` / `-transparency-roots`). The
  public Sigstore Rekor SPIKE (S7), production log/key custody and proof
  publication tooling remain pending.
- Phase 3 protocol/state/session/audit/update/attestation primitives exist in
  `internal/cbor`, `internal/sharedproto`, `internal/sharedflow`,
  `internal/relaywire`, `internal/audit`, `internal/update`, `internal/warmroute`,
  `internal/pipeline`, `internal/sharedsession`, `internal/sharednet`,
  `internal/sharednode`, `internal/sharedrun`,
  `internal/relayconfig`, `internal/attest` and `internal/privacy` wipe helpers
  (with `qm-sign` `release`, `verify-update`, `denylist`, `verify-denylist`,
  `denylist-bundle`, `verify-denylist-bundle`, `log-append`, `log-proof`,
  `verify-relay-config`, `image-record`,
  `verify-image-policy` commands): strict deterministic-CBOR wire messages,
  requester/donor state machines and padded fixed-cadence batching, relay-only
  X25519/AES-GCM frame sessions, signed denylist store + spot-check
  sampling/cosine comparison, 2-of-3 hybrid threshold update verification with
  48 h delay/rollback protection, warm-route planning/cache with churn
  re-planning (`qm-route` CLI), an in-process two-party encrypted
  whole-model/pipeline protocol harness (`internal/sharedrun` with padded
  frame/canary checks, receipts/ledger/spot-check wiring), a TLS-only HTTPS
  opaque-frame relay transport (`internal/sharednet` + `qm-relay` reference
  TLS command) with separate requester/donor drivers
  (`internal/sharednode`) with `TypeReceipt` signed receipt exchange,
  `internal/sharedrequester` / `POST /api/shared/chat` daemon requester API
  (Shared-mode gate, warmroute selection excluding denied donors, fresh
  conversation key, `Ledger.ApplyAsRequester` inbound credit, denylist
  `voidedLeaseCount`), `infer.ChatSharedTokens` (llama-server detokenize →
  governed ChatShared stream → tokenize) and daemon `-shared-donor-config`
  single-session donor wiring (guard reports, watchdog lease grant/renew/revoke
  via `sharednode`), `internal/onnx` strict ONNX graph validation,
  `internal/stageexec` + `cmd/qm-stage-exec` CPU ONNX Runtime stage helper
  boundary (verified signed stage slice, strict bounded stdio protocol,
  descriptor-pattern input validation and dynamic output tensor spec), and
  private-network attestation policy verification (fresh nonce, session-key
  binding, threshold-signed transparency-logged image records,
  expiry/revocation/rollback). Loopback TLS P4/P5 network tests cover real
  loopback sockets, ciphertext canaries, tamper/plain-HTTP/oversize/
  queue-bound fail-closed behavior and the governor+fake-llama executor path;
  a real two-daemon loopback TLS test covers `POST /api/shared/chat`,
  over-wire signed receipt credit and denylist lease voiding; a real-daemon
  TLS relay test executes a signed ONNX stage through `-shared-donor-config`
  stage mode and `qm-stage-exec` with receipt verification and tensor-canary
  scans. Separate-host packet-capture evidence, iroh relay/rendezvous
  integration/deployment, advanced route/operator requester UI,
  real GPU ONNX pipeline runtime and real-model MoE scale, real vendor
  quote parsers/private-network runtime and update installer/key custody
  still do not exist.
- Catalogue/operations tooling added in `internal/catalog` and `cmd`:
  verified atomic `catalog.PublishSignedDir`, project/third-party
  `catalog.IndexPolicy` with explicit acknowledgement/Shared opt-in/warning,
  local append-only transparency log/proof publication, `qm-requests-admin`
  (`reports`/`patch`/`tombstone`) + `POST /v0/admin/tombstone` linked-request
  tombstoning, `qm-requests /admin` maintainer console (same-origin static
  assets, strict CSP, token only in page memory), and metadata-only
  reciprocity meter API/UI. Hosted index deployment and production key custody
  remain pending.
- If the sidecar crashes or exits unexpectedly, the daemon clears its stale
  seed handles and re-seeds opted-in local models after a capped backoff
  (1s doubling to 32s; reset on a successful seed). Pending peer fetches
  fail over to HTTPS.
- Built-in preview and starter-line manifests are still labelled as
  unsigned built-in data. Signed catalogue loading verifies hybrid signatures and signed tiler
  lists; optional inclusion-proof bundles are enforced with
  `-transparency-roots` (`internal/transparency`), but no production signing
  keys/log exist yet (06 #13 custody decision), the public Rekor S7 acceptance
  (public permanent entries need maintainer approval) is pending, and
  proof-required loading is not the default until that log is deployed.
- Single-model llama-server process; switching models restarts the executor.
  For multi-file models, chat passes the first verified file as the
  llama-server model path (split-shard discovery by llama.cpp is not yet
  exercised by an end-to-end test).
- Relays are disabled unless configured with `-relay-url` (repeatable) or
  `QUILTMESH_RELAYS` (comma-separated). With a relay, the sidecar gets up to
  10 s to find a direct IP path (hole punching); if the selected path stays on
  a relay it refuses bulk transfer. Public relay deployment is still pending
  (battery/idle/metered pausing, the 50 GiB/month cap and router port mapping
  are implemented).

## Governor integration (`internal/governor` + daemon paths)

`internal/governor` implements the Phase 2 primitives from
`11-resource-governor-design.md` and they are wired into the current
Shared-mode paths through the separate `qm-governor` watchdog process
(`internal/governor/watchdog`) and Linux OS supervisor
(`internal/governor/supervisor`):

- `Envelope`: versioned Shared-mode policy (defaults Local/off, 10% duty,
  50 GiB monthly cap, 2 s leases, idle/battery/metered/foreground guards on),
  validation/hard ceilings, lower-only `ApplyUIUpdate` (raising caps, enabling
  Shared mode/resources or weakening guards returns `ErrNativeApprovalRequired`)
  and `ApplyNativeUpdate` for the native-dialog path.
- `DutyBucket`: token bucket with `B=min(burstMs, windowMs*pct/100, windowMs)`,
  refill cap, strict trailing-window bound, measured `Debit` with overshoot/debt
  reporting, `EarliestFundTime` and `UpdateLimit`.
- Admission helpers: KV-cache byte estimate (`f32`/`f16`/`bf16`/`q8_0`/`q4_0`),
  checked peak memory `weights + KV + activation + runtime`, policy-bound
  checks and `ClampAdmissionRequest`.
- `LeaseManager`/`Governor`: strict short-lived leases (expiry, renew, revoke,
  revoke-all), fail-closed guard evaluation, `Admit` queue/deny decisions,
  `NextQuantumAllowed` preemption check, per-resource `Debit` and metadata-only
  `DutySnapshot`. Leaving Shared mode revokes leases immediately.

Wiring in this build:
- **Governor-owned envelope + watchdog (`cmd/qm-governor`,
  `internal/governor/watchdog`):** `qm-governor` runs as a separate process
  with its own private state dir (default `quiltmesh-governor` under the user
  config dir, or `QUILTMESH_GOVERNOR_STATE_DIR`), persists the authoritative
  `envelope.json` atomically at 0600 (rejecting insecure/malformed files),
  owns the 0600 `native-approval.token`, and serves authenticated loopback IPC
  (`/v1/envelope`, `/v1/envelope/native`, `/v1/guards`, `/v1/admit`,
  `/v1/quantum`, `/v1/preempt`, `/v1/debit`, `/v1/leases`, `/v1/processes`,
  `/v1/status`).
  `governor.json` (0600) carries only the loopback URL and a per-process API
  bearer token, never the native token. UI updates are lower-only; native
  updates require the `X-QM-Native-Approval` header. Stale guard reports fail
  closed (`guards_stale`), guard denial/leaving Shared mode revokes all leases
  immediately, leases expire strictly, and restarting or killing the watchdog
  invalidates all leases. The watchdog itself evaluates admission (memory/KV/
  policy), duty-bucket budget/debit and per-quantum preemption checks; IPC
  failure fails closed (`DenyGovernorUnavailable`/`ErrGovernorUnavailable`).
  **GPU/VRAM resource monitor:** `qm-governor -monitor-interval` (default
  500 ms) runs `governor.ResourceMonitor`, sampling `nvidia-smi`
  utilization/memory/compute-app VRAM via `internal/hardware` (injectable
  sampler/clock/kill in tests). Registered donor PIDs/leases (`POST
  /v1/processes`, `DELETE /v1/processes/{pid}`) are metered: measured GPU busy
  time debits the GPU duty bucket and over-`gpu.vramBytes` usage kills the
  largest tracked donors until under cap (revoking leases), while untracked/
  Local processes are never charged or killed; unavailable/invalid/unattributed
  metering while GPU donation is active fails closed by killing tracked donors
  and revoking leases. `/api/status` and `/v1/status` include metadata-only
  resource snapshot fields (availability/reason, utilization, busy/duty
  overshoot, tracked/limit/overshoot VRAM, kill count/reason/time, uncertainty/
  counter resets).
- **Linux OS supervisor (`cmd/qm-governor -supervise-daemon`,
  `internal/governor/supervisor`):** on Linux the governor launches the daemon
  in a transient `systemd-run --user` service with cgroup v2 `CPUQuota`,
  `MemoryMax`/`MemorySwapMax=0`, `TasksMax`, `NoNewPrivileges`, `PrivateTmp`,
  restricted namespaces/address families and systemd syscall filters. A
  hidden `qm-governor sandbox-exec` helper in that service applies Landlock
  filesystem + TCP bind/connect rules and the S5 seccomp MPTCP-refusal filter,
  verifies the actual `cpu.max`/`memory.max`/`pids.max` values and execs the
  daemon with `QUILTMESH_SANDBOX_REPORT`. The ephemeral daemon `-addr :0` is
  rewritten to a pre-allocated loopback port so Landlock can allow exactly the
  API bind port; daemon flags/env are parsed to allow tracker/requests ports,
  read-only llama/sidecar/catalog/governor-config files and optional GPU nodes.
  Daemon/background limits follow the live envelope
  `CPU.DutyPct`/`RAM.MaxBytes` (initial S5-shaped fallbacks `10%` CPU, `2048`
  MiB memory, `256` tasks; floors `0.5%`/`64` MiB for control liveness;
  `-sandbox-cpu-pct`/`-sandbox-memory-mib` are fallbacks when the envelope
  lacks a value; `-sandbox-tasks`, `-sandbox-tcp-connect`, `-sandbox-ro`
  configure other limits/paths). Accepted UI/native envelope updates call the
  supervisor observer (`systemctl --user set-property <unit> CPUQuota=...
  MemoryMax=... TasksMax=...`). The supervisor also starts a separate
  `quiltmesh-local-*.scope` with no donation caps and passes its
  `cgroup.procs` via `QUILTMESH_LOCAL_CGROUP_PROCS`; `infer.Manager` moves
  Local `llama-server` processes there right after spawn so Local inference
  is uncapped, and the local `local-holder` reaps leftover processes on stdin
  EOF. Each layer (`cgroup`, `landlock`, `seccomp`, `local-executor`) reports
  `enforced|degraded|unavailable` with reasons: startup logs say
  `sandbox DEGRADED: ...`, `GET /v1/status` (live) and `GET /api/status`
  include the metadata-only `sandbox` report, and the app shows a
  degraded-sandbox notice. Missing/failed systemd-user cgroup delegation falls
  back to direct Landlock/seccomp launch and reports `cgroup` and
  `local-executor` unavailable with reasons.
- **Windows and macOS supervisor adapters (`cmd/qm-governor
  -supervise-daemon`, `internal/governor/supervisor`):** Windows creates the
  daemon suspended with `PROC_THREAD_ATTRIBUTE_JOB_LIST` and
  `PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES` (stable `quiltmesh.daemon`
  AppContainer profile with internet/client/server/private-network
  capabilities), applying CPU hard rate/job memory/kill-on-close/no-breakaway/
  UI restrictions plus a completion-port memory-limit watchdog and live
  `UpdateLimits`. ACLs grant the container SID only the state tree (RW) and
  daemon/executor/read-only paths; the daemon API is a named pipe created
  inside the AppContainer namespace with a user+container DACL, and
  `daemon.json` publishes the outside session path. The watchdog serves an
  additional named pipe for envelope/lease IPC so the sandboxed daemon stays
  connected; Tauri's Rust side bridges loopback TCP to that daemon pipe (so
  the webview keeps working while Host/Origin/token checks remain enforced
  and native approval also uses the pipe). Local inference is launched via a
  supervisor-owned sandboxed helper in a separate uncapped Job Object (named
  pipe control protocol; only the configured llama-server path); the daemon's
  Local `infer.Manager` uses it and `ChatShared` stays direct/capped. Reports
  show `job=enforced`, `isolation=enforced`, `local-executor=enforced`, or
  report the failed layer with a reason on fallback. macOS launches under
  `taskpolicy -b` +
  `sandbox-exec -p` with a deny-by-default profile (exec only from
  daemon/executor dirs, state read/write, loopback only for configured
  ports) and a 50 ms libproc/cgo process-tree watchdog enforcing CPU share
  and memory kill with live updates; builds without cgo report `watchdog`
  unavailable. Local inference is brokered through a sandboxed helper over an
  inherited Unix socketpair fd (`fd:3`) whose subtree the watchdog excludes
  from caps while still cleaning it up on exit; Shared execution stays direct/
  capped. Generated Seatbelt profiles are unit-tested on every host and
  Windows/macOS adapter tests run in CI's `supervisor-platforms` matrix,
  including Windows AppContainer escape probes, the AppContainer daemon
  named-pipe API/watchdog IPC, local-executor 64 MiB-cap vs 96 MiB-balloon
  runtime tests on both platforms, and Windows `app` CI tests for the Tauri
  pipe client/bridge.
- `store.Store` keeps a mirror/projection of the watchdog envelope (`state.json`
  `"governor"`) for legacy settings/status compatibility and tests; the
  authoritative store is now governor-owned outside daemon writable state.
  `GET/PUT /api/governor` and `PUT /api/settings` route through the watchdog
  backend (or embedded store in API unit-test fallback) enforcing lower-only
  UI updates; only the native-header path can raise/enable. If the watchdog is
  absent at startup, `qm-daemon` runs Local-only and native Shared enables
  return 503. If it dies mid-run, lease operations fail closed with
  `ErrGovernorUnavailable` and seeding stops, while reads serve the cached
  mirror and lower-only updates (lower caps/disable/leave Shared) still apply
  locally, stop sidecar/seeds immediately and persist a 0600
  `pending-governor-envelope.json`. On the next watchdog connection the daemon
  replays that pending envelope through watchdog lower-only validation; if the
  remote envelope changed such that the exact update is no longer lower-only,
  it fails closed by leaving Shared mode while keeping the remote lower caps.
- `transfer.Service` uses a `governor.Controller` (watchdog IPC client in
  production, embedded governor in tests) and receives authoritative updates
  through `ApplyGovernorEnvelope`. Seeding reports guards and requires a
  watchdog lease (`NetworkWorkAllowed`); a 500 ms guard/lease tick renews the
  2 s lease and revokes it/stops seeds on foreground, battery/unknown power,
  metered, idle-required, Shared-mode-off, monthly-cap, lease or watchdog
  failure conditions. Leaving Shared mode stops the sidecar and clears mode
  state. Separate upload/download caps (`upPct`/`downPct` or lower Kbit/s
  overrides using `-uplink-mbit`/`-downlink-mbit`, default 20 Mbit/s) are
  pushed to the sidecar `set_rate` on updates and restored after sidecar
  restart; the sidecar throttles seed uploads and peer-fetch downloads with
  separate shared token buckets (Local mode stops the sidecar and clears both
  caps). Existing monthly upload byte accounting remains authoritative.
- `infer.Manager.ChatShared` and `ChatSharedTokens` are the Shared donor
  execution paths: admission (memory/KV/policy/lease/guards/duty) plus
  per-delta `CanStartQuantum`/`Debit` preemption with content-free errors;
  missing governor/guards fails closed. The daemon passes its governor
  controller and guard-state callback into `infer.New`; `ChatSharedTokens` is
  wired through `sharednode` / `-shared-donor-config`. `ChatSharedTokens` detokenizes input
  tokens via llama-server `/detokenize`, runs the governed streaming chat, and
  tokenizes the reply via `/tokenize`; `qm-daemon -shared-donor-config` runs a
  configured single-session `sharednet`/`sharednode` donor using it with
  watchdog guard reports and lease grant/renew/revoke. `ChatShared`/token
  paths register the running `llama-server` PID with the watchdog resource
  monitor under the lease before streaming (stopping the executor and failing
  closed if registration fails) and unregister on exit. Local `Chat`
  intentionally ignores donation caps/leases.
- `qm-daemon` maps hardware idle/power/metered state into fail-closed
  `GuardState` and passes the transfer service as the governor reporter;
  `GET /api/status` includes a metadata-only `governor` snapshot (envelope,
  CPU/GPU duty buckets, active lease count and resource monitor fields) and
  the latest activity events.
- **Metadata-only activity log + live meters:** `internal/activity` persists
  a bounded 0600 `activity.json` with fixed validated fields only (no
  free-text/content field); download, seed, peer-fetch and Shared inference
  paths record events, `GET /api/activity?limit=N` lists them newest first and
  `GET /api/status` includes the latest 20. `-activity-retention` (default
  720h, `0` disables) prunes older metadata events at startup for retention
  hygiene. The watchdog persists its own
  bounded 0600 activity log (envelope updates, guard transitions, monitor
  kills without PIDs), exposes `GET /v1/activity`, and the daemon merges both
  streams newest-first with local fallback on watchdog failure. Share & donate
  shows live CPU/GPU duty-vs-window-cap and VRAM/kill/unavailable meters from
  `governor`, live RAM usage and disk free/total from `/api/status`, session
  peer-download bytes from sidecar `download` events, independent lower-only
  upload/download speed sliders, and recent activity with manifest prefixes/
  counts/durations and no content.
- Shared execution (`ChatShared`/`ChatSharedTokens`) stays in the daemon's
  capped scope and never uses the Local executor helper/cgroup (tested).
  Successful Shared whole-model or pipeline-stage execution populates the
  opted-in donor cache with verified manifest/stage slices (metadata-only
  cache activity, StorageCache/Disk gated), and partial donor-slice cache
  entries seed only their verified manifest files.
  Still pending: manual cross-OS validation of the native dialogs,
  real-device/cross-vendor GPU sampling and Phase 2 GPU gate evidence.

Privacy acceptance tests cover P2 no-persistence (real daemon restart/crash
canary sweep across state/temp/crash/work/logs plus app storage/IndexedDB/
console sweep), P3/P6 prompt-free canary sweeps across a real
daemon+governor+sidecar Shared-mode process, watchdog/governor metadata
rejection/log/state scans, Shared executor logs/state/error paths, and the Rust
sidecar process; P7 telemetry absence is checked by a production-source/manifest
audit, a fresh-install daemon runtime test against a fake collector env and the
App UI test; P8 covers metadata-only request/votes with no voter/device/bucket/
cookie identity or persistence in API and app tests; P10 covers API token/Host/
Origin/preflight/no-store defenses, llama-server private-socket/per-session-key
isolation, hybrid signature/trust-list tamper regression and strict Tauri CSP/
no-remote-script checks. P2/P8/P10 are wired into the Daemon and App workflows
alongside P3/P6/P7; relay/Shared inference transport P4/P5/P9 canaries remain
pending with those features.
Tests cover envelope updates, duty bounds/refill/overshoot, admission math and
caps, lease expiry, guard fail-closed behavior, queue/preemption decisions,
transfer lease/preemption/mode-boundary integration, executor Shared
admission/quantum/foreground/lease/mode preemption, API snapshot output,
API governor-backend routing/forwarding/503 fail-closed behavior, watchdog
store/token/IPC/lease/guard/admission/duty/quantum/fail-closed client tests,
offline lower-only queue/reconcile/fail-closed tests, Linux supervisor policy/
integration/degraded tests (real cgroup files, secret/TCP Landlock checks,
MPTCP seccomp refusal, separate local-executor cgroup move, live
`UpdateLimits` cgroup file changes), a supervised real-daemon test with live
envelope limit update, a real `qm-governor` process
persistence/restart/kill test, and a Linux daemon-process socket/network
capture test (`cmd/qm-daemon`) with the real watchdog proving Local inference
opens only the loopback API TCP listener (no UDP/P2P socket, no tracker
contact, no sidecar), native-approved Shared gets a watchdog lease,
Shared→Local stops the sidecar and clears leases in both processes, and after
watchdog kill an offline leave-Shared stops the sidecar and queues the 0600
pending envelope. GPU/VRAM monitor tests cover the NVIDIA sampler parser and
unavailable errors via an injected runner, cumulative/utilization GPU duty
metering with Local-process exclusion and counter resets, tracked-donor VRAM
kill ordering/lease revocation/untracked safety/kill-failure retry,
fail-closed unavailable or unattributed samples, watchdog process-registration
IPC and status snapshots, and executor PID registration/cleanup.

## Reciprocity primitives (`internal/reciprocity`)

`internal/reciprocity` implements the v1 local primitives from
`12-identity-reciprocity-credits.md`:

- `Receipt`/`SignedReceipt`: deterministic canonical CBOR metadata-only receipt
  (`v=0`, kind, manifest/tile id, optional stage/lease/steps/spot_check,
  distinct donor/requester node ids, units, start/end ms, `sha256:`/`blake3:`
  hashes), Ed25519 signatures over a domain-separated payload, and
  `rcpt:<sha256>` deterministic id. Strict decoding rejects unknown fields,
  duplicate/non-canonical keys, trailing bytes, oversize input and tampered
  signatures.
- `Ledger`: local metadata file (`0600` in `0700`) bound to the local node key;
  continuous exponential decay (30-day default half-life), per-peer/daily
  caps and diminishing returns, bounded receipt-id/peer storage, receipt-age
  and clock-skew checks, inbound credit vs outbound visibility, persisted
  bounded voided-lease rejection (`VoidLease`/`ErrReceiptVoided`), and `Reset`
  that leaves local model files untouched. Tests include deterministic vector,
  tamper/validation, cap/decay/rollover, lease-void/receipt-rejection and
  privacy canary coverage.

`qm-daemon` opens the ledger at `<state-dir>/reciprocity.json` and projects
decayed peer balances (one 1 GiB-equivalent per priority tier, clamped by the
sidecar) into the transfer scheduler for fetch peer weighting and upload-slot
tit-for-tat. `GET /api/reciprocity` and `/api/status` expose metadata-only
stats; `POST /api/reciprocity/receipts` accepts a dual-signed receipt
(base64 JSON or raw CBOR) and applies it with replay/party/lease-void checks,
returning metadata only. With `-auditor-keys FILE` (and optional
`-denylist-state FILE`, default `<state-dir>/denylist.json`), `qm-daemon`
opens the strict denylist store, reconciles voided leases on startup, exposes
`GET/POST /api/denylist`, `POST /api/denylist/bundle` for atomic canonical
publication-bundle import, and wires `OnRevoke` into `Ledger.VoidLease`.
Receipt generation from inference protocol flows is wired into whole-model
and pipeline-stage Shared sessions and exposed through requester APIs; inbound
credit uses `Ledger.ApplyAsRequester` with the ephemeral conversation key.
Portable receipt bundles/issuer primitives live in `internal/reciprocity`
(`ReceiptBundle`, `PortableIssuer`, TLS-only `POST /v1/receipts/redeem` handler
with metadata-only results); donors collect earned receipts in a bounded
`ReceiptWallet` (metadata-only signed receipts, default private 0600
`<state-dir>/portable-receipts.json`), and `-portable-issuer URL` enables
`GET /api/reciprocity/portable` plus `POST /api/reciprocity/portable/redeem`
through the HTTPS-only strict client (`PortableRedeemClient`);
blind-token issuance/redemption lives in
`internal/blindtoken` and daemon donor queue verification is wired through
`-shared-priority-issuers`. Optional strict private 0600 `StatePath`
persistence (blind-token issuer caps/verifier spent digests and portable
issuer receipt/device/requester counters) is implemented with atomic rollback;
portable receipt redemption applies privacy-preserving per-device/day
distinct-requester caps (salted hashed requester keys, bounded tracked table,
untracked fallback so honest ephemeral-key diversity is never blocked, and
`requesterLimited` metadata). Public issuer deployments, multi-instance/HA
state, multi-issuer settlement policy, Phase 4 Sybil policy tuning and
external denylist distribution channels remain pending.

## Signed catalogue files

`-signed-catalog` layout (everything is a DSSE envelope):

```
<catalog-dir>/tiler-list.json    signed by a pinned index key
<catalog-dir>/manifests/*.json   each signed by a tiler in that list
<catalog-dir>/tombstones/*.json  optional DSSE tombstone records
```

Tombstone payloads (`application/vnd.quiltmesh.tombstone+json; v=0`) carry
`{tombstone, reason, by, time}` and follow SPEC §4.2: a valid tombstone is
hybrid-signed by a followed index key or by the manifest's own tiler. A
tombstoned manifest is omitted from the catalogue and is not seeded; its local
file is not deleted. Tampered tombstone envelopes fail the load closed, while
a tombstone for another digest or from an unrelated signer is ignored.

`-trust-roots` is JSON pinning index hybrid keys:

```json
{
  "index_keys": [
    { "ed25519": "ed25519:<base64url>", "mldsa65": "mldsa65:<base64url>" }
  ]
}
```

Load fails closed on a bad/expired tiler list, untrusted index or tiler,
non-canonical payload, unsupported schema or bad manifest. Multi-file
manifests are accepted and downloaded/resumed file-by-file. Signed entries
get digest-derived IDs (`qm-<hex>`) and show `Signed manifest · <tiler>` in
the UI trust pill.

### Operator tiling CLI (`qm-tile`)

`qm-tile` validates a GGUF file with the strict validator, computes the
canonical tiles and BLAKE3/SHA-256 hashes, and writes a SPEC §4 manifest
ready for `qm-sign`. It emits tiler `qm-tile/0.3.0`; pass
`-experts-group-size N` for MoE files to group each block's `*_exps`
tensors into `experts/<i>/<g>` tiles and record `experts.group_size`.
It does not sign, and `-redistribute` stays off unless the reviewer
confirms the exact license.

```bash
go build -p 8 -o qm-tile ./cmd/qm-tile
./qm-tile -out manifest.json \
  -model-id org/model-family -family Family -variant-name Q4_K_M \
  -params 7000000000 -context-max 32768 \
  -license-spdx Apache-2.0 -redistribute \
  -source https://huggingface.co/org/repo/resolve/<commit>/<file>.gguf \
  model.gguf
```

### Compiler planner CLI (`qm-plan`)

`qm-plan` runs the baseline Phase 1 hardware/cost model (`internal/compiler`)
over the loaded catalogue: it filters by context/quality-loss ceiling and
memory fit, selects a variant (GPU when it fits, else CPU), estimates
download/load/first-token time and TPOT/tokens per second, chooses a compatible
smaller draft model when available, and emits a tile-priority plan file for
`qm-daemon -tile-plan`. The formulas are transparent starting heuristics, not
yet calibrated by the Phase 1 three-machine prediction gate.

```bash
go build -p 8 -o qm-plan ./cmd/qm-plan
./qm-plan -model-id qwen3-8b-q4km -context 4096 -out plan.json
# optional deterministic profile input: -profile-json hardware.json
qm-daemon -tile-plan plan.json ...
```

Plan priorities put `header` first, then draft-model tiles, planned-needed
tiles/roles, then the rest; within a tier the sidecar scheduler applies
rarest-first and manifest order.

### Model requests service (`qm-requests`)

The app reaches the board through the local daemon's `/api/requests` proxy
(configured via `-requests-url` / `QUILTMESH_REQUESTS_URL`, default
`https://requests.quiltmesh.com`). The proxy forwards only public metadata routes and
never forwards the daemon bearer token or exposes admin routes.

`qm-requests` serves the metadata-only request/vote API and private report
queue. It will run behind HTTPS/Caddy in deployment; the default listener is
loopback. The optional admin token file must be mode 0600; without it the
maintainer PATCH/reports routes return 404.

```bash
go build -p 8 -o qm-requests ./cmd/qm-requests
./qm-requests -addr 127.0.0.1:8788 -data requests-data/requests.json \
  -admin-token-file admin.token
```

Public routes use JSON only (`Content-Type: application/json`); write bodies
carry an anonymous client-generated `bucket` token (base64url, 16–64 random
bytes) for short-lived in-memory dedupe/rate limits, never an account or
device key. Requests are capped at 20 open submissions/bucket/UTC day, 200
votes/bucket/day and 20 reports/bucket/day. Votes are aggregate-only; reports
and contact fields are visible only to the admin-token holder.

| Route | Purpose |
|---|---|
| `GET /v0/requests?status=&q=&sort=votes\|recent&limit=&cursor=` | public list/detail metadata |
| `POST /v0/requests` | submit metadata request (merges normalized duplicates) |
| `GET /v0/requests/{id}` | public request/status/manifests |
| `POST /v0/requests/{id}/vote` | `{bucket}` → `{id, votes}` aggregate counter |
| `POST /v0/requests/{id}/report` | `{bucket, reason, note?, contact?}` private report |
| `PATCH /v0/requests/{id}` | maintainer `status`, `statusNote`, `duplicateOf`, `manifests` (admin bearer token) |
| `GET /v0/admin/reports` | maintainer report queue (admin bearer token) |

### Operator signing CLI (`qm-sign`)

```bash
go build -p 8 -o qm-sign ./cmd/qm-sign
./qm-sign keygen -out index.key.json -trust-root trust-roots.json
./qm-sign keygen -out tiler.key.json
./qm-sign keygen -out operator-root.key.json -operator-roots operator-roots.json
./qm-sign keygen -out log.key.json -transparency-roots log-roots.json
./qm-sign manifest  -key tiler.key.json -in manifest.json  -out signed/manifests/model.json
./qm-sign tiler-list -key index.key.json -in tiler-list.json -out signed/tiler-list.json
./qm-sign tombstone -key tiler.key.json -in tombstone.json -out signed/tombstones/t.json
./qm-sign role-cert -key operator-root.key.json -in role-cert.json -out signed/role-cert.dsse.json
./qm-sign role-revoke -key operator-root.key.json -in revocation.json -out signed/revocation.dsse.json
./qm-sign verify-role-cert -in signed/role-cert.dsse.json -roots operator-roots.json \
  [-revocation signed/revocation.dsse.json]
./qm-sign verify-inclusion -proof signed/manifests/model.json.proof.json \
  -log-roots log-roots.json [-manifest man:<hex>]
./qm-sign release -key update-key-a.json -key update-key-b.json \
  -in release.json -out release.dsse.json
./qm-sign verify-update -in release.dsse.json -keys update-roots.json \
  [-at 2026-12-19T12:00:00Z]
./qm-sign denylist -key auditor.key.json -in deny-record.json -out deny.cbor
./qm-sign verify-denylist -in deny.cbor -auditor ed25519:<base64url>
./qm-sign denylist-bundle -in deny-a.cbor -in deny-b.cbor \
  -auditor ed25519:<base64url> -out deny-bundle.cbor
./qm-sign verify-denylist-bundle -in deny-bundle.cbor -auditor ed25519:<base64url>
./qm-sign log-append -dir signed/log -manifest man:<hex>
./qm-sign log-proof -dir signed/log -manifest man:<hex> -key log.key.json \
  -log-id project-log -origin project/quiltmesh/transparency/v0 \
  -out signed/manifests/model.json.proof.json
./qm-sign catalog-publish -src staged -dest published \
  -trust-roots trust-roots.json -log-roots log-roots.json
./qm-sign verify-index-policy -in index-policy.json [-index partner]
./qm-sign update-roots -key update-a.key.json -key update-b.key.json \
  -key update-c.key.json -out update-roots.json
./qm-sign update-observe -state update-state.json -keys update-roots.json -in release.dsse.json
./qm-sign update-install -state update-state.json -keys update-roots.json -in release.dsse.json
./qm-sign update-status -state update-state.json -keys update-roots.json
./qm-sign verify-relay-config -config relay-config.json -roots operator-roots.json \
  [-split-trust=true] [-compute-operator compute-gamma]
./qm-sign image-record -key update-a.key.json -key update-b.key.json \
  -in image-record.json -out image-record.dsse.json
./qm-sign verify-image-policy -in image-policy.json \
  -image sha256:<hex> -platform sev-snp [-at 2026-12-19T12:00:00Z]
```

Maintainer request-board CLI:

```bash
go build -p 8 -o qm-requests-admin ./cmd/qm-requests-admin
./qm-requests-admin reports -url https://requests.quiltmesh.com -admin-token-file admin.token
./qm-requests-admin patch req-2026-0001 -url https://requests.quiltmesh.com \
  -admin-token-file admin.token -status accepted -manifest man:<hex>
./qm-requests-admin tombstone -url https://requests.quiltmesh.com \
  -admin-token-file admin.token -manifest man:<hex> -note "upstream takedown"
```

`qm-requests-admin` uses a separate 0600 admin token file (never printed),
rejects plain http for non-loopback URLs, and calls only authenticated admin
endpoints. `tombstone` marks accepted requests linked to that manifest
`tombstoned` while preserving votes and leaving local files untouched.

Explicit donor cache CLI:

```bash
go build -p 8 -o qm-cache ./cmd/qm-cache
./qm-cache add -state-dir /path/to/state -id cached-model-1 -manifest man:<hex> \
  -file Qwen3-0.6B-Q8_0.gguf=/path/to/verified.gguf
./qm-cache list -state-dir /path/to/state
./qm-cache stats -state-dir /path/to/state
./qm-cache remove -state-dir /path/to/state -id cached-model-1
./qm-cache enforce -state-dir /path/to/state -max-bytes 50000000000 -max-free-pct 10
./qm-cache prune -state-dir /path/to/state -max-age 720h
```

Cached entries matching a redistributable catalogued manifest are seeded by
`qm-daemon` only when Shared mode, seeding and storage-cache donation are all
enabled; disabling storage-cache stops those cache seeders immediately.

Warm-route hint CLI:

```bash
go build -p 8 -o qm-route ./cmd/qm-route
./qm-route plan -request request.json -routes routes.json -out plan.json
./qm-route plan -request request.json -tracker https://tracker.example -out plan.json
./qm-route replan -request request.json -routes routes.json \
  -previous plan.json -failed-stage layer-1 -failed-donor ed25519:... \
  -out replanned.json
```

`qm-route` reads strict metadata-only JSON request/route hints (route entries
may carry the donor's relay `sessionId`), or discovers signed donor hints from
one or more `-tracker` base URLs (re-verifying each announcement's signature
and expiry), enforces relay-only paths/leases/fit/TTL and
distinct/adjacent-donor pipeline constraints, and on churn excludes failed
donors and previous donors of failed stages. It never contacts donors/relays
or handles prompt content.

Signed manifest `pipeline` descriptors may pin `allowed_contrib_ops`
(namespaced `domain:OpType` entries, never standard/forbidden ops) so ONNX
Runtime contrib ops are allowlisted by the signed descriptor and covered by
the manifest digest; unknown/unlisted/forbidden ops fail closed during
descriptor, manifest and stage graph validation.

Signed manifest tokenizer assets (`tokenizer` field; format
`hf-tokenizer-json-bpe/0`) pin hashed tokenizer.json/tokenizer_config.json
files and the chat-template SHA-256. `qm-tile` can add them with
`-tokenizer-json FILE -tokenizer-json-source URL -tokenizer-config FILE
-tokenizer-config-source URL`; the daemon caches verified assets under
`<state-dir>/tokenizer-cache` (0700, files 0600, SHA-256/size checked) using
the same HTTPS source allowlist as model files. The requester compiles the
pinned chat template into a bounded interpreter (loops/conditionals,
namespace variables, slices, safe string methods/filters including `length`,
`tojson`, `split`, `first`/`last`; Qwen3 template fixture covered) and fails
closed on unsupported constructs. The built-in Qwen3 preview manifests
reference pinned Hugging Face tokenizer assets. Optional manifest `pipeline`
descriptors are validated against manifest files/ops and drive the sequential
multi-tensor stage requester. Optional per-stage fixed-shape `states` bindings
(`kind` `hidden`/`kv`) are carried across requester `decodeSteps` (default 1,
max 8): step 1 zero-initializes state, later steps carry each verified state
output into its input and feed the previous final token back to the root
token tensor, and in-memory state is zeroed on return; each step uses a fresh
stage lease with no donor-side state persistence or KV migration. The daemon
can now serve a signed multi-input/multi-output stage slice as a governed donor via
`-shared-donor-config` with a `"stage"` field and
`-stage-executor`/`-stage-onnxruntime`. Descriptor-driven branching DAGs with
a single prompt root, single token sink, multi-output stages and fan-in joins
are supported, and descriptor `experts` groups drive MoE router-stage
selection, selected slice fan-out to distinct donors, zero-filled unselected
slices, combine aggregation and executed-stage receipts. Optional `queue`
config enables bounded donor queue/rate/fairness control
(`queue_join`/`queue_pos`/`queue_leave`); `-shared-request-queue` makes the
daemon requester wait for a donor queue reservation before offers. Whole-model
donors also capture bounded top-k logprobs from llama-server when token mapping
is exact, and the requester runs a metadata-only spot-check scheduler/replay
loop (`-shared-spot-checks`, default on; `QUILTMESH_SHARED_SPOT_CHECKS=0`
disables): withheld prompt tokens/expected top-k live only in memory and are
wiped after replay/close, replay uses a different donor with a fresh
ephemeral key and non-double-counted receipt, mismatches call
`Ledger.VoidLease`, and counts/results are exposed at `GET /api/spot-checks`
and `/api/status.spotChecks`. Pipeline stages with float hidden-state/logit
outputs are also spot-checked asynchronously: stage inputs/expected outputs
are copied only into bounded memory and wiped after replay/close, an
alternate donor is replayed with a fresh ephemeral key and ignored receipt,
float tensors must match by cosine >=0.999 and non-float tensors exactly,
mismatches void the lease, and metadata-only `stageStats`/`stageResults` plus
`/api/status.stageSpotChecks` are exposed. `internal/blindtoken` implements RFC 9474
blind-token issuance/redemption (device-signed TLS issue endpoint, pluggable
`IssueAuthorizer`, per-device caps, pinned-key/epoch/denomination/expiry
checks, bounded local spent set, <=512-byte proofs), and
`-shared-priority-issuers FILE` (or `QUILTMESH_PRIORITY_ISSUERS`) loads strict
issuer public-key JSON to give donor queues a concrete `PriorityVerifier`.
Stage offers send metadata-only `checkpoint_ref` hashes derived from verified
tensor inputs/outputs; failed stage attempts retry/recompute up to
`MaxAttempts` (default 2) on another distinct donor within the request
deadline and only successful attempts apply receipts. Each stage attempt is
bounded by `StageAttemptTimeoutMs` (default 5 s, capped by the request
deadline), and donors that fail are excluded from retries and later decode
steps of the same request. Optional descriptor
`states` bindings carry explicit fixed-shape hidden/KV tensors across
`DecodeSteps` (zero-initialized, transported over stage input/output frames
with digests, wiped from memory on return; no donor-side persistence/migration
and MoE expert-group stages with state bindings are rejected). Descriptor
`compression` values `none`/`zstd`/`lz4` are validated against
`allowed_compression`; stage tensors are compressed per tensor on the wire
only when the frame shrinks, raw frames are the fallback, decompression is
bounded to the exact declared tensor size, and signed receipts bind raw
uncompressed tensor digests. Stage
config/helper requests enforce an explicit CPU-only execution-provider policy
and reject non-CPU/GPU providers before graph/runtime use. Sink outputs may be
integer token tensors or float f16/bf16/f32 logits decoded requester-side with
deterministic temperature/top-k/top-p/seed sampling (zero temperature =
argmax); real GPU execution-provider support, long-context/large-model KV-cache
state-binding decode calibration, public
blind-token issuer deployment/multi-instance state (optional private 0600
persistence across restarts is implemented), external denylist distribution
and real-model DeepSeek-class MoE scale remain pending. Real Qwen3 0.6B ONNX
stage hidden/KV output validation and tolerance calibration passed (P3b), and
stateful fixed-shape KV-cache/position bindings passed 4 greedy decode steps
across 9 relay donors matching the S9 reference tokens (P3c). Scaling the
stateful cache to `state_len=64`/`max_seq=64` with a 20-token prompt and 4
decode steps matched S9 reference `[9, 9707, 198, 9]` (P3h;
`spikes/results/P3h.md`). A 128-slot cache filled completely with a
125-token prompt + 4 decode steps also matched S9 reference
`[9, 9707, 198, 9]` across 9 distinct relay donors, using the production
90 s stage lease for the ~72 MiB head logits output (P3i;
`spikes/results/P3i.md`). A fully-filled 256-slot cache with a 254-token
prompt + 3 decode steps matched S9 `[9, 9707, 198]` across 9 relay donors
with chunked 1 MiB KV states and calibrated longer-context logprob tolerance
(P3j; `spikes/results/P3j.md`). A 512-slot cache with a 256-token prompt + 3
decode steps crossed the 256-token boundary, matched S9 `[198, 9, 9707]`
across 9 relay donors with chunked 2 MiB KV states, and calibrated the
≥256-token tail-token logprob limit to 0.30 (P3k;
`spikes/results/P3k.md`). On a real Windows 10 host with an NVIDIA GTX
1050 Ti, the ONNX Runtime 1.22.0 DirectML provider ran the real stateful
Qwen3 0.6B stages and 4-step relay decode with exact reference tokens, while
missing CUDA failed closed; DirectML was slower than CPU on the tiny stages
(P3l; `spikes/results/P3l.md`). On a real Linux RTX 3090 host, ONNX Runtime
1.22.0 CUDA execution ran the same stages and relay decode with exact
reference tokens, also slower than CPU on the tiny stages; the stage sandbox
now grants accelerator device nodes and narrow CUDA UVM IPC only to an
explicitly requested GPU provider, revalidated under the sandbox on a local
GTX 1080 (P3m; `spikes/results/P3m.md`). Gated real-model tests now accept
`QM_STAGE_PROVIDER` (`cpu`/`dml`/`cuda`/`tensorrt`/`coreml`/`openvino`) and
log the active provider. Under default
10% volunteer envelopes, an 11-donor-process two-host lab pipeline measured
0.107 tokens/s for 4-step stateful decode and resumed from a mid-decode
step-2 donor `SIGKILL` in 6.206 s on an alternate donor (P3e;
`spikes/results/P3e.md`). A five-host run mixing Linux, a home-LAN Windows
host and two Azure cloud Windows spot VMs with nine distinct primaries plus a remote
backup head measured 0.116 tokens/s and a 6.859 s churn resume (P3n;
`spikes/results/P3n.md`). Stage spot audits also caught injected garbage
`embed` outputs from a second-host alternate relay donor on all four sampled
leases, voiding each lease and ignoring the replay receipt (P3f;
`spikes/results/P3f.md`). With 60 leases per donor across 15 real stateful
decode requests and the default 2% sampler, 9 of 360 established leases were
audited — **2.500% established-donor overhead** against the ≤5% gate (P3g;
`spikes/results/P3g.md`).
Stage execution debits measured helper process CPU time normalized by logical
CPUs (falling back to one busy core) rather than wall time.
`qm-stage-exec` runs persistently per stage with up to 4 warm CPU ONNX
Runtime sessions cached by graph/IO/op/weight policy; the helper is killed
on error/timeout and closed on daemon shutdown, while signed files/policy
are re-validated before every request.

Reference HTTPS opaque-frame relay for `internal/sharednet`:

```bash
go build -p 8 -o qm-relay ./cmd/qm-relay
./qm-relay -addr 127.0.0.1:8790 -tls-cert relay.crt -tls-key relay.key
```

`qm-relay` is TLS-only (refuses plaintext listeners), keeps bounded
in-memory per-session requester/donor mailboxes, forwards opaque padded frames
without decrypting/logging payloads, and expires idle mailboxes. It is the
reference transport for `sharednode`/`sharednet` loopback and deployment
tests; iroh-relay deployment from `13-relay-operator-runbook.md` remains
separate operational work. `internal/attested` adds the private-network
attestation runtime primitive: a TLS-only `/v1/attest` handler issuing
nonce-bound reports for bounded expiring X25519 session keys through a
pluggable report issuer, a matching client that verifies policy/vendor
`ReportVerifier` and pins the attested peer key during `sharednet` introduce,
and tests running whole-model/stage protocol sessions only inside a verified
attested channel with fail-closed no-Shared-fallback behavior. Real vendor
quote parsers/daemon private-route flags/UI and attested image deployment
remain pending.

Single-session production Shared donor wiring:

```bash
./qm-daemon -state-dir /path/to/state -shared-donor-config donor-session.json \
  [-shared-ca-cert relay-ca.pem] \
  [-stage-executor /path/to/qm-stage-exec -stage-onnxruntime /path/to/libonnxruntime.so]
```

`-shared-ca-cert FILE` (or `QUILTMESH_SHARED_CA_CERT`) pins an additional CA
for Shared relay TLS connections (private/test relays); it applies to both
`sharednet` requester API calls and `-shared-donor-config` sessions.

`donor-session.json` is strict JSON (`schema:0`) containing the HTTPS
`relay_url`/`relay_ticket`/`session_id`, downloaded `model_id`/`manifest`/
`template_hash`, admission bounds and KV dimensions. Optional
`execution_provider` may be `cpu` (default) only; GPU/accelerator provider
names fail startup validation closed before any stage graph/runtime load.
Optional strict `queue`
object fields set bounded donor queue/rate/fairness behavior: `max_entries`
(default 32), `max_per_session` (default 4), `max_active` (default 1),
optional sliding-window `rate_limit` + `rate_window_ms`, `max_wait_ms`
(default 30000), `ready_timeout_ms` (default 5000), `estimated_service_ms`
(default 1000) and `poll_interval_ms` (default 50). Queue mode accepts
`queue_join`/`queue_pos`/`queue_leave` before offers, declines direct offers
with `busy`, reserves ready slots for at most `ready_timeout_ms`, and keeps
queue state metadata-only. Priority proof verification is concrete when
`-shared-priority-issuers FILE` pins blind-token issuer public keys
(`internal/blindtoken` strict JSON keyset: `key_id`, `epoch`,
`denomination`, `not_before_ms`, `expires_ms`, `public_key_pem`); valid
first-seen proofs contribute their fixed denomination rank and
expired/spent/malformed proofs fail closed to `bad_proof`, while token-free
joins remain free. Route hints handed to a
requester carry that `sessionId` alongside the relay URL/ticket so it contacts
the configured donor session without out-of-band session setup. `qm-daemon` validates it
at startup, reports guards and requests/renews/revokes watchdog leases, and
runs `sharednode.ServeWholeDonor` through `infer.Manager.ChatSharedTokens`
(llama-server `/detokenize` → governed `/v1/chat/completions` stream →
`/tokenize`). Adding an optional `"stage": "<stage-id>"` selects a signed
pipeline manifest stage instead: `template_hash` becomes optional, the stage
graph/weight files must be present locally under the downloaded model and
pass strict `internal/onnx` graph validation (allowlisted ops exactly
matching the stage descriptor, no control-flow/subgraph/function/training/
sparse ops, bounded embedded tensors, external-data refs only to signed stage
weight names), and the configured bounds must not exceed the stage
descriptor. The daemon then serves `sharednode.ServeStageDonor` over the
relay-only TLS peer with descriptor-pattern input validation, dynamic output
tensor specs, governor admission/duty/lease renew/revoke, and per-stage
receipts; each stage execution runs in the separate `qm-stage-exec` process
(CPU ONNX Runtime, up to 64 named input/output tensors using
`tensor_index`/`tensor_count`, stage data chunked over
`stage_input_chunk`/`stage_output_chunk` up to 256 MiB total per side
(including >16 MiB real-daemon and resumable >64 MiB preempted output
streaming with relay 429 back-pressure and receipt-bound merged outputs),
descriptor-allowlisted per-tensor zstd/lz4 wire compression with raw fallback
and exact-size bounded decompression, with ≤1 MiB wire frames,
output/timeout bounds, stderr discarded, content-free
error codes and best-effort buffer zeroization). `-relay-config`/
`-operator-roots` relay validation applies to both donor and requester paths.
Warm helper process/session reuse (up to 4 cached CPU ONNX Runtime sessions,
revalidated files/policy per request, helper killed on error/timeout or
daemon shutdown) is implemented. Real GPU execution-provider support (non-CPU
provider requests fail closed) and real-model DeepSeek-class MoE scale remain
open. Prompt/answer/tensor content is never logged or
persisted; errors are content-free codes. Successful sessions exchange a requester-signed receipt
proposal and donor-countersigned dual-signed receipt over the encrypted link
(`sharedproto.TypeReceipt`), apply donor outbound coverage to the local
ledger, and the daemon requester API applies inbound credit via
`Ledger.ApplyAsRequester`; denylist `OnRevoke` voids leases. The donor
session remains dormant with no relay connection while Local; with configured
`-tracker` URLs it serves sequential sessions, rotates its session id,
publishes/withdraws signed warm-route hints per session, and cancels the relay
session when Shared mode/resources are disabled. The requester API discovers
those hints when explicit `routes` are omitted. iroh rendezvous deployment,
concurrent/operator multi-session scheduling and advanced route/operator
requester UI remain pending.

Inputs are raw JSON payloads; outputs are DSSE envelopes ready for
`-signed-catalog` (or operator role-certificate consumers). `keygen` writes
private key files with `0600` and refuses to overwrite; signing commands
reject group/world-accessible key files. Role certificates/revocations use
the same hybrid Ed25519+ML-DSA-65 roots (`internal/rolecert`, 12 §2.1):
boost/premium/relay roles, constrained privacy classes, max 32 coarse
capability tokens, max 7-day cert TTL / 30-day revocation TTL, canonical
payload checks, strict expiry, trusted-root and fail-closed revocation
verification plus node-key possession-proof helpers. `verify-role-cert` prints
metadata only; daemon route labels derive per request via
`RouteVerifier`/`RouteLabeler` (`/api/status` and chat SSE), Shared
warm-route hints and seeding tracker announces carry optional role
certificates with session/announce-scoped possession proofs, and pinned
tracker roots/revocations verify them.
`verify-inclusion` verifies a proof bundle's embedded hybrid-signed checkpoint
against pinned `log-roots.json` keys and RFC 6962 inclusion path for the
manifest digest (`internal/transparency`); `keygen -transparency-roots` writes
that pinned roots file. `release` combines repeated hybrid signer keys into a
threshold release envelope (`internal/update`); `verify-update` verifies a
2-of-3 pinned `update-roots.json` (`{"schema":0,"update_keys":[...]}`; emergency
releases require every pinned key), canonical payload and metadata bounds, and
prints metadata only. `denylist` signs a fixed-field denylist record as
canonical CBOR; `verify-denylist` checks a pinned auditor Ed25519 node id and
prints metadata only (`internal/audit`); `denylist-bundle` /
`verify-denylist-bundle` canonicalize and verify deterministic-CBOR
publication bundles for `POST /api/denylist/bundle` atomic import. `verify-relay-config` validates a
strict relay config against pinned operator roots, relay-only role
certificates/revocations, retention/privacy metadata and split-trust/at-least-
two-independent-relay requirements (`internal/relayconfig`); the same config
can be pinned by `qm-daemon -relay-config FILE -operator-roots FILE`, whose
requester revalidates configured relay URLs/role certs/revocations at each
Shared request and fails closed with no route for unlisted or invalid relays.
`image-record`
combines threshold hybrid signers over a canonical attested image record and
`verify-image-policy` checks it against pinned update keys, a transparency-log
inclusion proof, expiry/revocation and rollback epochs (`internal/attest`);
the vendor hardware report verifier itself remains pluggable/pending. The
2-of-3 production key custody policy (06 #13),
public Rekor S7 acceptance/log deployment and hosted index publishing remain
operational decisions.

## Run

```bash
cd daemon
go test -p 8 ./...
go build -p 8 -o qm-governor ./cmd/qm-governor
go build -p 8 -o qm-daemon ./cmd/qm-daemon
# Supervised mode (Tauri starts this automatically on Linux/Windows/macOS):
./qm-governor -state-dir /tmp/quiltmesh-governor -addr 127.0.0.1:0 \
  -supervise-daemon ./qm-daemon -- -state-dir /tmp/quiltmesh-state -watch-stdin
# Or run separately (the daemon runs Local-only if no governor config exists):
./qm-governor -state-dir /tmp/quiltmesh-governor -addr 127.0.0.1:0 &
./qm-daemon -state-dir /tmp/quiltmesh-state -addr 127.0.0.1:8791 \
  -governor-config /tmp/quiltmesh-governor/governor.json
```

On Linux the supervisor uses `systemd-run --user` for cgroup v2 limits plus
Landlock/seccomp inside the service; Windows uses a Job Object + memory-limit
watchdog + AppContainer with a named-pipe daemon API; macOS uses Seatbelt +
QoS + a libproc/cgo watchdog. If a layer is unavailable it still starts with
the remaining layers
and reports the degraded layer/reason in logs, `/v1/status` and `/api/status`
(`sandbox` object).

`qm-governor` writes `governor.json` (URL + per-process API token, 0600) and
creates `native-approval.token` (0600) in its own state dir; the Tauri shell
starts it automatically before the daemon and waits for the config. Without a
watchdog config the daemon still runs Local inference only and refuses Shared
mode. Useful env vars: `QUILTMESH_GOVERNOR_STATE_DIR`,
`QUILTMESH_GOVERNOR_CONFIG`, `QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE`.

Useful P2P flags: `-sidecar /path/to/qm-transfer`, `-tracker URL`,
`-relay-url URL` (repeatable; or `QUILTMESH_RELAYS`),
`-p2p-port 41641` (stable UDP port for seeding and fetching), `-uplink-mbit 20`
(assumed uplink for the 10% upload cap) and `-downlink-mbit 20` (assumed
downlink for the separate 10% peer-fetch/HTTPS-fallback download cap).
Pipeline stage donor flags: `-stage-executor FILE` (or
`QUILTMESH_STAGE_EXECUTOR`, default `qm-stage-exec` on `PATH`) and
`-stage-onnxruntime FILE` (or `QUILTMESH_ONNXRUNTIME`, optionally pinning the
ONNX Runtime shared library loaded by the helper). Queue requester flag:
`-shared-request-queue` (or `QUILTMESH_SHARED_REQUEST_QUEUE=1`) joins the
selected donor's bounded queue before sending a whole/stage offer. Blind-token
queue priority flag: `-shared-priority-issuers FILE` (or
`QUILTMESH_PRIORITY_ISSUERS`) pins issuer public keys for donor `queue_join`
proof verification. Requester whole-model and pipeline-stage hidden-state
spot-check flag: `-shared-spot-checks` (default enabled; or
`QUILTMESH_SHARED_SPOT_CHECKS=0` to disable) schedules/replays top-k logprob
and stage hidden-state/logit audits asynchronously. Metadata-only
`GET /api/spot-checks?limit=N` returns runtime stats/results (no
prompts/token values/logprobs/tensors).

Operator route labels use
`-operator-roots FILE` (or `QUILTMESH_OPERATOR_ROOTS`) with optional `-operator-cert FILE`
`QUILTMESH_OPERATOR_CERT`) and repeatable `-operator-revocation FILE`
(`QUILTMESH_OPERATOR_REVOCATIONS`, comma-separated); `qm-tracker` accepts
`-operator-roots`/`QUILTMESH_OPERATOR_ROOTS` and
`-operator-revocation`/`QUILTMESH_OPERATOR_REVOCATIONS` to verify seeding
announces and route hints. Daemons can pin relay operator metadata with
`-relay-config FILE` (or `QUILTMESH_RELAY_CONFIG`, requires
`-operator-roots`): Shared route selection requires the relay URL to match a
configured relay whose role certificate, revocations and expiry revalidate per
request, excluding unlisted/expired/revoked relays fail-closed. Signed
catalogue transparency proofs use `-transparency-roots FILE` (or
`QUILTMESH_TRANSPARENCY_ROOTS`).

The daemon writes `<state-dir>/daemon.json` with `{url, token, pid}` (0600).
All API routes require `Authorization: Bearer <token>`, an exact loopback
`Host`, and (when present) the Tauri/dev-app origins.

Point the executor at a llama-server binary:

```bash
QUILTMESH_LLAMA_SERVER=/path/to/llama-server ./qm-daemon ...
```

For CPU development use the CPU build from S6
(`spikes/S6-lockdown/work/bin-cpu/llama-server`) or another CPU-only build.
Do not point the MVP at a GPU build with large context on the 8 GB dev card.

Build the ONNX pipeline-stage helper (requires cgo on the build host and an
ONNX Runtime shared library at runtime):

```bash
go build -p 8 -o qm-stage-exec ./cmd/qm-stage-exec
QUILTMESH_ONNXRUNTIME=/path/to/libonnxruntime.so ./qm-stage-exec ...
```

The helper speaks only the daemon's bounded stdin/stdout tensor frame protocol
and is normally spawned by `qm-daemon` for a configured stage donor. Its
graph validation runs against the request's signed stage op/weight allowlists
even when invoked directly; it does not log tensor data or runtime error
text. CPU execution is single-threaded and bounded by the stage request's
output/timeout limits. Without cgo the helper builds a fail-closed stub that
returns `runtime_unavailable`.

On Linux `qm-daemon` automatically launches `qm-stage-exec` with `-sandbox`
plus `-sandbox-ro-file`/`-sandbox-ro-dir` flags naming only the verified stage
graph/weight files, executor and ONNX Runtime library directory. The helper
applies a tighter Landlock read-only allowlist and seccomp filter (TSYNC)
before loading ONNX Runtime: no network sockets, no writable filesystem, no
child execution, no ptrace/process-memory access and no namespace/mount/
kernel-administration syscalls. The stages still run under the supervisor
daemon's cgroup/duty caps; on other platforms the child inherits the daemon
supervisor's AppContainer/Seatbelt confinement, while a separate helper-only
wrapper there remains open. If the requested Linux sandbox cannot be enforced
the helper exits fail-closed. See `spikes/results/P3d.md`.

## API (v0.1)

- `GET /api/status` — daemon version, `mode` (`local` or `shared`), device
  profile (RAM/disk refreshed live), sharing settings (`sharedMode`,
  contribution flags, caps), active downloads, persisted monthly upload usage
  (`uploadMonth`, `uploadBytes`, `uploadCapBytes`), session peer-fetch
  `downloadBytes`, `cache` stats (`cacheBytes`, `entries`, `maxBytes`,
  `maxFreePct`, disk totals), daemon-derived trust `labels` (operator
  provenance/content readability/verification), metadata-only local
  `reciprocity` summary (`peerCount`, `totalBalance`), metadata-only runtime
  `spotChecks` counts, the optional
  metadata-only `governor` snapshot (CPU/GPU
  duty buckets, leases, GPU/VRAM resource monitor fields), the latest
  metadata-only `activity` events (daemon + watchdog merged) and the optional
  metadata-only `sandbox` supervisor report (`mode`, per-layer
  `enforced|degraded|unavailable` + reasons, limits) when launched by
  `qm-governor`
- `GET /api/cache` / `DELETE /api/cache/{id}` — donor cache entries/quota/disk
  stats and explicit removal by validated entry ID (local model files are
  never reachable here)
- `GET /api/reciprocity?limit=N` — metadata-only local reciprocity ledger
  peers sorted by balance (`limit` 1–100, default 50); node id, decayed
  byte-equivalent balance, verified/served units and timestamps only, no
  prompt/answer/usage content; includes `voidedLeaseCount` for denylist
  lease-void verification
- `GET /api/spot-checks?limit=N` — metadata-only runtime spot-check stats
  (`scheduled`/`passed`/`failed`/`errors`/`dropped`/`noData`/`queued`/
  `active`) and recent results (manifest/stage/donor/lease/step counts,
  replay donor, outcome/reason, max logprob delta, attempts/duration/time),
  plus `stageStats`/`stageResults` for pipeline-stage hidden-state/logit
  checks (checked tensor count/min cosine); prompts, token values, logprob
  lists and tensors are never returned or persisted (`limit` 1–100, default
  50)
- `POST /api/shared/chat` — Shared-mode-only requester API (409 in Local
  mode); strict JSON with manifest/templateHash/promptTokens/limits/sampling
  and either relay-only `routes` hints or configured-tracker discovery when
  `routes` is omitted (optional route `sessionId`; a
  request `sessionId` must match a route's session when both are set, and a
  request deadline bounds the whole relay handshake/execution). Validates
  request/offer fields and selects a warm route via `warmroute.Build`
  (excluding locally denied donors), opens `sharednet` peer with a fresh
  conversation key, runs `sharednode.RequestWhole` with over-wire signed
  receipt exchange, and applies inbound credit via `Ledger.ApplyAsRequester`;
  returns output tokens + metadata-only receipt result plus daemon-derived
  route `labels` (verified operator role/privacy class when pinned roots and
  possession succeed, otherwise ordinary-donor), never prompt/reply content
  in logs/storage
- `POST /api/models/{id}/shared-chat` — Shared-mode-only text requester
  endpoint for the app (409 in Local mode): strict JSON messages plus optional
  limits/sampling, `enableThinking` and relay-only `routes` hints. Fetches/
  verifies signed manifest tokenizer assets, renders the pinned chat template
  locally with a bounded data-only Jinja subset (Qwen3/ChatML coverage;
  unsupported constructs fail closed), tokenizes locally and detokenizes the
  returned output tokens locally. Whole-model manifests call `RequestShared`
  with the manifest tokenizer `template_hash`; manifests with a validated
  optional `pipeline` descriptor run the sequential pipeline-stage requester
  instead (i64 token-ID input tensor -> distinct relay-only stage donors ->
  integer token-ID or float logits final output tensor -> requester-side
  deterministic greedy/temperature/top-k/top-p/seed sampling -> local
  detokenize), with per-stage receipts/credit and multi-stage metadata;
  optional `decodeSteps` (1–8) drives stateful multi-step pipeline decode
  using descriptor `states`. Both paths return reply text plus
  metadata-only receipt/stage fields and daemon-derived route labels, never
  logging/persisting prompt/reply/token content. Catalog entries with signed
  tokenizer assets report `sharedReady: true`
- `POST /api/reciprocity/receipts` — accept a dual-signed metadata-only
  receipt (`{"receipt":"<base64 CBOR>"}` or raw `application/cbor`) and apply
  it to the local ledger; duplicate/voided/over-cap receipts return 409,
  invalid/foreign-node/tampered receipts return 400 without echoing content.
  Receipt proposals/countersignatures are exchanged over encrypted Shared
  sessions (`sharedproto.TypeReceipt`); daemon requester applies inbound credit
  with the ephemeral conversation key (`Ledger.ApplyAsRequester`)
- `GET /api/denylist` / `POST /api/denylist` /
  `POST /api/denylist/bundle` — optional pinned-auditor
  denylist (`-auditor-keys FILE`, optional `-denylist-state FILE`): list
  verified metadata entries and ingest a signed CBOR record or canonical
  publication bundle (base64 JSON or raw `application/cbor`); bundle import is
  atomic/idempotent for identical entries; valid records persist at 0600 and
  void lease ids in the local reciprocity ledger so later receipts fail closed
- `GET /api/reciprocity/portable` / `POST /api/reciprocity/portable/redeem`
  — metadata-only view of the donor's earned `ReceiptWallet` (receipt count,
  IDs, units by kind, persistence/issuer-configured flags, last redemption
  summary) and redemption of up to 64 receipts per bundle through the
  optional HTTPS-only `-portable-issuer URL`; no raw signatures, prompts,
  answers, tokens or tensors are returned; `/api/status.portable` carries the
  same metadata
- `GET /api/update[?channel=stable]`, `POST /api/update/observe`,
  `POST /api/update/install` — optional threshold-update verification state
  (enabled by `-update-state FILE -update-keys FILE` or
  `QUILTMESH_UPDATE_STATE`/`QUILTMESH_UPDATE_KEYS`); accepts strict release
  DSSE envelopes, persists observe/install metadata and never executes an
  installer or touches the governor envelope
- `GET /api/activity?limit=N` — metadata-only local + watchdog activity log,
  newest first (`limit` 1–200, default 50); entries carry time, fixed
  kind/outcome/reason tokens, manifest digest, counts/duration only, never
  prompt/answer content; watchdog events cover envelope updates, guard
  transitions and monitor kills (no PIDs)
- `GET /api/catalog` — model views with size/fit/download state/job
- `GET /api/models/{id}`
- `POST /api/models/{id}/download` — start/resume verified download
- `POST /api/models/{id}/pause`
- `POST /api/models/{id}/cancel`
- `DELETE /api/models/{id}` — remove local model files
- `GET /api/downloads` — jobs + local library
- `GET /api/settings` / `PUT /api/settings` — legacy donation-settings view.
  `PUT` is **lower-only UI**: it can lower caps (including independent
  `uploadCapPct`/`downCapPct`), disable resources, leave Shared mode or toggle
  the local pause overlay; enabling Shared mode/seeding/CPU/GPU or raising caps
  returns 403 (native approval required) and persists nothing.
  `sharedMode:false` clears contribution flags.
- `GET /api/governor` / `PUT /api/governor` — authoritative governor envelope
  (see `11-resource-governor-design.md`). In production this is forwarded to
  the separate `qm-governor` watchdog over authenticated loopback IPC; `PUT`
  is lower-only UI (403 `ErrNativeApprovalRequired` for raises/enables/
  weakening guards) and fails closed with 503 if the watchdog is unavailable.
- `PUT /api/governor/native` — native-approval path for raising caps/enabling
  Shared work. Requires the local API bearer token plus a separate
  `X-QM-Native-Approval` token from the governor-owned 0600 native token file
  (`QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE` or
  `<governor-state-dir>/native-approval.token`; `qm-governor` creates it).
  Header is not exposed via CORS. The daemon forwards the header to the
  watchdog, which verifies it; the daemon never stores the native token. The
  Tauri shell reads this token, shows an OS-native confirmation dialog and
  calls this endpoint only after approval (`approve_governor_envelope`
  command); app enabling/raise transitions go through that native path.
- `PUT /api/idle` — supervisor reports the user's idle time
  `{"idleSeconds": N}`; valid for 90 s. `GET /api/status` includes
  `idle: {known, seconds, source, idle}` (source: report, os, assumed,
  unknown)
- `PUT /api/power` — supervisor reports the power source
  `{"onBattery": true|false}`; valid for 90 s. `GET /api/status` includes
  `power: {known, onBattery, source}` (source: report, os, unknown;
  unknown counts as on battery)
- `POST /api/models/{id}/chat` — SSE stream: first `{"labels":...}` daemon-
  derived route labels, then `{"delta":"..."}` events, `[DONE]`, or
  `{"error":"..."}`
