# P3o — qm-stage-exec sandbox on Windows and macOS

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.3](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Related: [P3d Linux stage sandbox](P3d.md), [S5 sandbox results](S5.md),
[P3l DirectML](P3l.md).

**Result: pass on Linux, Windows and macOS.** Escape probes and a real ONNX
Runtime stage execution pass inside the stage sandbox on the
`windows-latest` and `macos-latest` CI runners (Daemon workflow
`supervisor-platforms`), directly and through the governor's stage broker.
Linux behaviour is unchanged (Landlock + seccomp self-sandbox,
[P3d](P3d.md)).

## Why a broker

On Linux `qm-stage-exec` confines itself. Windows and macOS have no
equivalent unprivileged self-sandbox, and the daemon cannot confine the
helper from inside its own sandbox when it runs under `qm-governor`:

- macOS Seatbelt cannot be nested. A process that is already sandboxed
  cannot apply a second profile, so the Seatbelt-confined daemon cannot run
  `sandbox-exec` for its helper.
- A process in the daemon AppContainer cannot start a child in a different,
  tighter AppContainer.

So the confined launch is done by whoever is **unconfined**:

| Daemon launch | Who confines `qm-stage-exec` |
|---|---|
| Under `qm-governor` (normal donor path) | The governor's **stage broker**, over a channel the daemon inherits (`QUILTMESH_STAGE_BROKER`) |
| Daemon run directly (unsupervised) | The daemon itself, with the same launcher |

There is no unconfined fallback. If the broker is missing or refuses, or
the platform launch fails, the stage helper does not start and the stage is
refused (`stageexec.ErrExecutor`).

## Confinement

### Windows (`supervisor.StartStageHelper`)

- **AppContainer `quiltmesh.stage`**, separate from the daemon container and
  launched with **zero capabilities**. No `internetClient`/`privateNetwork`,
  so outbound and inbound sockets are blocked by AppContainer network
  isolation.
- **Filesystem**: read/execute ACEs for the stage SID on the helper's
  directory and the ONNX Runtime directory, and read-only ACEs on the
  verified stage graph/weight files. No write grants. System DLL paths are
  reachable through the usual ALL APPLICATION PACKAGES ACEs.
- **Own Job Object**: one active process (the helper itself), kill on close,
  die on unhandled exception, UI restrictions. Under the governor the helper
  job is **nested under the daemon's job**, so the donation CPU/memory
  envelope still covers stage execution. If nesting is refused, the helper
  job still applies.
- **Child-process mitigation**: `PROCESS_CREATION_CHILD_PROCESS_RESTRICTED`.
- **DirectML**: no extra capability is granted. D3D12/DirectML is usable from
  an AppContainer, and `DirectML.dll` next to the helper is covered by the
  executor-directory grant ([P3l](P3l.md) packaging). This is not yet
  re-measured on GPU hardware.

### macOS (`supervisor.StartStageHelper`)

- `sandbox-exec` with a dedicated **stage profile**
  (`BuildStageSeatbeltProfile`): `(deny default)` plus `system.sb`; exec of
  the helper binary only; **no `process-fork`**; **no network rule of any
  kind**, so every bind, inbound and outbound operation is denied; no
  `file-write*` beyond `/dev/null`. File reads are limited to the stage
  files, the ONNX Runtime directory and system software trees (`/usr/lib`,
  `/System`, Homebrew Cellar/opt). No user home, temp or state directory is
  readable.
- CoreML (an explicit accelerator provider) adds only IOKit plus the Metal
  compiler and Neural Engine services.
- Stdio is one end of a Unix socketpair.
- Under the governor, broker-launched helper PIDs are added to the watchdog
  tree, so CPU-share and memory enforcement count them.

### Helper self-check (`qm-stage-exec -sandbox`)

On Windows and macOS, `-sandbox` makes the helper verify its confinement
before it loads ONNX Runtime or reads a request
(`supervisor.VerifyStageConfinement`). It exits if the check fails:

- **Windows**: the token is an AppContainer token with zero capabilities, and
  the immediate job limits it to one active process.
- **macOS**: a loopback TCP listen and a temp-file write must both be
  refused.

### Broker (`internal/stagebroker`)

- The executable is fixed by the governor: `-stage-executor`,
  `QUILTMESH_STAGE_EXECUTOR`, or `qm-stage-exec` next to the daemon. The
  arguments are fixed too: `-sandbox`, `-sandbox-gpu`, `-onnxruntime`.
- Requested paths must be absolute and, after symlink resolution, lie inside
  what the sandboxed daemon itself may read (its state directory, read-only
  directories and files) or the configured stage ONNX Runtime. The broker
  never widens the daemon's read access.
- Stdio is handed over with SCM_RIGHTS on macOS, and on Windows by
  `DuplicateHandle` into the daemon process. Helpers are killed on request,
  on exit, or when the daemon connection closes.

## Fixes found on the first Windows run

- The helper must start with `DETACHED_PROCESS`. A console process gets a
  `conhost.exe` in its job, which the one-process limit refuses, so it fails
  with `STATUS_DLL_INIT_FAILED` (0xC0000142).
- The `TokenCapabilities` query needs a pointer-aligned buffer.
- `GetProcessTimes` durations must be read as raw 100 ns ticks.
  `windows.Filetime.Nanoseconds` subtracts the Unix epoch offset, so helper
  CPU time had always come out negative and was never sampled on Windows.

## Evidence

### Linux (run, 21 Dec 2026)

| Test | Result |
|---|---|
| `internal/stagebroker`: SCM_RIGHTS stdio hand-over, fixed executable and args, path policy (secret file, relative, `..`, symlink escape, `/`, ONNX Runtime outside the policy), kill/exit notification, kill-all on daemon disconnect, fail closed on launch failure and broker loss | pass (`-race`) |
| `TestBuildStageSeatbeltProfileDeniesNetworkWritesAndExec` (profile has no network, fork, write or home/temp rules; GPU only adds IOKit/Metal/ANE) | pass |
| `TestBuildConfigDerivesStageBrokerPolicy` (flag/env/default executor, broker roots limited to the daemon read policy plus ONNX Runtime) | pass |
| `TestConfinedStageRealOnnxRuntime` (real ONNX Runtime 1.23 stage through `stageexec` with the sandboxed helper; on Linux Landlock + seccomp) | pass |
| `TestStageSandboxEscapeProbes` ([P3d](P3d.md) Linux probes, unchanged) | pass |
| Full `daemon` test suite; Windows/amd64 and macOS/arm64 cross-builds and `go vet` | pass |

### Windows / macOS (CI, `windows-latest` / `macos-latest`)

Probe output (both the direct launch and the broker-launched helper):

```
windows: allowedRead=true secretRead=false writeOutside=false writeAllowedDir=false
         tcpConnect=false tcpListen=true tcpInbound=false exec=false
darwin:  allowedRead=true secretRead=false writeOutside=false writeAllowedDir=false
         tcpConnect=false tcpListen=false tcpInbound=false exec=false
```

On Windows a zero-capability AppContainer may still bind a loopback socket,
but nothing can connect to it (`tcpInbound=false`) and it cannot connect out.
Seatbelt refuses the bind outright.

| Test | Windows | macOS |
|---|---|---|
| `TestStageHelperEscapeProbes` | pass | pass |
| `TestStageHelperUnconfinedRefuses` | pass | pass |
| `TestStageBrokerLaunchesConfinedHelper` | pass | pass |
| `TestConfinedStageRealOnnxRuntime` (ONNX Runtime 1.22.0 release zip / Homebrew) | pass | pass |
| `internal/stageexec` (fake helper confined; `TestStageHelperMeasuredCPUUsage`) | pass | pass (CPU test Linux/Windows only) |

What each test checks:

- `TestStageHelperEscapeProbes` launches the test binary through
  `StartStageHelper` and checks it can read only its allowlisted file.
  Reading a secret file, writing outside the allowlist, writing into the
  read-only stage directory, TCP connect, inbound connections to a helper
  listener (and, on macOS, TCP listen) and child-process execution must all
  fail.
- `TestStageHelperUnconfinedRefuses`: the same helper started without the
  parent sandbox fails `VerifyStageConfinement`.
- `TestStageBrokerLaunchesConfinedHelper`: the real broker (socketpair or
  pipes, real launcher) hands over a helper that passes the same probes,
  and rejects a path outside the daemon policy.
- `TestConfinedStageRealOnnxRuntime`: a real ONNX stage runs through
  `stageexec` inside the platform sandbox. ONNX Runtime comes from Homebrew
  on macOS and the 1.22.0 release zip on Windows.
- `internal/stagebroker` and `internal/stageexec` unit tests. On these
  platforms the fake helper also runs confined.

## Limits / still open

- Real DirectML/CoreML inside the stage sandbox is unmeasured (the CI
  runners have no GPU).
- Windows stage-container read grants are ACEs on the files and persist
  after the helper exits. A later helper in the same container can read
  previously granted model files (read-only, network-free).
- PID-based process queries are refused for the stage container. Direct
  launches sample helper CPU through the launcher's own process handle.
  Broker-launched helpers report "not sampled" to the daemon; the nested
  job envelope still applies.
- macOS has no kernel CPU/memory cap. Broker-launched helpers count in the
  existing libproc watchdog, while an unsupervised daemon's helpers are not
  capped (as before).
