# Quiltmesh daemon

Go daemon behind the Tauri UI.

## What works

- Loads real, validated built-in manifests from pinned Hugging Face URLs:
  the original preview models (Qwen3 0.6B Q8_0, Qwen3 8B Q4_K_M and
  nomic-embed-text v1.5 Q4_K_M) and the maintainer-approved starter
  lineup (Qwen3.5 9B Q4_K_M, Muse Glimmer 1.5 30B QAT Q4_K, Gemma 4 26B A4B
  QAT Q4_0, GLM-4.7-Flash Q4_K_M, Nemotron 3 Nano Omni 30B A3B Q4_K_M,
  Qwen4 35B A3B Q4_K_M, Kimi Linear 48B A3B Q4_K_M, Inkling 2 Mini IQ4_NL
  and Nemotron 3.5 Super VL 120B A12B Q4_0). gpt-oss 120B and Mistral Small 4
  are retired: they are listed only where their files are already on disk.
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
  (`LLAMA_API_KEY`), never argv. **The GPU is used by default**
  (`-local-gpu auto`): as many layers as fit, with a retry on the CPU if that
  fails; `-local-gpu off` keeps to the CPU. `-gpu` is a strict developer mode
  that needs the whole model on the GPU. Context is capped at 4096.
  Automatic mode leaves 2 GB of graphics memory free when a model loads and
  keeps the embedding model on the CPU. A Local model is unloaded after 10
  minutes without a request.
  A Local reply has up to 2048 tokens, at most 1024 of them for the model's
  thoughts. A conversation that would not leave room for the reply is sent
  without its oldest messages, and the app says so. Replies use the sampling
  settings the model's maker advises (`sampling` in the catalog entry); a model
  without them gets temperature 0.3.
- Pipeline-stage donor boundary (`cmd/qm-stage-exec`, `internal/stageexec`,
  `internal/onnx`): validates a signed ONNX stage graph's ops, subgraph/
  function/training/sparse/embedded-data policy and external-weight
  references, then runs one tensor through CPU ONNX Runtime in a separate
  process over a bounded stdin/stdout frame. `qm-daemon -shared-donor-config`
  with a `stage` field serves that signed stage slice under governor
  admission/duty/leases; stderr is discarded, errors are fixed metadata codes
  and tensor buffers are not logged/persisted.
- Chain donor layer ranges (`docs/design/slice-downloads.md`): the donor
  config fields `layer_start` and `layer_end` (`mode: "chain"` only; layers
  from `layer_start` up to but not including `layer_end`, never the whole
  model) name the layers a donor holds, and offers outside them are refused.
  Without the full model, a Linux or Windows donor of a single-file GGUF model
  downloads only the tiles the range needs into `slices/` in the state
  directory and verifies them before joining the relay. `-skippy-gpu-runtime`
  names the Vulkan runtime bundle for GPU assignments while
  `-skippy-runtime` is the CPU bundle. Slices count against the Shared
  mode disk limit, keep the disk's free-space floor, and are never listed,
  used for Local chat or seeded. A slice is deleted once the full model is
  downloaded, and fetched again if that model is deleted; slices of other
  manifests are deleted when the donor is set up.
- A chain stage that fails to load because of the graphics driver is loaded
  once more. If that fails too, an automatic donor goes on with the CPU until
  the graphics card is turned off and on in the app or the daemon restarts.
  After three other failed loads in a row it leaves for 10 minutes. Offers
  whose stages do not cover the model exactly are refused.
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
  upload limit is `uploadCapPct` (0–100) of the measured upload speed, or the
  envelope's Kbit/s override. Slices fetched for Shared mode are paced by a
  250 ms-burst limiter at `downCapPct` of the measured download speed; the
  user's own downloads, from peers or over HTTPS, have no limit (06 #64).
  Uploaded bytes are reported by the sidecar, persisted per UTC
  calendar month, and seeding stops at the user's monthly limit, 50 GiB by default (it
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
  `https://requests.quiltmesh.com` behind a TLS reverse proxy with a private admin token.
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
  locally) to daemons. The packaged desktop shell passes both public
  trackers; Local mode does not contact them. Announces are Ed25519-signed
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

## Known limits

- **Unsigned built-ins:** the built-in preview and starter manifests are
  not signed or transparency-logged yet and are labelled as such in the
  UI. Signed catalogues can require inclusion proofs
  (`-transparency-roots`), but there are no production signing keys or
  public log yet, so proofs are not required by default.
- **Duplicate tile work:** multi-piece tiles split pieces between peers
  and HTTPS range workers; single-piece tiles and fallback paths can
  still fetch the same tile from both. Piece-level scheduling everywhere
  and real uplink measurement are follow-ups.
- **Sandbox coverage:** the OS supervisor (`qm-governor -supervise-daemon`)
  confines the daemon on Linux (cgroup v2, Landlock, seccomp), Windows
  (Job Object, AppContainer, named-pipe API) and macOS (Seatbelt,
  background QoS, watchdog). Local inference runs through an uncapped but
  sandboxed `local-executor-helper`; Shared work stays inside the capped
  scope and never uses the helper. Degraded layers are reported in logs,
  `/v1/status`, `/api/status` and the app. Manual cross-OS checks of the
  native approval dialog are pending.
- **Shared mode is live in development:** warm-route selection, the
  requester API, donor execution, receipts, the denylist, blind priority
  tokens, portable receipt redemption, chain routing, warm stages and the
  tracker waiting line are tested on loopback and in the lab and were
  exercised in the live development rollout, including a requester on a
  separate network and ordinary/maintainer chain stages. Public builds keep
  Shared inference off. A cross-host Qwen3 8B chain has since run through the
  daemon's Shared chat path with two remote GPUs, automatic slices and draft
  guessing on by default. Public issuer deployment, multi-instance issuer
  state, wider home-network packet captures, GPU ONNX pipelines at real model
  scale, MoE expert routing and the private-network runtime remain open.
- **Operations:** hosted signed project-index deployment, production key
  custody, update installer keys and the final request-board moderation
  policy remain pending. The preview request board and admin console run
  at `https://requests.quiltmesh.com`.
- **One model at a time:** switching models restarts `llama-server`. For
  split models the first verified file is passed as the model path;
  split-shard discovery is not covered by an end-to-end test.
- **Relays:** off unless set with `-relay-url` or `QUILTMESH_RELAYS`; the
  desktop app sets `https://iroh.quiltmesh.com`. The relay introduces two
  peers and tells each its public address. The sidecar gets 10 s to find a
  direct path and refuses bulk transfer over a relay. A second relay on an
  independent provider is still open.
- **Sidecar restarts:** if the sidecar exits, the daemon clears stale
  seed handles and re-seeds opted-in models after a capped backoff
  (1 s doubling to 32 s); pending peer fetches fail over to HTTPS.

## Governor integration (`internal/governor` + daemon paths)

`internal/governor` implements the Phase 2 primitives from
`11-resource-governor-design.md` and they are wired into the current
Shared-mode paths through the separate `qm-governor` watchdog process
(`internal/governor/watchdog`) and Linux OS supervisor
(`internal/governor/supervisor`):

- `Envelope`: versioned Shared-mode policy (defaults Local/off, donation
  share `sharePct` 0, which donates nothing (06 #60), 50 GiB monthly cap, 2 s leases, idle/battery/metered/foreground guards on),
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
  `local-executor` unavailable with reasons. Without Landlock or seccomp the
  daemon still runs Local, but refuses to host for others, and a Skippy stage
  does not start. An older kernel that limits files but not TCP ports passes.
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
  Local `infer.Manager` uses it and `ChatShared` stays direct/capped. The
  stage broker launches Skippy chain stages in a restricted token with the
  daemon package SID and zero capabilities, granting Users and the package
  SID only the stage paths and fixing the Windows 10 object-namespace and
  process DACLs Skippy needs for path canonicalization and socket duplication.
  Reports show `job=enforced`, `isolation=enforced`, `local-executor=enforced`, or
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
  state. Separate upload/download caps (`upPct`/`downPct` or Kbit/s
  overrides) are percentages of the speed that `internal/linkspeed` measures.
  The upload cap is pushed to the sidecar `set_rate` on updates and after each
  measurement, and restored after a sidecar restart; the sidecar throttles
  seed uploads with a shared token bucket. The download cap paces slices only. Existing monthly upload byte accounting remains authoritative.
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
alongside P3/P6/P7; P4/P5 cross-host checks passed in their spikes, their CI
wiring and the P9 private-network canary remain pending.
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

### Project signed catalogue

The project catalogue is one DSSE file (`application/vnd.quiltmesh.catalogue+json; v=0`)
signed by a pinned catalogue key (hybrid Ed25519 + ML-DSA-65, separate from the
update key). Its payload carries the same entries as the built-in list, plus
`v`, `serial`, `date`, `minVersion` and `entries`; it never expires and a
changed model must use a new id. `qm-sign catalogue -key KEY -in catalogue.json
-out catalogue.dsse.json` signs one by hand. The daemon verifies size (8 MB
limit), purpose label, signature, pinned key, canonical payload, serial not
older than the newest seen, minimum app version, entry checks and same-id
manifest consistency; entries missing from a newer list are kept with the
retired mark. A verified file saved as `<state-dir>/catalog.json` is chosen at
the next start when its serial is higher than the built-in serial, falling back
to the built-in list when missing or damaged. `POST /api/catalog/refresh`
fetches and verifies the file from the project mirror over HTTPS (no body,
cookies or model information sent) for the next start; the app asks for it
alongside the update check. Pinned catalogue keys are empty until release
keys are built in, so this changes nothing for people yet.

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
queue. It runs behind an HTTPS reverse proxy in deployment; the default
listener is loopback. The optional admin token file must be mode 0600;
without it the maintainer PATCH/reports routes return 404.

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

Key generation, manifest and catalogue signing, role certificates,
transparency-log proofs, release and denylist bundles: see
[docs/qm-sign.md](docs/qm-sign.md). `qm-sign -h` lists the commands.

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
`-p2p-port 41641` (stable UDP port for seeding and fetching), and
`-uplink-mbit`/`-downlink-mbit` (the connection's speeds, if they should not
be measured; without either, 20 Mbit/s is assumed until the first measurement).
Pipeline stage donor flags: `-stage-executor FILE` (or
`QUILTMESH_STAGE_EXECUTOR`, default `qm-stage-exec` on `PATH`) and
`-stage-onnxruntime FILE` (or `QUILTMESH_ONNXRUNTIME`, optionally pinning the
ONNX Runtime shared library loaded by the helper, 1.31 or newer). Queue
requester flag:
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
`-operator-roots FILE` (or `QUILTMESH_OPERATOR_ROOTS`; the daemon defaults to
the project's built-in public keys) with optional `-operator-cert FILE`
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

The ONNX tests look for an installed library and fail if it is older than 1.31;
`QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so` names another one.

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

## Terminal commands (`qm`)

`qm` shows and controls the local Quiltmesh daemon from a terminal on Linux,
Windows and macOS. It is a thin client for the loopback daemon API; it never
creates a second model path, writes chat transcripts, or bypasses the
governor's native approval rule. Build it with `go build ./cmd/qm`; releases do
not include it yet. Design and open decisions: [headless-cli](../docs/design/headless-cli.md).

```sh
qm status | capacity | doctor | version
qm models [list | search TEXT | show ID]
qm downloads
qm chat MODEL [TEXT] [--local|--shared] [--system TEXT] [--max-tokens N] [--temperature X] [--no-stream]
qm embed MODEL [TEXT] [--local|--shared] [--truncate]
qm requests list|show ID|submit|vote ID|report ID
qm share status|on [--share N ...]|off
qm settings show|set [--share N --seeding on|off --cache on|off --cpu on|off --gpu on|off ...]
qm cache list|remove ID
qm ops node status|health, ops capacity, ops trust verify, ops config validate
```

- It finds the daemon through `daemon.json` in `--state-dir`,
  `$QUILTMESH_STATE_DIR` or the default state directory. The file must be
  private to you and name a loopback address. The token is never printed.
- `chat` and `embed` read the prompt/text from arguments or stdin, keep it in
  memory only, and stream chat deltas to stdout (progress such as waiting for
  donors or connecting goes to stderr). Ctrl-C cancels the request. With
  `--json`, streaming chat writes newline-delimited versioned events
  (`{"v":1,"event":"delta","text":"..."}`, ending in `done`); other commands
  print `{"v":1,"command":"...","data":{...}}`. `v` changes when a field is
  removed or changes its meaning.
- `requests submit`, `vote` and `report` send metadata only with a fresh
  random anonymous rate bucket; prompts, replies, weights and accounts are
  never sent. `share on` shows the exact resulting governor envelope, needs
  an interactive terminal confirmation, and sends the governor-owned native
  approval token from `QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE` or the governor
  state directory; without a TTY it exits `4` and changes nothing.
  `share off` and `settings set` (lowering/disabling only) need no approval.
- `qm ops` commands require an explicit owner-only (0600) operator config via
  `--config FILE` or `QUILTMESH_OPS_CONFIG`. They are read-only checks:
  `node status` reads the local daemon's `/api/status` and capacity,
  `node health` checks configured public HTTPS health URLs and local systemd
  units, `capacity` reads the tracker's aggregate `/v0/capacity`, `trust
  verify` checks operator roots, role certificates, revocations, relay config,
  update roots and transparency roots with the existing verifiers, and
  `config validate` validates the config and referenced files without network
  calls. No donor IDs, secrets or prompt/answer data are printed and no
  inference workload is started. Config schema:

  ```json
  {
    "v": 0,
    "trackerUrl": "https://tracker.example",
    "healthUrls": ["https://tracker.example/health"],
    "services": ["qm-daemon.service", "qm-governor.service"],
    "trust": {
      "operatorRoots": "/etc/quiltmesh/operator-roots.json",
      "roleCertificate": "/etc/quiltmesh/role-cert.json",
      "revocations": ["/etc/quiltmesh/revocations.json"],
      "relayConfig": "/etc/quiltmesh/relay-config.json",
      "updateRoots": "/etc/quiltmesh/update-roots.json",
      "transparencyRoots": "/etc/quiltmesh/transparency-roots.json"
    }
  }
  ```
- Exit codes: `0` ok, `1` failed (`doctor`/ops checks found a problem),
  `2` wrong usage or config, `3` the daemon is not running or not answering,
  `4` approval required/denied, `5` no route or capacity.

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
  limits/sampling, `enableThinking` and relay-only `routes` hints. Models on the
  Shared mode list run as a [stage chain](../docs/design/skippy-chain.md), with
  `-shared-inference` only, and can stream (`stream: true`); without `sampling`
  they use the settings the catalog entry advises and a new random seed. Fetches/
  verifies signed manifest tokenizer assets, renders the pinned chat template
  locally with a bounded data-only Jinja subset (the catalog's chat models;
  unsupported constructs fail closed), tokenizes locally and detokenizes the
  returned output tokens locally. Whole-model manifests call `RequestShared`
  with the manifest tokenizer `template_hash`; manifests with a validated
  optional `pipeline` descriptor run the sequential pipeline-stage requester
  instead (i64 token-ID input tensor -> distinct relay-only stage donors ->
  integer token-ID or float logits final output tensor -> requester-side
  deterministic greedy/temperature/top-k/top-p/seed sampling -> local
  detokenize), with per-stage receipts/credit and multi-stage metadata;
  optional `decodeSteps` (1–8) drives stateful multi-step pipeline decode
  using descriptor `states`. These two paths take the most likely token when
  `sampling` is left out. A model's reasoning is returned apart from its
  answer, as `thinking` beside `reply` and as `{"thinking":"..."}` events in a
  stream. Every path returns reply text plus
  metadata-only receipt/stage fields and daemon-derived route labels, never
  logging/persisting prompt/reply/token content. Catalog entries with signed
  tokenizer assets report `sharedReady: true`
- `POST /api/models/{id}/shared-prepare` — `{"chat":"<name>"}`, sent when a
  message is started, with none of its text. The daemon holds a ready chain for
  up to a minute for the next `shared-chat` to use
  ([design](../docs/design/connect-while-typing.md)). Answers 204 without
  waiting for the chain; 404 for a model with nothing to prepare, 409 in Local
  mode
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
- `POST /api/link-speed` — measures the connection in the background, using at
  most 200 MB. `/api/status` has the state and the result in `linkSpeed`.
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
