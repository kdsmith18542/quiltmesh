# P3d — qm-stage-exec OS sandbox confinement (Linux Landlock + seccomp)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.3](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Related: [S5 sandbox results](S5.md).

**Result: pass (tighter Linux executor sandbox).** `qm-stage-exec` can now
self-confine before loading ONNX Runtime or reading request frames. The stage
helper gets a read-only filesystem allowlist (Landlock) plus a syscall filter
(seccomp): no network sockets, no writes outside null devices, no child
execution, no ptrace/process-memory access and no namespace/mount/kernel
administrative operations. The daemon automatically requests this confinement
for Linux stage helpers using existing supervisor Landlock/seccomp primitives.

## Implementation

- `supervisor.ApplyStageSandbox` (Linux) applies:
  - **Landlock V8** with an allowlist of read/system trees (`/usr`, `/lib`,
    `/lib64`, `/bin`, `/sbin`), loader/timezone cache files
    (`/etc/ld.so.cache`, `/etc/localtime`), character devices needed by the
    runtime, the exact signed stage graph/weight files passed by the daemon,
    the stage executable and the ONNX Runtime library directory. There is
    **no writable state directory** and no `/tmp`, `/home`, `/proc` access;
    TCP/IPC scope restrictions are enabled with no allow rules.
  - **seccomp** (TSYNC across Go runtime threads) denying socket/networking
    syscalls, `execve`/`execveat`/`fork`/`vfork`, ptrace/`process_vm_*`,
    namespace/mount/chroot, kernel module/keyring/BPF/perf/io_uring and
    reboot/swap/syslog/hostname syscalls.
  - Fails closed if Landlock or seccomp cannot be enforced when requested.
- `qm-stage-exec` flags: `-sandbox`, repeatable `-sandbox-ro-dir DIR` and
  `-sandbox-ro-file FILE`. The helper applies the sandbox in `main` before
  `runStageHelper` and ONNX Runtime initialization.
- `internal/stageexec` automatically passes the sandbox flags on Linux with
  the verified graph/weight paths, ONNX Runtime directory and executor path;
  Linux stage donors therefore use the tighter domain by default. Non-Linux
  helpers continue to inherit the daemon supervisor sandbox (Windows
  AppContainer / macOS Seatbelt); a separate tighter helper-only wrapper on
  those platforms remains open.

## Evidence

### Escape probes

`TestStageSandboxEscapeProbes` runs a subprocess with the same
`applyStageHelperSandbox` path as `qm-stage-exec` and records:

```
stage sandbox probe: allowedRead=true secretRead=false writeOutside=false
etcRead=false procRead=false tcpConnect=false tcpListen=false
rawSocketErrno=1 exec=false nnp=true
```

- Allowed stage file read succeeds.
- Secret file outside the allowlist, `/etc/passwd`, and parent
  `/proc/<pid>/environ` are unreadable.
- Writing outside allowed paths fails.
- TCP connect, TCP listen, raw `socket()` (`EPERM`) and `/bin/true` execution
  fail.
- `PR_GET_NO_NEW_PRIVS` is set (`true`).
- Linux kernel tested: 7.0 with Landlock ABI 8; Landlock and seccomp layers
  both enforced.

### Real stage execution under the sandbox

All real stage tests automatically use the sandboxed helper on Linux:

| Test | Result |
|---|---|
| `TestRealDaemonSharedStageDonorOnnxRuntime` (synthetic ONNX stage through real daemon relay) | pass |
| `TestRealDaemonBranchStageOnnxRuntime` (multi-input branch stage) | pass |
| `TestRealModelQwen3OnnxStageSlices` (Qwen3 0.6B 9 real ONNX stages) | pass — hidden min cosine 0.988480, KV min cosine 0.999133, top-1 `9707`, logprob delta mean 0.0463 / max 0.1200 |
| `TestRealModelQwen3StatefulStageSlices` (KV-cache prefill) | pass — same calibrated metrics, `pos_out=3` |
| `TestRealModelQwen3StatefulDecodeAcrossRelay` (9 donors × 4 decode steps) | pass — `[9707, 9, 2303, 9707]`, 4.68 s loopback TLS relay |

```bash
cd daemon
go test ./internal/governor/supervisor ./internal/stageexec
go test ./cmd/qm-stage-exec -run TestStageSandboxEscapeProbes -v
# Real model tests use the sandboxed helper automatically on Linux when the
# Qwen3 ONNX export and ONNX Runtime paths are provided (see infra/onnx/README.md).
```

## Limits / still open

- The self-sandbox is Linux-only. Windows/macOS stage helpers are confined
  from outside instead (stage AppContainer + Job / stage Seatbelt profile,
  launched by the governor's stage broker); see [P3o](P3o.md).
- The seccomp filter is a focused deny list (network/exec/ptrace/admin
  surfaces), not a full allowlist of every syscall used by CPU ONNX Runtime;
  real-model CPU stage execution passed under it.
- No GPU stage provider is enabled in this sandbox (CPU-only provider policy
  remains); a future GPU helper will need explicit device/ioctl rules.
- Sandbox overhead was not benchmarked separately; observed stateful pipeline
  elapsed was 4.68 s versus 4.14 s unsandboxed on the loopback test.
- Hostile ONNX graph/weight corpus inside the sandbox and cross-host stage
  donor runs are still future evidence; the sandbox is defense-in-depth on top
  of strict graph/file validation.
