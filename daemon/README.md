# Quiltmesh daemon (Phase 0 MVP)

Go daemon behind the Tauri UI.

## What works in this MVP

- Loads two real, validated preview manifests (Qwen3 0.6B Q8_0 and Qwen3 8B
  Q4_K_M) embedded from the documented pinned Hugging Face URLs.
- Downloads files **only from `huggingface.co` / `*.hf.co`**, following
  allowlisted HTTPS redirects (HEAD resolve, then up to 4 parallel range
  workers). Single-file and multi-file manifests are supported: each file is
  downloaded/resumed independently and verified against its own SHA-256;
  complete files are skipped on resume.
- Verifies every tile with BLAKE3 before writing it into the sparse model
  file(s), syncs the file before journalling a completed tile (`<file>.have`),
  resumes from the journal, and finally verifies the whole-file SHA-256.
- Strict GGUF validation from the S8 rules is run before an executor starts
  (`internal/gguf`).
- Manages a local `llama-server` on a private Unix socket inside a 0700
  directory with a per-session API key passed in the environment
  (`LLAMA_API_KEY`), never argv. **CPU-only (`-ngl 0`) is the default** in
  the MVP for safe development on the 8 GB GTX 1080; pass `-gpu` to allow
  GPU offload, with context capped at 4096.
- Streams OpenAI-compatible chat completions from llama-server over SSE to
  the UI. Prompts are never logged. Privacy hygiene: `llama-server` runs
  with `--log-disable`, runtime stdout/stderr is discarded after startup,
  executor error bodies are not echoed, sensitive log/prompt-dump args are
  rejected, and Linux/macOS disables core dumps (`RLIMIT_CORE=0`) for the
  daemon and its children; canary tests check the chat API/executor paths.
- Persistent local library state, Local inference / Shared mode switch and
  donation settings (`state.json` for the MVP; SQLite metadata index is the
  planned replacement). **Local inference is the default** (`sharedMode:
  false`): no donation, no sidecar/P2P fetch, no tracker query/announce, no
  mDNS, no listener or port mapping. Shared mode is an explicit opt-in after
  the UI warning; leaving it stops seeds/sidecar immediately and clears
  contribution flags. The donation API can only lower caps and cannot enable
  the future CPU/GPU/cache toggles yet.
- **P2P transfer sidecar (`sidecar/`, `qm-transfer`):** verified piece
  fetching and seeding over iroh QUIC (ALPN `quiltmesh/0`, BBRv3, direct IP
  paths; optional relay URLs for hole punching/connection setup with bulk
  bytes still refused over relays), JSON-lines IPC, LAN mDNS discovery
  (`_quiltmesh._tcp.local.`) and tracker announces.
- **Peer+HTTPS parallel scheduler (Shared mode only):** when Shared mode is
  on and peers are discovered (tracker, else LAN), the sidecar fetches
  missing tiles concurrently with the HTTPS range workers. HTTPS workers skip tiles already completed by peers; when
  HTTPS finishes remaining tiles the peer job is cancelled, so a slow or
  missing peer never delays a download. HTTPS sources resolve lazily; peers
  can finish a download even if the HTTPS source is refused or fails, and
  both sources are tried before a download is marked failed. Pause cancels
  both; resume uses the completed-tile journal.
- **Opt-in seeding (Shared mode only):** with Shared mode and **Share models
  I downloaded** enabled, the daemon starts seeding only local library files
  already chosen by the user. The
  upload cap is `uploadCapPct` × `-uplink-mbit` (conservative default
  20 Mbit/s assumption -> 2 Mbit/s at 10%; real uplink measurement is
  pending). Uploaded bytes are reported by the sidecar, persisted per UTC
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
  HTTPS source allowlist. Seeding only runs for manifests whose license has
  `redistribute: true` (both preview and signed entries).
- **Model requests proxy + page:** `qm-daemon` proxies public
  `GET/POST /api/requests`, `GET /api/requests/{id}`,
  `POST /api/requests/{id}/vote` and `POST /api/requests/{id}/report` to the
  configured `qm-requests` base URL (`-requests-url` or
  `QUILTMESH_REQUESTS_URL`, default `http://127.0.0.1:8788`; empty disables
  with 503). Admin routes are never proxied and the local bearer token is not
  forwarded. The app **Model requests** page uses this proxy with a
  metadata-only form, advisory voting, private report form and in-memory
  anonymous bucket. Hosted deployment is still pending.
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
- **Tracker:** `qm-tracker` implements `POST /v0/announce` per SPEC §6 plus
  `GET /v0/peers?man=...` for lookups; run it with
  `go run ./cmd/qm-tracker -addr 127.0.0.1:8787` and pass
  `-tracker http://127.0.0.1:8787` to daemons. Announces are Ed25519-signed
  with the daemon's persistent node key (`<state-dir>/node.key`, 0600) and
  include a timestamp (15-minute skew window); the tracker rejects unsigned,
  tampered, wrong-key or stale announces. It also rate-limits each signed node
  (10 burst, 12/min sustained) and caps stored peers/manifests (1024 per
  manifest, 10000 manifests), returning HTTP 429 when exceeded. Operational
  probes are `GET /healthz` and `GET /v0/stats` (counts/limits only, no peers
  or addresses).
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

- Built-in preview catalogue is **not signed/transparency-logged yet**
  (S7/S4 pending) and is labelled as preview data in the UI.
- Sidecar fetches missing tiles in parallel with HTTPS (some duplicate
  fetching can occur at the tile level); piece-level scheduling and
  measurement of real uplink capacity are follow-ups.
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
  Capped cgroup wiring for the future shared donor executor, manual cross-OS
  dialog validation and Shared inference protocol/API remain pending. The
  separate
  `qm-governor` watchdog owns the persisted envelope/
  lease authority and native token; `internal/governor` is wired into seeding
  leases/guards, the `ChatShared` donor executor path, daemon mirror/status
  API and Tauri native approval dialog.
  Rate limiting is the sidecar upload token bucket plus governor
  lease/preemption, and a restarted sidecar gets its last upload rate re-sent
  before it can seed again.
- The Local inference / Shared mode master switch is implemented for the
  daemon's current P2P/seeding boundary (default Local inference disables
  sidecar/P2P fetch, seeding, tracker and mDNS; Shared mode is explicit).
  Shared mode warm-route inference, hosted request-board deployment and
  maintainer console (the metadata-only API/CLI and app Model requests page
  are implemented), private network mode and the full Phase 2
  governor/privacy acceptance tests (08) are not implemented yet (Phase 2–3
  design, 06 #33–#37).
- v1 pairwise receipt and local reciprocity ledger primitives exist in
  `internal/reciprocity` (deterministic CBOR receipts with dual Ed25519
  signatures/ids, strict decode, metadata-only local ledger with decay/caps/
  bounded dedupe; see `12-identity-reciprocity-credits.md` §10), but are not
  yet wired into seeding/inference protocol flows, daemon API or UI. Portable
  receipts/issuers and blind priority tokens remain Phase 3/4 unimplemented.
- If the sidecar crashes or exits unexpectedly, the daemon clears its stale
  seed handles and re-seeds opted-in local models after a capped backoff
  (1s doubling to 32s; reset on a successful seed). Pending peer fetches
  fail over to HTTPS.
- Built-in preview catalogue manifests are still labelled preview data.
  Signed catalogue loading verifies hybrid signatures and signed tiler
  lists, but no production signing keys exist yet (06 #13 custody decision)
  and the Rekor inclusion proof requirement (S7, public permanent entries
  need maintainer approval) is not wired yet.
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
  `/v1/quantum`, `/v1/preempt`, `/v1/debit`, `/v1/leases`, `/v1/status`).
  `governor.json` (0600) carries only the loopback URL and a per-process API
  bearer token, never the native token. UI updates are lower-only; native
  updates require the `X-QM-Native-Approval` header. Stale guard reports fail
  closed (`guards_stale`), guard denial/leaving Shared mode revokes all leases
  immediately, leases expire strictly, and restarting or killing the watchdog
  invalidates all leases. The watchdog itself evaluates admission (memory/KV/
  policy), duty-bucket budget/debit and per-quantum preemption checks; IPC
  failure fails closed (`DenyGovernorUnavailable`/`ErrGovernorUnavailable`).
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
  state; upload pct maps to the envelope network cap and the sidecar limiter
  still enforces the speed rate.
- `infer.Manager.ChatShared` is the Shared donor execution path: admission
  (memory/KV/policy/lease/guards/duty) plus per-delta `CanStartQuantum`/`Debit`
  preemption with content-free errors; missing governor/guards fails closed.
  Local `Chat` intentionally ignores donation caps/leases.
- `qm-daemon` maps hardware idle/power/metered state into fail-closed
  `GuardState` and passes the transfer service as the governor reporter;
  `GET /api/status` includes a metadata-only `governor` snapshot (envelope,
  CPU/GPU duty buckets, active lease count).
- Still pending: capped cgroup wiring for the future shared donor executor
  (`ChatShared`), manual cross-OS validation of the native dialogs, GPU/VRAM/
  disk/network enforcement, disk cache eviction and UI meters.

Privacy acceptance tests cover P3/P6 prompt-free canary sweeps across a real
daemon+governor+sidecar Shared-mode process, watchdog/governor metadata
rejection/log/state scans, Shared executor logs/state/error paths, and the Rust
sidecar process; P7 telemetry absence is checked by a production-source/manifest
audit, a fresh-install daemon runtime test against a fake collector env and the
App UI test. These privacy tests are wired into the Daemon, App UI and Sidecar
workflows.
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
pending envelope.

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
  and clock-skew checks, inbound credit vs outbound visibility, and `Reset`
  that leaves local model files untouched. Tests include deterministic vector,
  tamper/validation, cap/decay/rollover and privacy canary coverage.

These are library primitives for Phase 2/3 wiring; no portable credits,
issuer, blind tokens or UI meter are implemented.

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
ready for `qm-sign`. It does not sign, and `-redistribute` stays off unless
the reviewer confirms the exact license.

```bash
go build -p 8 -o qm-tile ./cmd/qm-tile
./qm-tile -out manifest.json \
  -model-id org/model-family -family Family -variant-name Q4_K_M \
  -params 7000000000 -context-max 32768 \
  -license-spdx Apache-2.0 -redistribute \
  -source https://huggingface.co/org/repo/resolve/<commit>/<file>.gguf \
  model.gguf
```

### Model requests service (`qm-requests`)

The app reaches the board through the local daemon's `/api/requests` proxy
(configured via `-requests-url` / `QUILTMESH_REQUESTS_URL`, default
`http://127.0.0.1:8788`). The proxy forwards only public metadata routes and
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
./qm-sign manifest  -key tiler.key.json -in manifest.json  -out signed/manifests/model.json
./qm-sign tiler-list -key index.key.json -in tiler-list.json -out signed/tiler-list.json
./qm-sign tombstone -key tiler.key.json -in tombstone.json -out signed/tombstones/t.json
```

Inputs are raw JSON payloads; outputs are DSSE envelopes ready for
`-signed-catalog`. `keygen` writes private key files with `0600` and refuses
to overwrite; signing commands reject group/world-accessible key files. The
2-of-3 production key custody policy (06 #13) and hosted index publishing
remain operational decisions.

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
`-p2p-port 41641` (stable UDP port for seeding and fetching) and `-uplink-mbit 20` (assumed
uplink for the 10% cap).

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

## API (v0.1)

- `GET /api/status` — daemon version, `mode` (`local` or `shared`), device
  profile, sharing settings (`sharedMode`, contribution flags, caps),
  active downloads, persisted monthly upload usage (`uploadMonth`,
  `uploadBytes`, `uploadCapBytes`) and the optional metadata-only `sandbox`
  supervisor report (`mode`, per-layer `enforced|degraded|unavailable` +
  reasons, limits) when launched by `qm-governor`
- `GET /api/catalog` — model views with size/fit/download state/job
- `GET /api/models/{id}`
- `POST /api/models/{id}/download` — start/resume verified download
- `POST /api/models/{id}/pause`
- `POST /api/models/{id}/cancel`
- `DELETE /api/models/{id}` — remove local model files
- `GET /api/downloads` — jobs + local library
- `GET /api/settings` / `PUT /api/settings` — legacy donation-settings view.
  `PUT` is **lower-only UI**: it can lower caps, disable resources, leave
  Shared mode or toggle the local pause overlay; enabling Shared mode/seeding/
  CPU/GPU or raising caps returns 403 (native approval required) and persists
  nothing. `sharedMode:false` clears contribution flags.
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
- `POST /api/models/{id}/chat` — SSE stream: `{"delta":"..."}` then
  `[DONE]`, or `{"error":"..."}`
