# Resource Governor and Duty Scheduler Design

Status: design specification, 18 Dec 2026; governor primitives implemented in
`daemon/internal/governor` and wired into the daemon/transfer/executor
Shared-mode paths (§10); separate governor watchdog process with
governor-owned envelope persistence/lease IPC and OS supervisor adapters are
implemented: Linux (cgroup v2 CPU/memory/tasks limits, Landlock
filesystem/TCP rules, seccomp MPTCP refusal), Windows (Job Object CPU/memory
limits + completion-port memory-limit watchdog + AppContainer isolation with
a named-pipe daemon API and named-pipe watchdog IPC) and macOS (Seatbelt
profile, background QoS, cgo/libproc-based process-tree CPU/memory watchdog).
Live envelope-linked limits, Local-inference executor cap separation on all
three platforms, honest per-layer degraded reporting, GPU/VRAM metering/
limit-kill through the watchdog resource monitor (NVIDIA `nvidia-smi` sampler
plus Linux AMD amdgpu sysfs aggregate fallback with injectable test
sampling), separate upload/download network caps in the
sidecar, disk cache quota/eviction (`internal/cache`) wired to the envelope
disk limits/API/UI, and the metadata-only activity logs (daemon work + watchdog
governance/resource events merged in the API) plus live CPU/GPU/RAM/disk/
network meters are implemented, along with automatic donor-slice cache
population from successful Shared executor runs and partial-slice cache
seeding; real-device/cross-vendor GPU validation and manual cross-OS
native-dialog validation remain pending. Companion to
[03-security-and-governor.md](03-security-and-governor.md),
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md),
[09-shared-inference-routing.md](09-shared-inference-routing.md) and
decisions 06 #4, #33–#34, #40.

Key words MUST, SHOULD, MAY are used as in RFC 2119. This document turns the
hard-cap policy into an implementable envelope, scheduler, admission and
metering design. Phase 2 does not ship until the gate evidence in §9 exists.

## 1. Scope

The governor is a separate watchdog process above the daemon, sidecar and
sandboxed executors (03). It enforces **Shared mode contribution only**:

- **Local inference is excluded** from donation caps and runs at the user's
  chosen rate/settings; the existing presence guard still applies to
  uncapped execution (03/08).
- Caps apply only when the user has enabled Shared mode and a specific
  resource contribution; every resource toggle defaults off and leaving
  Shared mode stops all donated work immediately (06 #33).
- Maintainer (operator) nodes are separate project-run capacity outside the
  volunteer envelope; they use the same protocol/labels. The governor
  envelope carries an explicit `operator: true` profile (set in the
  governor-owned state file at startup, immutable through UI/native updates)
  with: CPU duty ≤25% (`MaxOperatorCPUDutyPct`) so a maintainer stays a
  fallback, never the inference server; no GPU work (GPU must be disabled);
  RAM ≤25% of the machine; network up/down 0–100% with explicit overrides;
  storage/monthly settings (durable `uploadBytesMonth: 0` means no monthly
  upload cap for operators); and separate public role certificate/labels.
  Volunteer envelopes retain the hard 10%/50 GiB caps.
- **Memory is a share of the machine, not only a byte limit** (06 #45). The
  effective RAM/VRAM ceiling is the lower of the envelope byte limit and
  10% of the machine's measured total (25% RAM for maintainers). Admission,
  the advertised route memory and the OS sandbox memory limit all use it;
  an unmeasured total fails closed. A volunteer donor only runs model
  slices that fit this ceiling and never loads a whole model.

## 2. Envelope model

The governor owns a versioned envelope (state kept outside the daemon's
writable state; UI can only lower/disable, raising requires a native OS
dialog shown by the governor, 03):

```json
{
  "v": 0,
  "sharedMode": true,
  "resources": {
    "cpu":   { "enabled": false, "dutyPct": 10, "windowMs": 10000, "burstMs": 250 },
    "gpu":   { "enabled": false, "dutyPct": 10, "windowMs": 10000, "burstMs": 250,
               "vramBytes": 1073741824 },
    "ram":   { "enabled": false, "maxBytes": 2147483648 },
    "disk":  { "enabled": false, "maxBytes": 53687091200, "maxFreePct": 10 },
    "network": { "enabled": false, "upPct": 10, "downPct": 10,
                 "upKbpsOverride": null, "downKbpsOverride": null },
    "uploadBytesMonth": 53687091200
  },
  "guards": {
    "idleOnly": true,
    "idleThresholdSec": 300,
    "pauseOnBattery": true,
    "pauseOnMetered": true,
    "foregroundEvict": true
  },
  "leaseMs": 2000
}
```

Defaults derive from 06 #4; the UI can lower caps, disable a resource, or
leave Shared mode. `maxFreePct`/`maxBytes` uses the smaller disk bound.
Device-measured uplink/downlink replaces assumed values when available;
until measurement exists, the daemon uses conservative 20 Mbit/s defaults
(`-uplink-mbit`/`-downlink-mbit`). Network caps have separate upload/download
speed toggles (`upPct`/`downPct`, or lower `upKbpsOverride`/
`downKbpsOverride` absolute caps) applied by the sidecar's token-bucket rate
limiters in addition to the monthly upload counter; Local mode clears both
caps.

Effective cap (duty resources): `dutyPct` of the resource over `windowMs`,
enforced with a bounded burst no larger than `burstMs` worth of work.
Effective memory cap: bytes actually resident for the donor workload
(including model/stage weights, KV cache, activations and runtime overhead);
the scheduler MUST reject/stop work that does not fit.

## 3. Duty accounting and scheduling

### 3.1 Token bucket / sliding window

Each duty resource has a budget:

- refill rate `r = dutyPct/100` units of resource-time per wall-clock time;
- burst capacity `B = min(burstMs, windowMs * dutyPct/100, windowMs)` in
  resource-time;
- a granter debits actual measured resource-time (not requested estimate)
  at each frame/quantum boundary and refuses the next quantum while the
  bucket cannot cover it; idle time refills up to `B`.

A strict window check (`spent` in trailing `windowMs` + next quantum ≤
`windowMs*dutyPct/100 + B`) runs periodically (e.g., every 100–250 ms) to
prevent bursty accumulation from hiding overshoot. The exact bucket
implementation and burst bound are recorded in telemetry so the UI/report
states the window and overshoot honestly (06 #34), never "10% at every
instant".

### 3.2 Work quanta and preemption

- Inference work is split into **preemptible quanta**: token decode steps
  (one or a small bounded batch), prompt-prefill chunks (`n_batch`/
  `n_ubatch` bounded), and single graph-stage calls. The scheduler only
  issues the next quantum while the bucket/memory/lease/guard checks pass.
- A queued request waits in the donor's queue as a preemptible job; the
  donor's scheduler chooses among admissible jobs fairly (progress/fair
  share, then receipt/queue priority; no arbitrary starvation).
- A job is stopped at the next quantum boundary on: user foreground/input,
  battery (if guarded), metered connection (if guarded), resource disable,
  Shared mode off, lease expiry, cap exhaustion, model/stage eviction, or
  cancellation. In-flight kernels/graph calls finish their current quantum;
  the scheduler records the measured overshoot.
- **Lease:** each donor work grant runs only with a lease (2 s default)
  renewed by the governor; if the governor dies/lease lapses, the executor
  stops accepting/continuing donor work and the daemon refuses new donor
  work. Linux cgroup/Windows Job limits remain as kernel backstops; macOS
  relies on the lease + watchdog (03 S5).

### 3.3 Admission control

Before issuing `gen_accept` or `stage_accept` (09), the donor computes a
conservative peak memory requirement:

`weights + KV(batch,context,dtype) + activations(peak) + runtime overhead`.

The job is declined/queued if:

- peak memory exceeds the enabled RAM/VRAM allowance;
- requested context/batch/tokens exceed policy bounds;
- the duty bucket cannot fund the first quantum within the deadline;
- the resource toggle/Shared mode/lease/guard is off.

Parameters (context/tokens/quantum sizes) are clamped to manifest/donor
policy bounds; there is no path for a peer to raise a cap or request a
larger working set than admitted. Large models use smaller stage/expert
slices (09 §2.2) or operator boost nodes, not cap overrides.

## 4. Resource-specific enforcement

| Resource | Enforcement (primary) | Backstops / honesty |
|---|---|---|
| CPU | Linux cgroup v2 `cpu.max` quota; Windows Job Object CPU hard rate; token-bucket quanta | macOS has no unprivileged hard CPU cap: watchdog pauses/resumes the process tree at sample interval; report measured overshoot |
| GPU duty | Preemptible quanta + duty token bucket + max batch/kernel size; stop process/context between quanta | Consumer GPUs lack hard % caps; watchdog resource monitor debits measured GPU-busy time for tracked donors (NVIDIA `nvidia-smi` utilization; cumulative counters where available) and reports interval uncertainty/overshoot |
| VRAM | Admission estimate + `llama-server`/ORT flags; monitor tracked process allocation | No universal per-process hard VRAM cap on consumer GPUs: resource monitor kills tracked donor PIDs largest-first at the envelope cap (revoking leases) and fails closed if metering/attribution is unavailable; untracked/Local processes are never killed; watchdog-bound overshoot; document |
| RAM | cgroup v2 `memory.max` / Windows Job memory limit + memory-limit completion-port kill; macOS watchdog RSS limit | OOM kill/restart notice; no cap bypass; stage sizes admitted under cap |
| Disk | Cache quota/eviction on opted-in stage/model files only; 10% free/max 50 GiB | Never evict user's downloaded/local files without their action; eviction only donor-managed cache slices |
| Network | Sidecar upload/download token buckets with user speed toggles + monthly upload counter | Persist monthly bytes; stop at 50 GiB; reset on UTC month; metered guard pauses |
| Presence/guards | Supervisor reports idle/power (`PUT /api/idle`, `/api/power`); daemon/driver foreground signals; battery/metered detection | Unknown idle/power fails closed; metered best effort known OS/tools; foreground kill within watchdog bound |
| Lease/coordination | Short-lived lease renewed by governor; daemon/sidecar refuse donor work without valid lease | Governor death ⇒ fail closed; macOS lease is the only backstop |

Platform-specific sandbox findings from S5 (Linux cgroup+Landlock/seccomp+
MPTCP filter; Windows Job+AppContainer+memory watchdog+named pipe API;
macOS Seatbelt+QoS+watchdog+lease) remain requirements; see 03 and S5
results. The product supervisor now implements Linux (all layers), Windows Job Object
CPU/memory + memory-limit watchdog + AppContainer filesystem/network isolation
with a named-pipe daemon API (named-pipe watchdog IPC for the sandboxed daemon;
fallback reports `isolation` unavailable) and macOS Seatbelt+QoS+watchdog
(`watchdog` requires cgo/libproc; without it the layer is reported
unavailable). Windows/macOS run Local inference through a supervisor-owned
sandboxed `local-executor-helper` broker outside the capped scope (separate
uncapped Job on Windows; watchdog-excluded subtree reached over an inherited
socketpair fd on macOS), while Shared execution uses the capped direct path;
the layer reports `enforced` when the helper is ready or `unavailable` with a
reason. The governor reports at startup/UI when a layer is unavailable and
degrades honestly.

## 5. Metering, accounting and UI

- Governor samples measured usage (CPU time, GPU busy time, RSS/VRAM,
  cache bytes, upload/download bytes, monthly upload bytes) and emits only
  metadata to the daemon/UI: caps, current window/burst state, active jobs
  counts, state (`off`, `idle`, `paused`, `serving`), pause reason. No
  prompt/answer/model content in logs or meters (08 §6).
- The daemon's persisted monthly upload counter (`state.json`) is
  authoritative across restarts; the governor/sidecar report byte deltas
  and the cap is checked before starting/continuing work.
- CPU/GPU/disk/RAM/network meters show both cap and current usage; UI can
  only lower caps/disable resources/leave Shared mode. Raising a cap
  requires a native OS dialog owned by the governor (not the webview).
- An activity log records metadata only: job/lease IDs (rotated, not stable
  identities), model manifest digest/stage ID, token/tensor counts,
  duration, cap state, error codes. No prompts, answers, tensors or content.
  The daemon persists a bounded 0600 log with fixed validated fields only (no
  free-text field), and the watchdog persists its own bounded 0600 log of
  envelope updates, guard transitions and monitor kills; the API merges both
  at `GET /api/activity` and in `/api/status`, and the app displays the recent
  entries plus live CPU/GPU duty/VRAM/RAM/disk/network meters on Share &
  donate.
- Denial/overshoot/foreground events are visible (e.g., "hit memory limit
  and was stopped") rather than silent.

## 6. Failure and recovery

- **Governor crash/death:** sidecar/executors stop donor work at lease/
  timeout; daemon refuses new donor jobs; another process must not silently
  resume donation without the governor. Local inference remains available
  at user direction.
- **Executor crash/restart:** daemon clears stale leases/seed handles and
  re-issues work only within caps; remote requesters re-plan/recompute via
  09.
- **OOM/limit hit:** job is killed/reported (e.g., "background service hit
  memory limit and was restarted"); it does not bypass caps.
- **Sidecar crash:** existing rate restore (last rate re-sent before
  seeding) remains; no seeding before the rate is restored.
- **Clock/timer changes:** duty/window accounting uses monotonic clocks;
  wall-clock only for monthly UTC quota/month rollover and report TTLs with
  stale/rollback handling (hardware tracker tests).
- **User switches to Local inference:** immediate stop of donor jobs,
  leases, sidecar/listeners/mappings and cache advertisement; local files
  remain (08 P1).

## 7. Security properties and test plan

Target properties (gate criteria in 03/05 and privacy tests in 08):

1. No resource use by donated work beyond its window/burst envelope beyond
   declared watchdog bounds; Local inference excluded.
2. GPU/CPU/memory/disk/network caps enforced across daemon/executor bugs:
   remote peers cannot raise caps, start work without lease/opt-in, or
   request arbitrary work; malformed/oversize manifests/tensors rejected.
3. Foreground eviction stops donor work before the user notices (<5%
   foreground degradation, zero VRAM-pressure events on target devices).
4. Shared→Local mode boundary stops seeds/sidecar/listeners/mappings;
   prompt-free logging/retention tests pass (08 P1–P10 as applicable).
5. Enforcement honesty: per-OS GUI/report states kernel-enforced vs
   watchdog-bounded vs unavailable; overshoot measured/reported.

Test matrix:

- **Unit/model:** bucket refill/burst/sliding-window bounds; admission math
  for RAM/VRAM/context/batch; lease expiry/guard pause; cap-lower/disable;
  monthly quota rollover and overflow.
- **Linux:** cgroup CPU/memory (S5 harness), Landlock/seccomp/MPTCP,
  foreground pause/kill, no-cap-bypass red-team, stage sandbox.
- **Windows:** Job CPU rate/memory + completion-port kill, AppContainer
  named-pipe boundary, foreground/game detection, no-cap-bypass red-team.
- **macOS:** Seatbelt + watchdog CPU/GPU duty + memory kill (≤250 ms
  detection target; measured overshoot), lease failure, foreground kill.
- **Anthropic/agent-style abuse:** malicious peer requests oversized
  context/tensor/stage; cap-raise attempt through API/update/GUI injection;
  governor crash; sidecar crash; mode-switch race. All fail closed and are
  reported.
- **Load:** mixed Shared mode requests with queue/fairness; verify no
  starvation and caps hold under concurrency; measure throughput under
  default caps to feed 05 Phase 3 gates.

## 8. Work packages (Phase 2)

1. **Envelope/settings store + API** — persisted read-only-to-web caps,
   per-resource toggles, Shared mode gate, native-dialog raise path (extends
   the implemented Local/Shared switch; 06 #33).
2. **Governor process + lease** — separate watchdog, monotonic timers,
   supervisor idle/power reports, foreground detection, fail-closed kill,
   UI status/metadata.
3. **Linux adapter** — cgroup v2 CPU/memory/pids, Landlock/seccomp sandbox,
   MPTCP filter, optional duty bucket; test harness from S5.
4. **Windows adapter** — Job Object CPU/memory + memory-limit completion
   port, AppContainer/named pipe API, installer firewall rule for container
   SID, foreground detection.
5. **macOS adapter** — Seatbelt profile, background QoS, watchdog pause/
   kill/memory limit, lease enforcement, App Sandbox entitlements on signed
   build (S4), Metal test on real hardware.
6. **GPU/VRAM duty scheduling** — quantum boundaries, duty bucket,
   driver/OS busy-time measurement, VRAM monitor/kill, admission integration
   with executor/stage protocol (09).
7. **Network/disk/meters** — separate up/down speed toggles, monthly cap,
   disk cache eviction under quota, metadata-only UI meters/activity log.
8. **Gate evidence** — red-team/Kill gate per 03, privacy tests P1/P6/P10
   in 08, throughput/overshoot measurements feeding 05 Phase 3.

## 9. Open items

- GPU-busy measurement and preemption interfaces per OS/driver (NVIDIA/
  AMD/Intel/Metal) and what "kernel/quantum finish" overshoot is measurable;
  calibration of `burstMs`/window values from measurements.
- Whether any consumer-GPU/VRAM hard allocation mechanism becomes reliable
  enough to replace monitor+kill; until then report watchdog-bounded honesty.
- Exact idle/foreground/metered detection matrix and user override UX for
  headless donors (`-assume-idle` already exists; GUI opt-in needed).
- Queue credit calibration using the implemented blind-token verifier
  (`internal/blindtoken` + `-shared-priority-issuers`) and how receipts/spot
  checks affect priority without leaking identity
  ([12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md));
  optional private 0600 state persistence across restarts is implemented;
  public issuer deployment/multi-instance state remain open.
- Phase 2 target-device list, installer/signing interactions, and whether
  Linux cgroup delegation requirements need a degraded-mode UI path.

## 10. Implementation status (19 Dec 2026)

Implemented in `daemon/internal/governor` and wired into the daemon, sidecar,
executor, separate watchdog and the Linux/Windows/macOS OS supervisor adapters:

- **Envelope and update policy:** versioned `Envelope` matching §2 defaults
  (Local default, resources off, 10% duty, 10 s window / 250 ms burst,
  50 GiB monthly upload, 2 s lease, idle/battery/metered/foreground guards on),
  hard-ceiling validation, `Normalized` clearing resource toggles when Shared
  mode is off, lower-only `ApplyUIUpdate` (may leave Shared mode, disable
  resources, lower caps, shorten leases, strengthen guards; enabling Shared
  mode/resources, raising caps or weakening guards returns
  `ErrNativeApprovalRequired`), and `ApplyNativeUpdate` for the governor-owned
  native dialog path. Envelope version/lease/upper bounds reject overflow
  values (window/burst capped at 24 h).
- **Duty token bucket (§3.1):** `DutyBucket` with refill
  `r=dutyPct/100`, effective burst `B=min(burstMs, windowMs*r, windowMs)`,
  idle refill cap, strict trailing-window check
  (`spent + nextQuantum <= windowMs*r + B`), monotonic/backward-clock-safe
  accounting, `CanConsume`/`TryConsume`/measured `Debit` and
  `DebitInterval(now, wall, actual)` with honest overshoot/debt reporting,
  `EarliestFundTime`, `UpdateLimit` clamping existing
  tokens/events when caps lower, and metadata-only `DutySnapshot`. CPU
  accounting debits measured executor process CPU time normalized by logical
  CPU count (`/proc/<pid>/stat` on Linux, `GetProcessTimes` on Windows) over
  the wall interval, matching the 06 #4 "total CPU time across all cores"
  definition; GPU accounting debits busy wall time.
- **Admission math (§3.3):** conservative peak memory
  `weights + KV(context, dtype) + activationPeak + runtimeOverhead` with
  checked overflow arithmetic; KV support for `f32`/`f16`/`bf16`/`q8_0`/`q4_0`
  and exact block ratios (rounded up); context/batch/output/quantum policy
  bounds with fail-closed denial and a `ClampAdmissionRequest` helper for
  pre-clamping offers; CPU checks RAM allowance/toggle, GPU checks VRAM
  allowance/toggle. `Governor.Admit` requires Shared mode, resource/memory
  toggles, guards, a valid lease, policy bounds, memory fit, and duty budget
  fundable now or within `WaitDeadline` (returns `Queued` with `DutyAt`, or
  denies `duty_budget`); no path lets a peer raise caps.
- **Leases and fail-closed guards:** short-lived `LeaseManager` (crypto-random
  ids, strict expiry `now < expiresAt`, renewal only before expiry, revoke /
  revoke-all, TTL shortening caps existing leases). `EvaluateGuards` pauses on
  foreground, battery, metered, insufficient idle, and fails closed on unknown
  idle/power when the corresponding guard is enabled. `Governor` combines
  envelope, CPU/GPU buckets and leases; `ApplyUIUpdate`/native update leaving
  Shared mode revokes all leases immediately; `NextQuantumAllowed` is the
  per-quantum preemption check (foreground/battery/metered/guard failure,
  resource disable, lease expiry, Shared off); `Debit` and `DutySnapshot`
  provide metadata-only accounting.

Unit tests cover envelope validation/defaults/lower-only vs native updates,
duty burst/sliding-window/refill/debt/overshoot/earliest-fund/update-limit,
KV/memory overflow, policy bounds/clamping, guard fail-closed matrix, lease
expiry/renew/revoke/TTL, admission queue/decline decisions, memory cap
enforcement, resource toggles and preemption checks. The separate watchdog
process/envelope-owned store/lease/admission/duty IPC is implemented in
§10.1. **Not yet implemented:** Intel/Metal GPU samplers and real-device
GPU overshoot measurements, and the Phase 2 red-team/load/gate evidence
(including
cross-OS network-capture P1 in 08). No Phase 2 gate is claimed. Linux AMD
amdgpu sysfs aggregate busy/VRAM sampling is implemented as a fallback with
`ProcessesKnown=false` (active GPU donation fails closed without per-process
attribution).

### 10.2 Disk cache and HTTPS fallback pacing (19 Dec 2026)

- `internal/cache` implements the §4 disk row as a bounded donor cache
  (envelope-linked quota + free-space reserve, LRU eviction, verified copies,
  strict 0600 index, API/UI stats and `DELETE /api/cache/{id}`). Only the
  private `<state-dir>/cache` tree is mutated; local model files remain under
  user control. `qm-cache prune -max-age` (`cache.Manager.PruneOlderThan`)
  removes entries unused beyond the chosen age for donor retention hygiene;
  `-activity-retention` similarly prunes old metadata-only activity events at
  startup. `cache.Manager.PopulateSlice` resolves a manifest stage's graph and
  weight files (or the whole manifest), deterministically names a slice entry,
  verifies local file sizes/SHA-256 through an atomic cache copy, reuses/touches
  matching entries, and enforces quota/free-space limits. The daemon's
  `ChatShared`/`ChatSharedTokens` executor calls a post-success hook that
  populates whole-model slices only when Shared mode and Disk/StorageCache are
  enabled and the manifest license allows redistribution; duplicate concurrent
  work is skipped, failures are metadata-only activity events (`cache`,
  `populated`/`failed`, reason `quota`/`free_space`/`verify_failed`/
  `not_local`), and inference results are never affected. Transfer cache
  seeding accepts verified manifest-file subsets (donor slices) as well as
  full-manifest cache entries; every cached file still has to match the signed
  manifest's path/size/SHA-256. Successful pipeline-stage executions also
  trigger bounded background `PopulateSlice` population for their stage ID
  through the same policy/verification/activity path (whole-model and stage
  completion hooks share the deduplicated inflight guard and Disk/Shared-mode
  consent gate).
- **Pipeline stage executor boundary (19 Dec 2026):** `qm-daemon
  -shared-donor-config` with an optional `stage` field serves one signed
  pipeline stage over the relay-only peer and runs each admitted stage in a
  separate `qm-stage-exec` child through `internal/stageexec`. The child
  stays inside the daemon's capped cgroup/Job/watchdog scope (never the
  uncapped Local executor helper/cgroup); the session watcher cancels the
  relay session and running helper context immediately when Shared mode or
  the resource toggle is disabled. Admission uses the same governor
  request/limits/memory estimate, per-stage `CanStartQuantum`, `Debit` after
  measured elapsed time and lease renew/revoke; stage output/timeout bounds
  fail closed. The helper discards stderr, forwards only fixed metadata error
  codes and validates ONNX ops/external data against the signed stage
  descriptor; a real-daemon loopback TLS test covers Local-mode zero-relay
  behavior, stage execution (including multi-input/multi-output named tensors
  and chunked >1 MiB payloads up to 256 MiB total per side (including resumable
  >64 MiB preempted output streams with back-pressure) and a
  real-daemon >16 MiB tensor), branching DAG
  orchestration, MoE router-selected slice fan-out/combine, bounded donor
  queue/rate/fairness control (metadata-only queue entries, priority verifier
  hook, sliding-window rate limit), whole-model runtime spot-check scheduling/
  replay (top-k logprob comparison, transient in-memory withheld replay data
  wiped after use, metadata-only results/API, lease voiding on mismatch),
  pipeline-stage hidden-state/logit replay (bounded in-memory input/expected
  tensors wiped after replay, cosine/exact comparison, alternate-donor fresh
  key, no replay receipt credit, lease voiding), and
  receipts/canary scans of logs/activity/state, plus RFC 9474 blind-token
  issuance/redemption and donor `queue_join` priority verification
  (`internal/blindtoken` + `-shared-priority-issuers`). Warm persistent
  `qm-stage-exec` process/session reuse (bounded LRU of 4 CPU ONNX Runtime
  sessions re-validated per request) is implemented. Fixed-shape explicit
  hidden/KV state bindings and requester-driven decode steps are implemented
  (metadata checkpoint refs and stage retry/recompute on churn also
  implemented); real-model KV validation, real GPU-provider execution
  (non-CPU provider requests fail closed), real-model stage hidden-state
  calibration and public issuer
  deployment/multi-instance state remain open (optional private 0600
  persistence across restarts is implemented).
- `internal/download` paces HTTPS fallback tile reads and shared-piece HTTPS
  range reads to the Shared-mode envelope download cap (independent
  `downPct`/`downKbpsOverride` × `-downlink-mbit`) with a 250 ms idle-burst
  allowance; Local mode and disabled network donation stay unlimited. Peer
  fetches remain throttled by the sidecar's shared download token bucket.

### 10.1 Daemon/transfer/executor wiring (18 Dec 2026)

- **Daemon/API (`qm-daemon`, `internal/api`, `internal/store`):** `main` maps
  live hardware idle/power state plus metered detection into
  `governor.GuardState` (unknown idle/power fails closed; `-assume-idle` maps
  to an idle-known primary state; active desktop input maps to foreground).
  `GET /api/status` includes a metadata-only `governor` snapshot (envelope,
  CPU/GPU duty buckets, active lease count).
  **Persisted envelope:** the separate watchdog below is authoritative; the
  daemon keeps a local mirror/projection in `state.json` (`governor`) with
  fail-closed validation, legacy `DonationSettings` migration and the local
  `Paused` overlay for compatibility/embedded-test fallback.
  `GET/PUT /api/governor` exposes read and **lower-only UI updates** (disable
  resources, lower caps, shorten lease, strengthen guards, leave Shared mode);
  `PUT /api/settings` routes through the same lower-only envelope rules.
  Attempts to raise caps, enable Shared mode/resources or weaken guards return
  403 and persist nothing. **Native approval path:**
  `PUT /api/governor/native` requires the local bearer token plus a separate
  `X-QM-Native-Approval` header (constant-time compare) from a 0600 native
  token file owned by the governor watchdog (`-native-approval-token-file` /
  `QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE`, default
  `<governor-state-dir>/native-approval.token` created 0600); the header is not
  exposed in CORS preflight allowheaders and the endpoint is 404 when
  unconfigured. **Separate watchdog process (`qm-governor`,
  `internal/governor/watchdog`):** `qm-governor` runs with a governor-owned
  private state directory separate from the daemon state dir (default
  `quiltmesh-governor` under the user config dir, overridable with
  `QUILTMESH_GOVERNOR_STATE_DIR`), persists the authoritative `envelope.json`
  atomically with 0600 permissions (fail-closed on group/world-readable,
  invalid or unknown-field files), owns the 0600 native approval token, and
  serves an authenticated loopback IPC API (`/v1/envelope`,
  `/v1/envelope/native`, `/v1/guards`, `/v1/admit`, `/v1/quantum`,
  `/v1/preempt`, `/v1/debit`, `/v1/leases`, `/v1/processes`, `/v1/activity`,
  `/v1/status`). Admission,
  duty-bucket debit/budget and per-quantum checks are evaluated by the
  watchdog itself; any IPC failure fails closed (`DenyGovernorUnavailable` /
  `ErrGovernorUnavailable`) and per-quantum guard reports revoke leases when
  denied. The daemon
  config file `governor.json` contains only the loopback URL and short-lived
  API bearer token (never the native token). The watchdog rejects browser
  `Origin` headers, requires fresh guard reports (`PUT /v1/guards`, stale
  reports fail closed with `guards_stale`), immediately revokes all leases on
  foreground/battery/metered/idle guard denial or leaving Shared mode, and
  grants/renews short-lived leases only while Shared mode/guards are valid.
  `qm-daemon -governor-config` (default `<governor-state-dir>/governor.json`)
  uses the watchdog as the authoritative envelope and lease authority;
  transfer's local mirror is resynced from accepted updates while lease
  grant/renew/revoke always go over IPC, and any watchdog failure fails closed
  (`ErrGovernorUnavailable`) for Shared work. If the watchdog is absent at
  daemon startup, the daemon runs Local-only and native Shared enables return
  503. `qm-daemon` passes the watchdog envelope to `ApplyGovernorEnvelope` on
  startup and after API updates. **Tauri native shell:** a new
  `approve_governor_envelope` Tauri command reads the daemon config and the
  0600 native token file from the governor state dir
  (`QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE` overrides), derives a plain-language
  summary from the envelope, shows an OS-native confirmation dialog
  (zenity/kdialog/yad on Linux, osascript on macOS, PowerShell MessageBox on
  Windows; unavailable dialog fails closed), and only after approval sends
  `PUT /api/governor/native` over loopback HTTP with the local bearer token and
  `X-QM-Native-Approval` header; the daemon forwards the header to the watchdog
  without ever storing the native token. **Offline lower-only kill switch:**
  if the watchdog is unreachable by the daemon, the API serves the last known
  envelope mirror for reads, rejects native raises with 503, and still allows
  lower-only UI updates (lower caps/disable resources/leave Shared mode) by
  validating against the local mirror, syncing the transfer controller
  immediately (stopping sidecar/seeds) and persisting a 0600
  `pending-governor-envelope.json` in daemon state. On the next watchdog
  connection the pending envelope is replayed through the watchdog's
  lower-only UI validation; if the watchdog envelope changed such that the
  exact queued update is no longer lower-only, reconciliation fails closed by
  leaving Shared mode while preserving the watchdog's lower caps, then clears
  the pending file. The app invokes this command via
  Tauri IPC (`requestNativeGovernorApproval`) whenever a settings change would
  enable Shared mode/seeding/CPU/GPU/cache or raise a cap; cancellation or
  missing native shell fails closed and persists nothing. Lowering caps/
  disabling/leaving Shared mode still uses the lower-only UI API directly. The
  Tauri shell spawns `qm-governor` before `qm-daemon` and waits for its config
  file, cleaning up both on exit. Manual testing of every OS dialog is still
  pending.
- **Linux OS supervisor (`internal/governor/supervisor`, `qm-governor
  -supervise-daemon`):** the governor now launches the daemon itself on Linux.
  It creates a transient `systemd-run --user` service with cgroup v2
  `CPUQuota` (S5 convention: percent across all CPUs), `MemoryMax` +
  `MemorySwapMax=0`, `TasksMax`, `NoNewPrivileges`, `PrivateTmp`, restricted
  namespaces/address families and systemd syscall filters; then runs the
  hidden `qm-governor sandbox-exec` helper inside that service to apply
  Landlock filesystem + TCP bind/connect rules and the S5 seccomp MPTCP-refusal
  filter before `exec`ing the daemon. Ephemeral daemon `-addr :0` is rewritten
  to a pre-allocated loopback port so Landlock can allow exactly the API bind
  port; the helper also verifies `/sys/fs/cgroup/.../{cpu.max,memory.max,
  pids.max}` match requested values before reporting `cgroup=enforced`.
  Defaults are S5-shaped (`10%` CPU, `RAM.MaxBytes` memory, 256 tasks;
  `-sandbox-cpu-pct`/`-sandbox-memory-mib` are fallbacks when the envelope
  lacks a value; `-sandbox-tasks`, `-sandbox-tcp-connect`, `-sandbox-ro`
  configure other limits/paths). **Daemon/background cgroup limits track the
  live envelope:** initial `CPUQuota`/`MemoryMax` come from
  `CPU.DutyPct`/`RAM.MaxBytes` (floors 0.5%/64 MiB keep the control process
  alive), and every accepted UI/native envelope update invokes a watchdog
  observer that calls `systemctl --user set-property` for the transient unit
  (reported fields updated only on success). **Local-inference executor
  cgroup separation:** the supervisor starts a second transient scope
  (`quiltmesh-local-*.scope`, holder process in `local-holder` mode) with no
  donation caps and passes its `cgroup.procs` path to the daemon via
  `QUILTMESH_LOCAL_CGROUP_PROCS`; Landlock allows only that file RW. The
  daemon's `infer.Manager` moves every Local `llama-server` process into that
  scope immediately after spawn, so Local inference is not bounded by the
  10%/2 GiB donation cgroup. The holder reaps remaining executor processes on
  stdin EOF; Phase 3's donor `ChatShared` executor MUST NOT use this uncapped
  local scope when it is wired to an API. A synthetic `local-executor` layer
  in the report says `enforced` when the separate scope is active or
  `unavailable` with a reason when cgroup delegation is missing/failed (the
  overall mode then becomes degraded). The helper emits a metadata-only
  `Report` (`enforced|degraded|unavailable` per layer + reasons) on stderr and
  in `QUILTMESH_SANDBOX_REPORT` for the daemon: `qm-governor` exposes it in
  `/v1/status`, `qm-daemon` exposes it in `/api/status`, the app shows a
  degraded-sandbox warning on Share & donate, and startup logs say
  `sandbox DEGRADED: ...`. If systemd-user cgroup delegation is missing or its
  probe/launch fails, the supervisor falls back to direct Landlock/seccomp
  launch and honestly reports `cgroup` and `local-executor` unavailable with
  reasons; if Landlock ABI <4 it would report degraded without TCP rules, and
  if a layer fails to apply the reason is reported rather than silently
  claiming enforcement. Tauri spawns `qm-governor` with
  `-supervise-daemon <qm-daemon> -- <daemon args>` on Linux and closes the
  governor's stdin gracefully on exit so the supervised daemon/unit stops.
  Tests cover daemon-arg policy derivation, real `systemd-run`+Landlock+seccomp
  enforcement with a helper (including secret-file denial, allowed/forbidden
  TCP, bind port, MPTCP refusal, cgroup file values, local-executor cgroup
  isolation/move, and live `UpdateLimits` file updates), degraded mode when
  systemd is missing/probe fails, and a real
  `qm-governor -supervise-daemon` process launching the real daemon, updating
  sandbox limits through a live envelope API update, and reporting the sandbox
  through both status APIs.
- **Transfer/sidecar (`internal/transfer`):** the service uses a
  `governor.Controller` (the watchdog IPC client in production, an embedded
  governor in unit tests) and derives its legacy settings view from the
  governor envelope (`sharedMode`, seeding/network resource, upload
  percentage, guards, caps). A 500 ms guard/lease tick reports the current
  guard state to the watchdog and renews the short 2 s donor lease while
  seeding is eligible; foreground, battery/unknown power, metered,
  idle-required, Shared-mode-off, monthly-quota, lease-expiry, resource-disable
  or watchdog-unavailable conditions revoke the lease and preempt active
  seeders through `stop_seed`/sidecar stop. Leases are granted only by the
  watchdog; leaving Shared mode stops the sidecar and clears mode state. On
  startup the daemon passes the watchdog envelope to
  `ApplyGovernorEnvelope(env, settings)` and API updates flow through the same
  hook rather than re-deriving the envelope from legacy settings. Separate
  upload and download caps come from the envelope (`upPct`/`downPct` or
  lower `upKbpsOverride`/`downKbpsOverride`, using `-uplink-mbit`/`-downlink-mbit`
  with conservative 20 Mbit/s defaults) and are pushed to the sidecar's
  `set_rate` on updates and restored on sidecar restart. The sidecar applies
  the upload token bucket to seed streams and a separate shared download
  token bucket to peer-fetch stream reads before verification/writes; Local
  mode stops the sidecar and clears both caps. Existing monthly upload byte
  accounting remains authoritative. Legacy `DonationSettings` exposes
  `uploadCapPct` and `downCapPct` (both lower-only, 0–10%); UI/tests cover
  independent lowering, envelope override precedence, fake-sidecar command
  payloads and Rust limiter/reader coverage.
- **Executor (`internal/infer`):** `ChatShared` and its token-oriented entry
  point `ChatSharedTokens` are the Shared-mode donor execution paths: they
  require configured governor + guard state, run `Governor.Admit`
  (memory/KV/policy/lease/guards/duty), then check `CanStartQuantum` and
  record measured time via `Debit` at each token delta boundary.
  `ChatSharedTokens` detokenizes input tokens via llama-server `/detokenize`,
  runs the governed streaming chat path, and tokenizes the reply via
  `/tokenize` for `sharednode`/`-shared-donor-config` network sessions;
  prompts/replies are never logged/persisted and errors are content-free.
  Foreground, battery/metered, Shared→Local/lease revocation or duty
  exhaustion stops the stream before the next delta with a content-free reason;
  missing governor/guards fails closed. It also registers the running
  `llama-server` PID with the watchdog resource monitor under the lease before
  streaming (failing closed and stopping the executor if registration fails)
  and unregisters on exit. Local inference `Chat` intentionally
  bypasses donation caps/leases (11 §1) and a test verifies it still works when
  Shared guards would deny.
- **Tests:** transfer integration tests cover envelope mapping, persisted
  envelope loading/applying, lease grant, foreground preemption/resume,
  unknown-power fail-closed and Shared→Local sidecar stop with zero active
  leases; executor integration tests cover admission denials, duty-bucket
  exhaustion/preemption, foreground, lease and Shared→Local preemption
  mid-stream, metadata-only failures and prompt-free state; store tests cover
  envelope persistence, migration, lower-only UI persistence and
  native-approved raises/enables; API integration tests prove injected UI
  updates through `/api/settings` and `/api/governor` cannot raise caps/enable
  Shared work, fail to invoke the apply hook, persist nothing, and that only
  the token-gated `/api/governor/native` path can enable/work; API backend
  tests cover forwarding the native header, mirroring accepted updates,
  rejecting raises and returning 503 when the watchdog backend is unavailable;
  watchdog tests cover governor-owned 0600 envelope persistence/migration,
  lower-only UI vs native token header, stale/foreground guard revocation,
  lease grant/renew/expiry/revoke, watchdog-side admission/memory denial/duty
  debit/quantum/preemption checks and client fail-closed on watchdog death;
  `cmd/qm-governor` adds a real-process test proving envelope persistence
  across watchdog restart, old leases not surviving restart, native token
  never in daemon dir/config, API token rotation and fail-closed after kill;
  governor tests cover the network gate, quantum budget check and snapshot.
  Tauri Rust tests cover native approval summary validation, approval POSTing
  the envelope with local+native tokens to a fake daemon, cancellation making
  no request, dialog failure, and native token-file 0600 permission
  enforcement; app tests cover native approval (Shared/seeding enabling),
  cancellation leaving Local mode unchanged with no settings PUT, and injected
  web UI rejection without the native shell/invoke call. `cmd/qm-daemon` adds
  a Linux process/socket capture regression on the real daemon binary plus
  real `qm-governor` process: Local inference opens only the loopback API TCP
  listener (no UDP/P2P socket, no tracker request, no sidecar start),
  native-approved Shared obtains a watchdog lease and starts the sidecar,
  Shared→Local stops the sidecar/revokes leases in both daemon and watchdog
  before reporting Local, and (after re-enabling) killing the watchdog fails
  closed while an offline leave-Shared through the API stops the sidecar,
  reports Local and queues the 0600 pending envelope without modifying the
  dead watchdog's file. Daemon tests also cover offline lower-only queueing,
  rejected offline raises/native updates, 0600 pending permissions and
  reconciliation (normal replay and fail-closed when remote caps changed);
  Linux supervisor tests cover enforced and degraded reports as described
  above, and a `cmd/qm-governor` real-process test proves the supervised daemon
  runs under the sandbox and reports it via `/api/status` and `/v1/status`
  before stopping cleanly on governor stdin close.
- **Windows and macOS OS supervisor adapters (19 Dec 2026):**
  `supervisor.Start` now has native adapters on both platforms and Tauri
  passes `-supervise-daemon` on Linux, Windows and macOS. **Windows** starts
  the daemon suspended (`CREATE_SUSPENDED`), assigns it to a Job Object
  before resuming, and enforces `CPU.DutyPct` as a hard CPU rate plus
  `RAM.MaxBytes` as `JOB_OBJECT_LIMIT_JOB_MEMORY`; `KILL_ON_JOB_CLOSE`,
  `DIE_ON_UNHANDLED_EXCEPTION`, disabled breakaway and UI restrictions are
  set, a completion-port watchdog terminates the whole job when Windows
  reports a memory-limit message (S5 found Go can hang at the limit), live
  envelope updates call `SetInformationJobObject`, and stop closes stdin
  then terminates the job after timeout. The daemon is also created with
  `PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES` for the stable
  `quiltmesh.daemon` AppContainer profile (internet/internetServer/private
  network capabilities) and `PROC_THREAD_ATTRIBUTE_JOB_LIST` so it starts
  inside both the job and container; ACLs grant the container SID only the
  daemon state tree (read/write) and daemon/executor/read-only paths
  (read/exec). The daemon API moves to an AppContainer named pipe
  (`\\.\pipe\LOCAL\<supervisor-pipe>` with a current-user+container DACL),
  and `daemon.json` publishes the outside session path
  (`\\.\pipe\Sessions\<id>\AppContainerNamedObjects\<SID>\<name>`). The
  watchdog creates a user+container ACL named pipe in addition to its
  loopback listener and writes it in `governor.json`; the sandboxed daemon
  uses HTTP-over-named-pipe for envelope/lease IPC. Tauri's Rust side starts
  a loopback-to-pipe bridge and returns that URL to the webview, while the
  daemon keeps Host/Origin/bearer-token checks (pipe-mode API allows loopback
  Host wildcards for the ephemeral bridge port); native approval also uses
  the pipe. **Local executor separation:** the supervisor also creates a
  second, uncapped Job Object and starts `qm-governor local-executor-helper`
  inside the same AppContainer (same ACL grants, no CPU/memory limits) with
  a user+container ACL named pipe for a small newline-JSON spawn/stop/exit
  protocol. The daemon sets `QUILTMESH_LOCAL_EXECUTOR_ENDPOINT`; its
  `infer.Manager` launches Local `llama-server` through that helper and
  never exposes the helper to Shared execution (`ChatShared` uses a separate
  direct process that remains inside the capped daemon Job). The helper only
  launches the configured llama-server path and reaps children on control or
  stdin EOF. Reports mark `job=enforced`, `isolation=enforced` and
  `local-executor=enforced` (overall enforced when AppContainer setup works),
  or report the failed layer with its reason and fall back to Job-only/
  degraded behavior. **macOS** launches the daemon under
  `/usr/bin/taskpolicy -b` + `/usr/bin/sandbox-exec -p <SBPL>` using a
  deny-by-default profile (exec limited to daemon/executor binary
  directories; state directory read/write; system read paths; loopback
  denied except configured ports; mDNS/DNS mach services; GPU adds IOKit +
  Metal compiler lookup only when `-gpu` is set), with a preflight profile
  parse. A 50 ms watchdog uses cgo/libproc (`proc_pid_rusage`,
  `proc_listallpids`, `proc_pidpath`) to track the process tree and
  binary-location orphans, pauses the tree (`SIGSTOP`/`SIGCONT`) to hold the
  CPU share, kills at the memory limit, kills leftovers on exit/stop, and
  responds to live envelope updates; a build without cgo honestly reports
  `watchdog=unavailable[...]` while Seatbelt/QoS still apply. **Local
  executor separation:** macOS starts the same sandboxed helper with one end
  of an inherited Unix socketpair fd (`fd:3`, avoiding macOS's ~104-byte
  socket path limit and Seatbelt bind rules) and marks its PID as the
  watchdog's local-executor root. The watchdog discovers that helper subtree
  each 50 ms scan and excludes it from CPU pause/memory-kill accounting while
  still killing it during shutdown cleanup; the daemon launches Local
  `llama-server` through the helper and Shared execution uses a separate
  direct capped process. The generated SBPL profile is unit-tested on all
  hosts; Windows/macOS adapter tests run in the `daemon` workflow's
  `supervisor-platforms` job on Windows/macOS runners. The Windows CI job
  verifies the AppContainer escape probe blocks outside reads/writes/home
  listing while state writes work, that the daemon named-pipe API serves
  authenticated HTTP and rejects bad Host/token, and that a real supervised
  daemon in the AppContainer reports `isolation=enforced` and connects to the
  watchdog over its named pipe. Both platform jobs run a local-executor
  runtime test where the helper spawns a 96 MiB balloon while the daemon is
  capped at 64 MiB; the child survives only when excluded from the capped
  scope, then is reaped on stop. The `app` workflow's Windows Rust tests
  cover the Tauri pipe native-approval client and loopback-to-pipe bridge.
  Manual real-device GPU/Metal, AppContainer sidecar/llama-server paths, and
  cross-OS packet-capture evidence remain pending.
- **GPU/VRAM resource monitor (19 Dec 2026):** `internal/hardware`
  `NVIDIASampler` reads `nvidia-smi` utilization/memory and compute-app
  PID/VRAM (parser unit-tested with an injected command runner). The
  `internal/governor.ResourceMonitor` accepts injectable `GPUSampler`, clock
  and kill function. The watchdog (`qm-governor -monitor-interval`, default
  500 ms) runs it and exposes `POST /v1/processes` and
  `DELETE /v1/processes/{pid}` for the executor to register active Shared
  donor PIDs and leases. While tracked donors run, measured GPU-busy time
  (cumulative counter delta or integrated utilization with reported
  `approximate`/`uncertainty`) is debited to the GPU duty bucket so
  `CanStartQuantum` stops over-budget work; machine GPU activity with no
  tracked donors (Local inference/user apps) is never charged. Per-tick VRAM
  is attributed only to tracked PIDs; above the envelope `gpu.vramBytes` the
  largest tracked donors are killed until under cap, their leases revoked and
  metadata-only kill info reported. Untracked/Local PIDs are never killed.
  Sampler, invalid-utilization or attribution failure while GPU donation is
  active fails closed by killing tracked donors and revoking leases.
  Counter resets are reported without charging a false delta. `infer.Manager`
  `ChatShared` registers the live executor PID before streaming (stopping it
  and failing closed if registration fails) and unregisters on exit.
  Watchdog `/v1/status` and daemon `GET /api/status` include metadata-only
  `governor.resources` fields (availability/reason, utilization, busy and
  duty overshoot, tracked/limit/used/overshoot VRAM, kill count/reason/time,
  uncertainty/counter resets) with no paths, PIDs or content. Tests cover
  sampler parsing/unavailable errors, counter and utilization metering, Local
  exclusion, VRAM kill ordering/lease revocation/untracked safety, kill
  failure/retry, fail-closed unavailable/unattributed/invalid samples,
  tracking validation, the Run loop, watchdog IPC/client status and executor
  process-registration failure cleanup.
- **Metadata-only activity log + live UI meters (19 Dec 2026):**
  `internal/activity` persists a bounded (200 events) strict-JSON log at
  `<state-dir>/activity.json` (0600, private regular file required on reload,
  group/world-readable or unknown-field/malformed files fail closed) with
  event time, fixed-token kind/outcome/reason, manifest digest, rotated lease
  ID, byte/tile/token/step counts and duration. Validation rejects spaces,
  arbitrary text and invalid digests without echoing values, so prompts,
  answers and tensors cannot be recorded; a nil log is a no-op. `qm-daemon`
  opens it at startup and passes it to transfer (seed start/stop/pause/resume/
  quota, peer fetch start/complete/incomplete/fail), download (start/complete/
  fail/stop/remove), infer (`ChatShared` completed/stopped/denied with
  content-free reason codes) and the API. `GET /api/activity?limit=N` (1..200,
  newest first) returns `{events}` and `GET /api/status` includes the latest
  20 events plus the existing metadata-only governor snapshot. The app's
  Share & donate page shows live CPU/GPU duty meters computed against the
  governor window cap, GPU VRAM tracked/limit and limit-kill/unavailable state
  from `governor.resources`, live RAM usage and disk free/total refreshed by
  `/api/status`, session peer-download bytes from sidecar `download` events,
  while keeping Local inference excluded, and lists recent activity entries
  (kind/outcome/reason/manifest prefix/counts/duration) with no content. The
  watchdog owns its own bounded 0600 `activity.json` in the governor state
  dir: envelope updates log `governor/updated/ui|native`, guard transitions
  log `guard/paused|resumed` once per state change (with fixed reason), and
  monitor kills log metadata-only `resource/killed` with reason + bytes (no
  PIDs). The client exposes `GET /v1/activity?limit=N`; `qm-daemon` merges
  daemon and watchdog events newest-first (falling back to local events if
  the watchdog is unreachable). Tests cover persistence/0600/reopen/bounds, invalid content
  and malformed-file fail-closed handling, concurrent adds, API/status output,
  transfer quota/fetch events, download events, `ChatShared` completion/denial
  events with prompt/reply canary sweeps, and app live-meter/activity display.
- **Disk cache quota/eviction (19 Dec 2026):** `internal/cache` owns a private
  donor cache under `<state-dir>/cache` (0700) with a strict 0600 index that
  fails closed on malformed/unknown/duplicate/insecure metadata. Entries hold
  SHA256-verified regular files copied from verified sources (symlink/path
  traversal/reserved names rejected); `AddEntry` stages/rehashes files,
  rejects entries over `maxBytes` or when the free-space reserve cannot be met,
  then evicts LRU entries to satisfy the envelope `disk.maxBytes` and
  `disk.maxFreePct` free floor; `Touch` protects hot entries, `Remove` deletes
  explicit entries, and eviction only touches the cache root, never user local
  model files. `/api/cache` lists entries/stats, `DELETE /api/cache/{id}`
  removes by validated ID, envelope updates push limits and enforce eviction,
  and seeds verified cached entries matching redistributable signed catalogue
  manifests from `<state-dir>/cache` only when Shared mode, seeding and
  storage-cache donation are all enabled; disabling storage-cache stops those
  cache seeders immediately, and `qm-cache` provides explicit verified
  add/list/stats/remove/enforce/prune CLI operations. Successful Shared
  executor runs automatically populate verified whole-model donor slices when
  Disk/StorageCache and Shared mode are enabled; partial slice entries seed
  only their manifest files, and all population failures stay metadata-only.
- **Not built yet:** real-device/Intel/Metal GPU sampling validation (Linux
  AMD sysfs aggregate busy/VRAM sampling exists without per-process
  attribution so active GPU donation fails closed), manual cross-OS dialog
  validation and separate-host relay-only inference/P4-P5 evidence. Shared donor execution stays in the
  daemon's capped cgroup/Job/watchdog scope and never uses the uncapped Local
  executor helper/cgroup.
