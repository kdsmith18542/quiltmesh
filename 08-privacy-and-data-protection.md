# Privacy and Data Protection

Status: normative design and acceptance-test specification, 18 Dec 2026.
Companion to [03-security-and-governor.md](03-security-and-governor.md),
[09-shared-inference-routing.md](09-shared-inference-routing.md),
[11-resource-governor-design.md](11-resource-governor-design.md),
[12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md),
[13-relay-operator-runbook.md](13-relay-operator-runbook.md) and
[SPEC.md](SPEC.md) §9–10. Decisions: 06 #32–#42.

Key words MUST, SHOULD, MAY are used as in RFC 2119. A requirement is not
claimed shipped until its acceptance test in §11 passes. The current MVP
status is listed in §12.

## 1. Privacy goals and honest limits

1. **Local inference is private by default.** A user who never enables
   Shared mode has no donation, no listener, no peer transfer, no tracker
   announce/query, no mDNS advertisement and no router port mapping. Their
   prompts and answers do not leave their machine.
2. **Shared mode is explicit and plainly disclosed.** Users know that
   ordinary donor machines compute their requests and can read them; no
   label or copy may imply that encryption or a relay protects content from
   the computing host.
3. **Data minimisation by default.** Services and peers receive only what
   the selected mode needs: no prompt/answer content in logs, telemetry,
   crash reports or model metadata; no stable account identity.
4. **Withdrawal is immediate and local.** Leaving Shared mode stops serving,
   cancels leases and listeners, and removes port mappings. Chosen local
   files remain until the user deletes them.

Honest non-goals:

- Local inference does not protect against a compromised OS, administrator,
  debugger or hardware on the user's own machine.
- Shared mode cannot hide prompt/answer/activations from the host that
  computes them. A malicious donor can modify its client, inspect process
  or GPU memory, or log inputs. Canary audits and denylisting can detect and
  deter some scripted leakers after the fact; they do not prevent disclosure.
- Relay routing hides the requester's IP from the donor, not from the relay;
  relays and donors must be independently operated/trusted for unlinkability.
  Traffic analysis still sees timing, volume and duration.
- Private network mode depends on confidential-computing hardware, vendor
  attestation and side-channel/availability limits. It is never a silent
  fallback from Local inference, and Shared mode never silently downgrades
  to it.

## 2. Data categories and default handling

| Data | Default handling | Where it may exist |
|---|---|---|
| Prompt, answer, token IDs, hidden states, KV cache, activations | Memory only; never logged or persisted | Local inference process; Shared mode donor/requester memory; relay forwards encrypted bytes only |
| Local chat history | Memory only; cleared on app exit or conversation delete. Explicit per-conversation export is opt-in and user-initiated with a plain warning | User's chosen local file (download) only after explicit export |
| Memories (short facts for Local chats) | Off by default. Only text the user writes or approves is saved, unencrypted, 0600 in a 0700 folder; never logged, never used in Shared mode | `memory/` in the local state dir, user-visible, editable and deletable; Local inference process |
| Model files/stages | Stored locally only when user downloads/runs or explicitly opts into caching/seeding | Local model/cache directory, user-visible and deletable |
| Device/node/session keys | Secret, 0600 in 0700 state directory; per-session API keys in env, never argv | Local state dir / process env |
| Settings and donation usage | Local state, 0600/0700; upload counters per UTC month | Local state dir |
| Network metadata (IP, timing, sizes, relay ticket) | Minimised; relay/tracker/inference metadata only, no content | Relay/tracker/operator transient logs under published retention |
| Model requests/votes | Public model/upstream/license request; no public voter identity or device key | Request list / aggregate counts |
| Telemetry | Off by default; explicit opt-in; aggregate only, published schema | Collector aggregate; never prompt/answer/stable user id |
| Logs/diagnostics/crash reports | Metadata only, prompt-free; crash reporting opt-in and content-free | Local log/crash files under §6; no support bundle content |

## 3. Local inference mode boundary

Local inference is the startup and persisted default.

MUST:

- Start in Local inference on fresh install (or restore the user's chosen
  mode only after explicit consent was recorded). No Shared mode feature is
  active until the user explicitly switches and accepts the warning.
- In Local inference, run no donation or Shared mode work: no seeding, no
  peer serve/cache, no shared inference lease, no warm route, no peer fetch,
  no tracker announce or query, no mDNS advertisement/browse, no listening
  P2P socket, no router port mapping, and no sidecar swarm process. The
  model downloader uses verified HTTPS/mirror sources only.
- Enforce the boundary in the daemon/governor, not only the GUI. Remote
  peers, indexes, updates or injected GUI scripts cannot switch modes.
- On switching from Shared mode to Local inference, cancel all in-flight
  shared requests/leases, stop seeding and fetching, close listeners,
  remove mappings/advertisements and clear warm-route state before the UI
  reports Local inference. Chosen local files and normal Local downloads
  remain.
- Permit user-initiated Local inference at whatever rate/settings the user
  chooses; donation caps never throttle Local inference. The existing
  presence guard (recent GUI input) still applies to uncapped local
  execution to prevent a compromised daemon running it 24/7.
- Outbound traffic in Local inference is limited to:
  - verified HTTPS/mirror model downloads and signed update checks;
  - user-opted-in telemetry (off by default);
  - no prompt/answer content in either.
- Switching back to Local inference must be available from the tray/UI even
  when the window is closed.

Acceptance: §11 P1.

## 4. Shared mode consent and labels

MUST:

- A plain-language warning before the first switch to Shared mode explains:
  shared inference runs on other people's machines; ordinary donors can read
  prompts/answers/activations and a malicious host can inspect its machine;
  encryption protects transit and relay IP linkage, not the donor host;
  Local inference is the private alternative; contribution is separate and
  off unless enabled; leaving stops serving immediately.
- Every Shared mode conversation/answer shows its trust label (Shared mode
  whole-model / Shared mode pipeline / private network) and who can read it.
  Labels are decided by the daemon from the actual route, never by a
  remote index or UI text string.
- No silent mode switch or downgrade: Local → Shared requires the opt-in;
  private network mode never falls back to Shared mode without an explicit
  user choice; if private capacity is busy the request waits or is declined.
- The user can switch off each contribution resource (storage/cache,
  seeding, CPU, GPU) and lower caps; request-only use requires no
  contribution, while contribution may earn priority.
- The GUI shows live metadata-only activity (model digest/ID if the user
  chose it, token counts, timing, caps, peer cap status), never prompt or
  answer content.

## 5. Shared mode unlinkability and relay transport

When Shared mode claims unlinkability (not merely "relay used"), the request
path MUST satisfy all of the following:

- **Fresh session identity:** a fresh per-conversation key/node key; no
  account id, device key, stable node id or stable payment/credit credential
  in the request or receipts. Receipts are signed with the conversation key.
- **Relay-only inference transport:** request messages, prompt/activations,
  token outputs and control traffic travel through relay(s) that forward
  end-to-end encrypted traffic using per-conversation rendezvous/tickets.
  The requester MUST NOT expose its IP to the donor over a direct path in
  Shared mode while unlinkability is claimed. If no relay path is available
  the request queues or fails closed with a clear message; it MUST NOT
  silently use a direct path. This supersedes the tile-transfer direct-path
  preference for inference traffic only (bulk tile transfer remains
  direct/never-relayed). A daemon configured with `-relay-config` plus pinned
  operator roots accepts a Shared route only when its relay URL matches a
  configured relay with a currently valid relay-role certificate/revocation
  state; unlisted, expired, revoked or untrusted relay endpoints are excluded
  fail-closed before any session opens.
- **Split trust:** relay operator and donor are separate parties; the relay
  sees the requester's IP/timing/volume and encrypted bytes, not content
  (it cannot stand in for the donor, which signs its handshake key);
  the donor sees content, not the requester's IP. If they collude or are
  the same operator, unlinkability is not provided and the label/spec must
  say so.
- **Relay data handling:** relays forward end-to-end encrypted payloads and
  do not log, inspect or retain prompt/answer content. Metadata logs are
  minimal, access-controlled, short-lived and published in a retention
  policy; no request payloads are cached beyond what forwarding needs.
- **Metadata padding:** prompt and output sizes are padded to buckets and
  tokens/activations are sent in small batches on a fixed cadence as
  specified in SPEC §10.2. The cadence covers whole-model replies; donor
  chains pad sizes, start their passes on a beat and round up how many there
  are to a power of two
  ([chain-pass-spacing](docs/design/chain-pass-spacing.md)). Padding does
  not hide all timing/volume; the
  residual metadata is documented in the privacy notes and usability copy.
- **Unlinkable credits:** if credits affect priority, they are spent as
  blind tokens (Privacy Pass style) so spending reveals nothing about the
  earning identity; no fallback to a stable credential in the request.
  Until implemented, priority must not attach a stable identity to a
  conversation.
- **Sensitive-content warning:** local check flags health, money and
  secret-looking content and suggests Local inference or private network
  mode. It is best-effort, does not block sending, and must not transmit
  matched text anywhere.
- **Canary audits:** audit prompts contain unique fake secrets; disclosure
  outside the network identifies the donor, voids that lease's receipts
  and publishes the donor on the denylist channel. This is detection/deterrence
  after disclosure, not prevention. Audit requests match real requests in
  keys, relays, sizes and timing as SPEC §10.2 requires.
- **Traces/errors:** errors and diagnostics use codes, model digest, lease
  and timing — never prompt/answer content, token IDs, activations or raw
  relay payloads.

## 6. Prompt-free logging, persistence and memory hygiene

MUST:

- No prompt, answer, token ID sequence, embedding, hidden state, KV tensor
  or activation content may appear in:
  - daemon, governor, sidecar, executor or UI logs (stdout/stderr/files);
  - error messages, HTTP/API responses, tracker/relay metadata or analytics;
  - telemetry, crash reports, core dumps, swap-backed files or support
    bundles;
  - manifest/model metadata, receipts, queue state or activity logs.
- Logging is allowlisted structured metadata only: model manifest digest
  (or user-chosen display name where needed for local UI), byte/token
  counts, timings, caps, queue/receipt IDs, error codes, peer capability
  classes. Prompt text is never included in a formatted error or panic.
- `llama-server` request/access logging MUST be disabled or reduced to
  content-free metadata. The daemon/executor MUST pass no prompt content on
  argv or environment; prompts travel only in memory/streams to the local
  socket.
- Local chat sessions live in memory only and are cleared on app exit or
  conversation delete. They MUST NOT be persisted in `localStorage`,
  IndexedDB, state files, logs or crash recovery. Explicit history/export is
  per-conversation opt-in, writes only to a user-chosen location after a plain
  warning, and leaves no app-side copy.
- Memories are separate from chat history. The app MUST NOT save one without
  the user's action, and MUST NOT send any with a Shared mode chat. The model
  that suggests or picks memories runs on this device. Each message shows the
  memories sent with it. Vectors made from memories stay in RAM.
- Shared mode donor processes:
  - never write prompts/answers/activations/KV cache to disk or logs;
  - never show prompt/answer content in the donor UI;
  - keep session state out of swap and crash dumps where the OS allows;
  - disable core dumps for daemon, sidecar and executor processes where the
    OS allows (Linux `RLIMIT_CORE=0`/prctl; macOS `setrlimit`; Windows
    process mitigation/Windows Error Reporting suppression);
  - may keep a chat's KV state in memory between its replies (06 #51), for at
    most five idle minutes and about a minute to clean up. It is found again
    only with that chat's random key, so no other request can use it or notice
    it by its speed. Donors after the first get neither the key nor token IDs;
    they and the tracker can tell that a request continues an earlier one;
  - wipe session buffers/KV state on a best-effort basis when that time has
    passed, and end the stage process when Shared mode stops (zeroing allocator limitations are documented, not hidden). The
    pipeline requester carries declared hidden/KV state tensors only in
    memory, never writes them to disk/logs, and zeroes state buffers when a
    request returns; transport frames still need the separate memory-wipe
    acceptance evidence below.
- Relay processes never persist encrypted payloads beyond forwarding and
  never decrypt them; operator private-network images keep no prompts/
  answers beyond the session.
- Keys: device/node keys in 0600 files inside 0700 state dirs; per-session
  API keys passed via environment, never argv/logs; no private key in
  tracked files or error output; memory wiping best effort.
- Local state directory is 0700; state/config files 0600; no prompt content
  in `state.json`, journals or SQLite metadata.

Acceptance: §11 P2/P3/P6.

## 7. Telemetry, diagnostics and support

MUST:

- Telemetry is opt-in, off by default (including Local inference), explained
  in plain words once; no pre-ticked box; easy to disable.
- Published schema and open collector/aggregator; aggregate counters only
  (versions, error classes, model manifest digests only if not tied to a
  user, aggregate fetch timings, aggregate donation bytes).
- Never collect prompts, answers, token sequences, activations, model names
  tied to a user, IP addresses retained with events, device keys, node IDs
  or stable installation identifiers. If abuse protection needs a rate
  limit, use short-lived rotating buckets documented in the schema.
- Crash reporting is opt-in and content-free; default is local metadata
  logs only. Support bundles explicitly exclude chat state, model caches,
  keys and prompt/answer content, and a preview shows what is included.
- The user can delete local logs/telemetry state at any time.

## 8. Model requests, votes and catalogue privacy

- Model request/vote submissions contain only the proposed model name/path,
  upstream URL, license and a comment (user-entered text is public when
  submitted; the UI warns not to include personal data).
- No account or public voter identity is required. Device keys used for
  dedupe/rate limiting are never published; public views show aggregate
  counts and the request text, not who voted. Usage of a model and voting
  are not linked.
- Catalogue/tracker/index metadata contains public manifests, digests,
  model names and hashes only; no prompt history, user lists or inference
  requests. Trackers see shared model advertisements, not chats.

## 9. Private network mode requirements

MUST (in addition to SPEC §10.1):

- Verify fresh client-nonce attestation and that the measured image digest
  matches an entry in the transparency log and is signed under the update
  keys; bind the session key to the attestation; fail closed on mismatch,
  stale/rollback measurement, missing proof or expired/revoked image.
- Publish reproducible image build instructions/SBOM and the verifier;
  publish image updates through the transparency log before use.
- Image keeps no prompts/answers beyond the session: no disk writes or
  content logs; content-free crash/swap configuration inside the guest.
- Never silently fall back to Shared mode (or Surface/relay metadata outside
  the attested session) when attestation or capacity fails.
- Trust boundary honesty in UI/notes: confidential VM + GPU vendor and
  attestation chain, side-channel/availability limits, guest image code
  and operator policy; metadata (IP at relay/operator, timing) remains.

## 10. Local API, UI, sandbox and updates

These existing requirements are privacy-critical and MUST stay covered by
tests:

- Daemon API: exact loopback `Host`, exact `Origin` allowlist/refusal of
  foreign CORS preflight, 0600 bearer token, `Cache-Control: no-store`;
  `llama-server` only on private Unix socket (or Windows named pipe/Unix
  socket/loopback-with-key fallback) with per-session key in env; daemon is
  the only client and exposes only needed routes.
- GUI: strict CSP, no remote scripts, no remote fonts/analytics, render
  index/model text as plain text/sanitised markdown, no prompt content in
  URL/history/console/error overlays outside the local chat view.
- Update path: threshold-signed updates, transparency-log delay, rollback
  protection, reproducible builds; no update may enable Shared mode or read
  prompts.
- Sandboxing (S5): daemon and executor sandbox profile, least privilege,
  same-user boundary where supported; model/cache paths only as needed.
- Model files: strict GGUF validation before executor; no pickle/scripts/
  custom kernels; cached stages/models only via explicit Shared mode opt-in.

## 11. Acceptance tests (all required before claiming the mode/spec)

- **P1 Mode boundary.** Fresh Local install has no listening P2P socket, no
  tracker query/announce, no mDNS traffic/advertisement, no UPnP/NAT-PMP/PCP
  mapping and no seeding/shared job; model download traffic goes only to
  verified HTTPS/mirror/update allowlist. Switching Shared → Local cancels
  in-flight shared jobs/leases, closes listeners, removes mappings and stops
  sidecars before Local is shown. Tested via process/port/network capture
  and daemon/sidecar state.
- **P2 No local persistence.** Send a unique canary prompt in Local
  inference; after conversation delete, app exit/restart (and with crash
  recovery paths), scan state dir, `localStorage`, IndexedDB, logs, temp and
  crash dirs for the canary or answer tokens; none present. Explicit
  export (explicit user action after plain warning) writes only to the chosen
  download location and leaves no app-side copy.
- **P3 Prompt-free logging.** Push unique canary prompt/answer content
  through Local inference, Shared mode requester/donor, error paths
  (cancelled/refused/timeout/validator), relay/tracker/API and telemetry
  opt-out; scan all logs, stdout/stderr, state files, crash/core files,
  support bundles and telemetry payloads; no canary/token/activation content
  appears. Grep/code-review check of log statements is part of CI.
- **P4 Shared unlinkability transport.** Packet capture at a test donor
  sees relay address(es), not the requester's IP; forcing direct path or
  relay failure does not send the request (fail closed/queue), with clear
  user message; no stable account/node id in request/receipts; fresh keys
  per conversation; relay logs contain no canary/content and follow the
  published retention policy.
- **P5 Padding/metadata.** Test asserts prompt/output size buckets and
  fixed-cadence batching as implemented; documentation records residual
  timing/volume leakage and relay/donor trust split.
- **P6 Donor hygiene.** Donor UI/activity log, disk, logs, core/crash dirs
  and swap files (where testable) contain no prompt/answer content; core
  dumps disabled; `llama-server` request logs disabled/content-free; KV/
  session buffers cleared (best-effort test) and cache files are only
  user-opted-in stages/models. Never show content in donor notifications.
- **P7 Telemetry.** Fresh install produces no telemetry network requests;
  opt-in schema contains only allowlisted aggregate fields; no prompt/
  answer/token/device key/stable ID; opt-out stops collection; local
  deletion removes local counters.
- **P8 Requests/votes.** Public request/vote responses contain no voter
  identity/device key; submissions require no account; usage and voting are
  not linked.
- **P9 Private network mode.** Attestation mismatch, stale nonce, rollback/
  revoked image, missing log/update proof and capacity/relay failure all
  fail closed with no silent Shared fallback; session key is bound to
  attestation; guest/operator logs/crash/swap contain no content.
- **P10 Existing defenses regression.** API token/Host/Origin/preflight,
  CSP/no-remote-scripts, llama-server socket/key isolation, browser
  DNS-rebinding/loopback attack tests, S5 sandbox escape/cap tests,
  threshold-signed update/tamper tests remain in CI.

## 12. Implementation status (18 Dec 2026)

Already present in the Phase 0 MVP and covered by tests/spikes:

- daemon loopback API token/Host/Origin checks and no-store header;
- `llama-server` Unix-socket + per-session key env and daemon-only proxy;
- daemon does not log prompts/answers; no prompt persistence in the React
  chat view (session state is in memory); **New chat** aborts any in-flight
  stream and clears messages/draft memory; jsdom canary test scans
  `localStorage`/`sessionStorage`/cookies across send, clear and remount;
  daemon canary test scans state files/logs after chat; local state 0700/0600
  with keys 0600 and API token file 0600;
- **prompt-free executor hygiene:** `llama-server` runs with
  `--log-disable`, sensitive logging/prompt-dump `ExtraArgs` are rejected,
  runtime stdout/stderr is discarded after startup, executor error bodies
  are not echoed, and canary tests cover the chat API/infer paths; daemon
  disables core dumps (`RLIMIT_CORE=0`) on Linux/macOS so it and children
  inherit no-core-dump limits;
- strict GGUF validation, signed catalogue/updates design, S5/S6 spike
  protections;
- **Metadata-only request/vote backend (daemon `internal/requests` +
  `qm-requests` CLI):** C1–C5/P8 privacy coverage — JSON metadata only with
  no upload/unknown fields, bounded validated/sanitized fields, normalized
  duplicate merge, aggregate votes only with anonymous HMAC-keyed in-memory
  bucket dedupe/rate limits (raw buckets never stored/logged/returned), private
  reports behind an admin token, maintainer review gates and no
  auto-publication from votes. The app Model requests page is wired through a
  daemon `/api/requests` proxy (public routes only, no local token forwarding)
  with an in-memory anonymous session bucket and no Web Storage persistence;
  tests cover list/vote/report/create and unavailable-board handling.
  `qm-requests` also serves a self-contained same-origin maintainer console at
  `/admin` (strict CSP, static same-origin JS/CSS, plain-text rendering, admin
  token only in page memory, hidden when admin is disabled). Hosted
  project-index deployment, third-party index flow and C8 usability test remain
  pending;
- **Phase 2 governor primitives and Shared-path wiring
  (`daemon/internal/governor`, `internal/transfer`, `internal/infer`,
  `internal/api`):** versioned Shared-mode envelope with lower-only webview
  updates, duty buckets with sliding-window/burst bounds and honest overshoot/
  debt metadata, admission memory math for CPU RAM/GPU VRAM and policy bounds,
  strict short-lived leases, and fail-closed idle/power/battery/metered/
  foreground guards; leaving Shared mode revokes leases immediately. The
  transfer/sidecar seeding path now requires a governor lease, renews it on a
  500 ms tick and preempts on foreground/battery/unknown power/metered/Shared
  off/lease/quota; the executor `ChatShared` path enforces admission, per-delta
  quantum duty and preemption (Local `Chat` stays outside donation caps);
  `/api/status` exposes a metadata-only governor snapshot. The envelope is
  now persisted in the store and exposed via lower-only `/api/governor` and
  `/api/settings`; injected UI raises/enables are rejected (403, persisted
  state unchanged, hook not invoked), while a separate 0600 native token gates
  `/api/governor/native` raises/enables (header excluded from CORS). The
  Tauri shell now reads that 0600 token, shows an OS-native confirmation
  dialog, and calls the native endpoint only after approval; cancellation and
  injected web UI without the native shell fail closed. **Separate watchdog:**
  `qm-governor` owns the authoritative envelope in a governor-owned state dir
  (`envelope.json` 0600, separate from daemon state), owns the 0600 native
  approval token, and authorizes short-lived leases plus admission/duty/
  quantum checks over authenticated loopback IPC with fresh guard reports;
  stale/foreground/battery/metered/idle guard conditions or Shared-mode-off
  revoke leases immediately. `qm-daemon`
  fails closed to Local-only when the watchdog is absent at startup and fails
  closed on lease operations if it dies (`ErrGovernorUnavailable`); the Tauri
  shell spawns `qm-governor` before `qm-daemon`. Tests cover
  persistence/migration, cap/admission/lease/guard fail-closed, preemption and
  prompt-free Shared execution state, Tauri approval/cancellation/token
  permissions, app approval/cancel/injection-failure behavior, watchdog-owned
  envelope/lease/guard IPC and real-process watchdog restart/kill fail-closed
  behavior. An offline lower-only kill switch applies lower/disable/leave-
  Shared updates locally (queued 0600 in daemon state) when the watchdog is
  unreachable, syncs transfer immediately and reconciles through watchdog
  lower-only validation on restart (or fails closed leaving Shared if remote
  caps changed). **Linux OS adapter:** `qm-governor -supervise-daemon` launches
  the daemon in a transient systemd user service with cgroup v2 CPU/memory/
  task limits, `NoNewPrivileges`/`PrivateTmp`/syscall filters, then a
  `sandbox-exec` helper applies Landlock filesystem + TCP rules and the S5
  seccomp MPTCP refusal before execing the daemon. Per-layer enforcement and
  degraded reasons are reported honestly in startup logs, `/v1/status`,
  `/api/status` and the app's Share & donate warning; missing systemd-user
  cgroup delegation falls back to direct Landlock/seccomp with explicit
  degraded status. The daemon/background cgroup limits track live envelope
  CPU duty/RAM limit updates; Local-inference `llama-server` processes are
  moved into a separate uncapped transient scope cgroup
  (`QUILTMESH_LOCAL_CGROUP_PROCS`) so Local inference is not throttled by
  donation caps, while the local-executor layer is reported honestly. Tests
  cover enforced and degraded modes, secret-file/TCP denial, MPTCP refusal,
  cgroup values, local-executor isolation/move, live limit updates and a
  supervised real-daemon process. Shared executor processes remain in the
  daemon's capped scope (cgroup/Job/watchdog) and never use the uncapped Local
  executor helper/cgroup; manual cross-OS dialog validation and cross-OS/real
  network packet-capture evidence remain pending; **Windows and macOS OS adapters
  (19 Dec 2026):**
  `supervisor.Start` launches the daemon under a Windows Job Object
  (suspended start, hard CPU rate, job memory limit, completion-port
  memory-limit kill, kill-on-close, no breakaway, UI restrictions, live
  envelope updates) plus an AppContainer profile whose ACL grants only the
  state tree and daemon/executor/read-only paths; the daemon API moves to an
  AppContainer named pipe (published outside via the session
  AppContainerNamedObjects path) with a user+container DACL, and the watchdog
  serves an additional user+container ACL named pipe so the sandboxed daemon
  reaches its lease/envelope IPC. Tauri's Rust bridge exposes the pipe to the
  webview over a loopback TCP listener while the daemon keeps loopback
  Host/Origin and bearer-token checks. Local inference is launched through a
  supervisor-owned sandboxed `local-executor-helper` in an uncapped scope:
  Windows uses a separate uncapped Job Object; macOS passes one end of an
  inherited Unix socketpair fd and excludes the helper subtree from watchdog
  CPU/memory enforcement. The daemon's Local `infer.Manager` uses this
  broker; Shared execution (`ChatShared`) uses a separate direct capped
  process and never the uncapped helper. The report marks `job=enforced`,
  `isolation=enforced` and `local-executor=enforced`, or reports the failed
  layer with its reason on fallback. macOS launches under
  Seatbelt + background QoS + a libproc/cgo process-tree watchdog (CPU
  pause/SIGSTOP, memory kill, tracked-orphan sweep, live envelope updates;
  without cgo the watchdog is reported unavailable). Missing/failed layers
  carry reasons and degrade the report rather than overstating enforcement.
  Tauri supervises on Linux, Windows and macOS; Windows/macOS CI jobs run
  adapter tests, including Windows AppContainer escape probes, AppContainer
  daemon named-pipe API/watchdog IPC, platform local-executor 64 MiB-cap vs
  96 MiB-balloon runtime tests and Tauri pipe client/bridge tests;
- **P3/P6/P7 acceptance coverage (19 Dec 2026):** P7 telemetry absence is
  gated three ways: a production-source/manifest audit rejects telemetry/
  analytics SDKs, collector hosts and telemetry payload identifiers
  (`daemon/internal/privacy/p7_audit_test.go`); a real fresh-install daemon
  test sets opt-in-looking telemetry environment variables pointed at a fake
  collector, exercises status/catalog/settings/governor APIs, asserts zero
  collector hits, no telemetry state files and no stable-ID marker
  (`cmd/qm-daemon/privacy_p7_test.go`); and the React Vitest suite asserts a
  fresh install only fetches relative `/api/...` daemon paths, never invokes
  WebSocket/sendBeacon and stores only the onboarding flag, with no telemetry
  counters/IDs. P3/P6 prompt-free sweeps were extended with a real
  daemon+governor+fake-sidecar Shared-mode/Local-chat process test scanning
  all stdout/stderr, sidecar command/log files, daemon/governor state dirs and
  the executor temp dir for unique prompt/reply canaries
  (`cmd/qm-daemon/privacy_canary_test.go`); watchdog metadata/URL canary
  rejection and log/state scans (`internal/governor/watchdog/privacy_test.go`);
  Shared `ChatShared` success/refusal log/state/socket-dir sweeps
  (`internal/infer/shared_test.go`); API chat error-path canary checks; and a
  real Rust `qm-transfer` process test rejecting unknown canary fields without
  echoing them to stdout/stderr and leaving the cwd empty
  (`sidecar/tests/privacy.rs`), with sidecar parser errors now content-free.
  These tests are wired into the Daemon (`Privacy acceptance P3/P6/P7` step),
  App UI (`Frontend tests (including P3/P7 canaries)`) and Sidecar
  (`P3/P6 sidecar privacy canary`) workflows; relay/Shared inference transport
  canaries and swap/runtime-wipe tests remain pending;
- **v1 pairwise receipt and local reciprocity ledger primitives
  (`daemon/internal/reciprocity`):** metadata-only deterministic CBOR receipts
  with dual Ed25519 signatures and deterministic ids; strict decode rejects
  unknown/non-canonical fields so content cannot be smuggled in; local ledger
  stores only peer node ids, units, balances/timestamps and bounded receipt ids
  in a 0600 file (canary tests scan receipts/ledger for prompt content).
  RFC 9474 blind-token runtime (`internal/blindtoken`) and portable receipt
  bundle/issuer primitives (`internal/reciprocity`, TLS-only metadata-only
  redemption) are also implemented; advanced route/operator UI, public
  issuer deployment/multi-instance state (optional private 0600 persistence
  across restarts is implemented), full I2–I7 and the Phase 4 farming gate
  remain pending (requester tokenizer/chat-template/pipeline-stage path
  and placeholder restore are wired);
- **Local inference / Shared mode master switch (daemon/store/API + UI):**
  Local inference default (`sharedMode:false`), explicit UI opt-in warning,
  leaving Shared mode clears contribution flags and stops seeds/sidecar
  (P2P fetch, tracker query/announce, mDNS, listener, port mapping). Tests
  cover store normalization, status mode and the sidecar/P2P boundary.
- **Phase 3 protocol/session/audit/update primitive coverage (19 Dec 2026):**
  strict deterministic CBOR wire framing/message validation (`internal/cbor`,
  `internal/sharedproto`), requester/donor state machines and padding/batching
  (`internal/sharedflow`), relay-only X25519/AES-GCM session framing with
  fail-closed direct-path refusal (`internal/relaywire`), signed denylist and
  spot-check sampling/cosine comparison + bounded runtime scheduling/replay
  loop (`internal/audit`, metadata-only results, transient in-memory withheld
  replay data wiped after use, top-k logprob capture/replay, alternate-donor
  replay without double-counted credit), and threshold-signed
  update verification with 48 h delay/rollback protection (`internal/update`,
  `qm-sign release`/`verify-update`/`denylist`/`verify-denylist`). The daemon
  optionally opens a pinned-auditor denylist store (`-auditor-keys`/
  `-denylist-state`, `GET/POST /api/denylist`), reconciles persisted voids at
  startup and calls `reciprocity.Ledger.VoidLease` via `OnRevoke`;
  `POST /api/reciprocity/receipts` collects dual-signed metadata-only receipts
  and rejects duplicate/voided/foreign-node ones. Private-network attestation
  policy primitives (`internal/attest`, `qm-sign image-record`/
  `verify-image-policy`) verify fresh nonce + session-key binding against
  threshold-signed transparency-logged image records with expiry/revocation/
  rollback (a pluggable vendor `ReportVerifier` remains pending real quote
  parsers). `internal/attested` wires the runtime handshake: HTTPS
  nonce-bound attestation requests with bounded pending session keys,
  client-side policy/verifier checks, pinned attested X25519 relay key and
  `gen_*`/`stage_*` messages only inside the verified session; any
  attestation/key/relay failure returns no peer (no Shared fallback). Tests
  cover nonce/session-key mismatch, stale/future reports, untrusted/expired
  images, replay/TLS/redirect/malformed-request refusal, bounded pending
  expiry and an end-to-end attested whole/stage session over the TLS relay.
  `internal/sharednet` implements a TLS-only HTTPS opaque-frame
  relay transport with bounded in-memory mailboxes and introduces exchanged
  through the relay; `internal/sharednode` provides separate production
  requester/donor whole-model and pipeline-stage drivers over it;
  `infer.Manager.ChatSharedTokens` executes token sessions through
  llama-server detokenize → governed `ChatShared` stream → tokenize,
  `qm-daemon -shared-donor-config` wires one configured donor session with
  guard reports, watchdog lease grant/renew/revoke and `sharednode` (plus an
  optional governed `qm-stage-exec` CPU ONNX Runtime stage donor path with
  no content logging), and
  `POST /api/shared/chat` exposes the daemon requester API (Shared-mode gate,
  warmroute selection excluding denied donors, fresh conversation key,
  over-wire requester-signed/countersigned receipt exchange and inbound ledger
  credit via `ApplyAsRequester`), and `-shared-spot-checks` wires the
  metadata-only runtime spot-check scheduler/replay loop with top-k logprob
  capture and pipeline-stage hidden-state/logit replay checks (stage inputs
  and expected outputs kept only in memory, wiped after replay/close) plus
  `GET /api/spot-checks`. A real two-daemon loopback TLS acceptance
  test covers requester API, donor executor, receipt credit, denylist lease
  voiding (`voidedLeaseCount`) and prompt/reply canary sweeps, and a real
  two-donor TLS relay spot-check test verifies alternate-donor replay, no
  double-counted credit and metadata-only results/activity/state. Loopback TLS
  tests cover real network sockets, encrypted/padded frames, ciphertext
  canaries, tamper/plain-HTTP/oversize/queue-bound fail-closed behavior and the
  full governor+infer executor path. `internal/sharedrun` remains the
  in-process two-party harness (padded frames, receipts/ledger/spot-check
  wiring). These are loopback/primitive-level evidence. Cross-host P4 passed
  on 20 Dec 2026 with a real donor (`llama-server`, Qwen3 0.6B) behind the
  public relay and a header-only donor capture (`spikes/results/P4.md`,
  `infra/p4/p4_crosshost.py`). Cross-host P5 was measured on 20 Dec 2026
  (`spikes/results/P5.md`, `infra/p5/p5_crosshost.py`) and passes 7/7
  with the steady output stream: the donor's first output frame leaves as
  soon as the input arrives, and frames of one wire size follow every 50 ms
  with real tokens or filler until a power-of-two frame count, so time to
  first output, frame size and spacing reveal nothing and the frame count
  only the bucket of generation time. Still
  pending: IPv6, iroh relay/rendezvous deployment, advanced route/operator
  requester UI, real ONNX GPU-provider execution (non-CPU provider requests fail closed),
  real-model DeepSeek-class MoE scale and
  vendor/real-attestation runtime integration remain pending; the
  multi-tensor/MoE-routing-capable CPU ONNX Runtime
  helper boundary (`internal/onnx`, `internal/stageexec`, `qm-stage-exec`)
  is implemented: graphs are validated against signed op/external-data
  policies, tensor data crosses only bounded stdin/stdout frames (no argv,
  env or logs), helper stderr is discarded, errors are fixed metadata codes,
  input/output buffers are zeroed best-effort, and a real-daemon TLS relay
  test scans stdout, activity and state for a tensor canary with no
  leakage; signed metadata-only tracker warm-route
  discovery, signed tokenizer assets with local tokenize/detokenize, the
  Shared requester chat UI with in-memory placeholder restore, and
  role-certificate/possession verification on Shared route hints and seeding
  tracker announces are implemented, with withdrawal on Shared-mode
  leave/session end. Best-effort session key
  zeroization (`internal/privacy.Zero*`, relaywire `Close`) and relay
  split-trust config validation (`internal/relayconfig`, `qm-sign
  verify-relay-config`) are implemented; swap/runtime-wipe tests remain
  pending. Cache `PruneOlderThan` (`qm-cache prune`) and `-activity-retention`
  metadata-only event pruning provide local retention hygiene.
- **Local sensitive warning and explicit export (19 Dec 2026):** the app's
  local chat runs a best-effort sensitive-content check (health/financial/
  secret categories) that displays fixed category labels only, never repeats
  the matched text, never stores/transmits the draft because of the check and
  never blocks sending; Shared-mode copy explicitly suggests Local inference
  or private network mode. Export is an explicit per-conversation user action
  that shows a plain warning/confirmation, writes a Markdown file containing
  the conversation only through a browser download, leaves no app-side copy
  and keeps the in-memory chat as the only app storage. Tests cover both paths
  and Web Storage/console canaries. The local placeholder-swap helper
  (`app/src/lib/placeholder.ts`, SPEC §10.2) replaces e-mail/phone/card/IBAN/
  introduced-name items with in-memory placeholders before Shared requester
  chat requests and restores them in the displayed reply; the vault is
  memory-only and cleared on New chat, unmount or leaving Shared mode.
  Shared tokenizer assets are public hashed manifest files cached 0700/0600
  under `<state-dir>/tokenizer-cache`; donor cache population activity records
  only manifest digest and byte-size metadata (`cache` events), never
  prompts/replies or token values. Prompt/reply values are never persisted or
  logged. Native OS save-dialog
  validation and full OS crash/temp/swap memory-wipe tests remain pending.
- **P2/P8/P10 privacy acceptance coverage (19 Dec 2026):** P2 is covered by a
  real daemon process test that sends unique Local chat canaries, exits
  gracefully, restarts and hard-kills the process, then scans state/temp/
  crash/work dirs and logs with no canary surviving or reappearing, plus the
  app memory-only chat test extending its scan to IndexedDB and console
  output across clear/remount; P8 is covered by explicit requests API and app
  tests for account-free metadata submissions, aggregate-only votes, no
  voter/device/bucket/cookie identity or persistence, and no usage/vote
  linkage; P10 is covered by API token/Host/Origin/preflight/no-store/
  native-header regression tests, llama-server private-socket/per-session-key
  isolation, signature/trust-list tamper and expiry regression, and strict
  Tauri CSP/no-remote-script/unsafe-sink checks. The Daemon workflow has a
  `Privacy acceptance P2/P8/P10` step (including existing Linux sandbox
  defense tests) and the App workflow runs the P2/P8/P10 frontend tests with
  the P3/P7 canaries.
- **P1 Linux process/socket-capture regression (`cmd/qm-daemon`):** spawns the
  real daemon binary and the real `qm-governor` watchdog and filters
  `/proc/<pid>/fd` socket inodes against
  `/proc/<pid>/net/{tcp,tcp6,udp,udp6}`: fresh Local mode has no UDP sockets,
  exactly one loopback TCP listener (the local API), never starts the fake
  sidecar and makes zero tracker requests; native-token Shared approval
  (token read from the governor state dir, never the daemon state dir)
  obtains a real watchdog lease and starts the sidecar; leaving Shared via
  lower-only `/api/settings` stops the sidecar, returns to Local with
  `sharedMode:false`, network resource off and zero active leases in both
  daemon and watchdog, again with only the loopback API listener. After
  re-enabling via native approval and killing the watchdog, lease renewal
  fails closed and an offline lower-only leave-Shared through `/api/settings`
  stops the sidecar, returns to Local and queues a 0600 pending envelope for
  reconciliation without touching the dead watchdog's file. Cross-OS packet
  capture/real-network P1 evidence and real-device Windows/macOS adapter paths
  (GPU/Metal, AppContainer sidecar/llama-server execution) remain pending.

Design requirements that are not yet implemented or verified by the P-tests
above (must not be claimed as shipped):

- Governor-enforced mode boundary across OSes: primitives, daemon/sidecar/
  executor wiring, separate watchdog envelope/lease process and the Linux
  process/socket-capture P1 test are implemented and pass; the Linux cgroup v2
  + Landlock + seccomp supervisor adapter is implemented with live
  envelope-linked daemon limits, a separate uncapped Local-inference executor
  cgroup and enforced/degraded reporting; Windows Job Object CPU/memory +
  memory-limit watchdog and macOS Seatbelt/QoS/watchdog adapters are
  implemented with honest degraded layers (Windows AppContainer + named-pipe
  API/isolation and Windows/macOS Local-executor cap separation are
  implemented and verified on Windows/macOS CI), while cross-OS/real-network
  packet-capture evidence is not built yet;
- Shared mode relay-only inference deployment (iroh relay and separate-host
  traffic), GPU/real-model-MoE ONNX stage runtime, and public
  blind-token issuer deployment/multi-instance state (optional private 0600
  persistence across restarts is implemented)
  (cross-host P4 passed, `spikes/results/P4.md`; cross-host P5 passed,
  `spikes/results/P5.md`)
  (loopback TLS transport/requester/donor drivers, over-wire receipt
  exchange/ledger credit and real two-daemon prompt/reply/relay canary sweeps
  are implemented and tested; donor queue entries/positions/rate windows and
  spot-check results/API/activity metadata hold counts/ids only and never
  prompts/tensors, while replay prompt tokens and expected top-k remain only
  in transient memory and are wiped after replay/close);
- swap/runtime-wipe tests beyond the implemented daemon/API/infer/watchdog/
  governor/sidecar canaries and Unix core-dump limit;
- full OS crash/temp/swap memory-wipe tests beyond the implemented in-memory
  New chat clear, explicit download-only export and Web Storage canary;
- telemetry implementation (there is no telemetry in the MVP; the P7
  telemetry-absence source audit, fresh-install runtime test and app test are
  implemented and wired into CI);
- Model requests preview deployment is live at
  `https://requests.quiltmesh.com`; third-party index workflow remains open
  (the metadata-only request/vote backend, app page, `qm-requests /admin`
  embedded maintainer console and P8 API/UI tests are implemented);
- Public issuer deployment/multi-instance state and the remaining full I2–I7
  acceptance suite (local receipt collection API, over-wire signed receipt
  exchange in whole/stage sessions, inbound `ApplyAsRequester` credit,
  denylist lease voiding, RFC 9474 `internal/blindtoken` issue/redeem/
  queue-proof runtime and portable receipt bundle/issuer primitives with
  TLS-only redemption are implemented); permanent replay protection and
  public portable receipt issuer collection UX remain pending;
- private network mode runtime/deployment: vendor attestation quote parsers,
  attested image build/transparency publication and private-route daemon/UI
  wiring (the policy/image-record verifier, CLI primitives and
  `internal/attested` nonce/session-key/runtime handshake exist);
- remaining CI regression wiring for P4/P5/P9 as the corresponding features
  land (P1, P2, P3, P6, P7, P8 and P10 privacy tests are wired into CI).
