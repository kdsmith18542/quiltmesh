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
  Shared mode stops all donated work immediately (06 #33). The donation
  control becomes a slider from 0 to 100% of the machine (06 #60).
- Maintainer (operator) nodes are separate project-run capacity outside the
  volunteer envelope; they use the same protocol/labels. The governor
  envelope carries an explicit `operator: true` profile (set in the
  governor-owned state file at startup, immutable through UI/native updates)
  with: CPU duty ≤25% (`MaxOperatorCPUDutyPct`) so a maintainer stays a
  fallback, never the inference server; no GPU work (GPU must be disabled);
  RAM ≤25% of the machine; network up/down 0–100% with explicit overrides;
  storage/monthly settings (durable `uploadBytesMonth: 0` means no monthly
  upload cap for operators); and separate public role certificate/labels.
  Volunteer envelopes keep the 50 GiB disk cap; their compute and memory
  follow the share (06 #60) and their network the user's limits (06 #64).
- **Memory is a share of the machine, not only a byte limit** (06 #45). The
  effective RAM/VRAM ceiling is the lower of the envelope byte limit and
  the donor's share of the machine's measured total (06 #60; 25% RAM for
  maintainers). Admission,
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
`upPct` and `downPct` (0–100, or the absolute `upKbpsOverride`/
`downKbpsOverride`) are percentages of the measured connection (06 #64), or of
20 Mbit/s until it is measured; `-uplink-mbit`/`-downlink-mbit` set the speeds
by hand. The sidecar applies the upload limit in addition to the monthly
counter. The daemon applies the download limit to model pieces fetched for
Shared mode, and never to the user's own downloads.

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
| Network | Sidecar upload token bucket and paced slice downloads at the user's limits + monthly upload counter | Persist monthly bytes; stop at the user's monthly limit; reset on UTC month; metered guard pauses |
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

## 10. Implementation status

Implemented in `daemon/internal/governor` and the separate `qm-governor`
watchdog, wired into the daemon, transfer sidecar and executors. How the
pieces connect, with flags and paths, is in
[daemon/README.md](daemon/README.md#governor-integration-internalgovernor--daemon-paths).

- **Envelope (§2):** versioned defaults, hard ceilings, lower-only UI
  updates; anything that enables Shared mode, raises a cap or weakens a
  guard needs the governor's native approval dialog.
- **Duty accounting (§3):** sliding-window token bucket with bounded
  burst, measured CPU time across all cores (06 #4), GPU busy time,
  honest overshoot reporting.
- **Admission (§3.3):** conservative peak-memory estimate (weights, KV,
  activations, runtime) and policy bounds; fail-closed denial; queued
  admission with a fund time.
- **Leases and guards (§6):** short leases, revoke-all on leaving Shared
  mode, per-quantum preemption on foreground, battery, metered or idle
  changes; unknown idle/power fails closed.
- **OS enforcement (§4):** Linux cgroup v2 + Landlock + seccomp; Windows
  Job Object + AppContainer + memory watchdog; macOS Seatbelt + QoS +
  watchdog. Stage helpers are confined on all three
  ([P3d](spikes/results/P3d.md), [P3o](spikes/results/P3o.md)).
- **GPU monitor (§4):** NVIDIA per-process VRAM and busy sampling (AMD
  aggregate only, which fails closed). Shared donor processes, including
  GPU stage helpers, are registered per execution; measured busy time is
  charged to the GPU duty cap and the largest tracked process is killed
  over the VRAM cap. GPU stage donors refuse to start without the
  monitor. Checked on a GTX 1080 with real Qwen3 CUDA slices
  ([P3p](spikes/results/P3p.md)).
- **Disk cache and HTTPS pacing:** a private capped cache tree; HTTPS
  fallback shares the download rate limit.

Not yet: Intel/Metal GPU samplers, overshoot measurements beyond
NVIDIA, and the Phase 2 red-team, load and network-capture evidence. No Phase 2 gate is
claimed.
