# P3n — Multi-host Shared donor scaling and churn (Qwen3 0.6B stateful pipeline)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).
Status: supersedes the two-host lab topology in [P3e](P3e.md); the
process-level throughput and churn pass lines now also pass across five
administered hosts and three operating-system/network environments under
default 10% volunteer envelopes.

**Result: lab pass across five hosts / nine distinct primaries + one backup.**
Nine real `qm-daemon` stage donors distributed over five hosts (two Linux,
one home-LAN Windows, two Azure cloud Windows spot VMs) served tracker-discovered
stateful 4-step Qwen3 0.6B decode requests through the project TLS relay:
warmup 41.641 s, measured request **34.466 s** for 4 tokens (**0.116
tokens/s**, 8616.5 ms/token), 36 stage executions with leases and
dual-signed receipts, exact S9 tokens `[9707, 9, 2303, 9707]`, and **9
distinct donors** in the measured request. A `SIGKILL` of the local primary
`head` donor during decode step 2 recovered on the remote VPS backup `head`
donor in **6.859 s** (<10 s) with `Attempts=2`, stayed on the alternate for
later steps, and produced `StepOutputs=[[9707], [9], [2303], [9707]]`
(36 stage receipts, request completed 24.065 s after the kill).

## Topology and donor placement

All donor sessions used the same temporary signed lab catalogue for the
stateful Qwen3 0.6B 9-stage export (`state_len=16`, `context_max=16`,
`max_batch=4`, 3-token prompt `[9707, 198, 9]`, F32 external weights), CPU
ONNX Runtime 1.22.0, the real `qm-stage-exec` helper, and default volunteer
envelopes: CPU duty **10%** over 10 s with a 250 ms burst, RAM ceiling
**10%** of host memory, Shared mode on, operator mode off, `leaseMs=2000`.
Each donor had its own state directory, governor, node key, relay ticket
and session id.

| Host (anonymized) | OS / CPU / RAM | Stages (primary unless noted) | Route memory cap |
|---|---|---|---|
| Local Linux workstation | Linux, 6 vCPU, 22 GiB | `embed`, `head` (primary) | 2.2 GiB |
| Remote Linux VPS | Linux, 4 vCPU, 7.6 GiB | `layers-00-03`, `layers-04-07`, `head` (backup) | 0.76 GiB |
| Home-LAN Windows desktop | Windows, 4 vCPU, 16 GiB | `layers-08-11`, `layers-12-15` | 1.6 GiB |
| Azure Windows spot VM A | Windows Server, 2 vCPU, 8 GiB | `layers-16-19`, `layers-20-23` | 0.8 GiB |
| Azure Windows spot VM B | Windows Server, 2 vCPU, 4 GiB | `layers-24-27` | 0.4 GiB |

The dedicated server ran only the existing public TLS relay (`qm-relay`) and
metadata tracker; no inference donor or smoke ran there. The requester was a
fresh identity on the local workstation with no local model and tracker-only
route discovery. The temporary signed catalogue keys, donor state and relay
tickets were generated outside git and removed after the run.

## Throughput result

`TestRealModelQwen3MultiDonorThroughputGate` (`QM_REAL_MODEL_BENCH_REQUESTS=1`):

| Check | Result |
|---|---|
| Warmup request | 41.641 s (four decode steps, all nine stage roles) |
| Measured request | 34.466 s for 4 tokens; **0.116 tokens/s**; 8616.5 ms/token |
| Stage executions | 36 (9 stages × 4 decode steps), each with lease + receipts |
| Distinct donors in measured request | **9** across the five-host placement above |
| Output verification | exact S9 reference `[9707, 9, 2303, 9707]` |

The pass line from P3e (`≥0.10 tokens/s` for this CPU slice pipeline) is met
with no dedicated-server compute and no accelerators.

## Churn / resume result

`TestRealModelQwen3ChurnResumeGate` with the local `head` donor as primary
and the remote Linux VPS `head` donor as backup (remote log streamed to the
requester only for the gate's completion-line check):

| Check | Result |
|---|---|
| Kill point | local primary `head` daemon `SIGKILL` during step-2 helper execution |
| Failed-attempt handling | stalled attempt bounded; retried on the VPS backup `head` donor (`Attempts=2`) |
| Kill-to-resume latency | **6.859 s** (<10 s), measured at backup completion log |
| Full request completion | 24.065 s after kill |
| Later steps | steps 3–4 stayed on the backup head donor |
| Output verification | `StepOutputs=[[9707], [9], [2303], [9707]]`; all 36 stage receipts |

## Lab deployment findings fixed during the run

- **Windows ONNX Runtime dependencies:** clean Windows Server cloud spots did
  not have the MSVC runtime that `onnxruntime.dll` imports. Copying the
  matching `vcruntime140.dll`, `vcruntime140_1.dll`, `msvcp140.dll`,
  `msvcp140_1.dll` and `concrt140.dll` next to `onnxruntime.dll` in the
  helper directory made the CPU provider initialize; before that the stage
  helper failed closed and mapped to a donor `cap` error.
- **Relay session reuse across restarts:** restarting a donor with its old
  `relay_ticket`/`session_id` could surface stale relay mailbox state
  (`relaywire: invalid introduce message`). Rotating both on restart fixed
  it; the route announcer withdraws the old hint on graceful shutdown.
- **Private files on Windows:** donor state/envelope files must have a DACL
  without broad principals (the daemon's `securefile` check rejects
  inherited `Users`/`Everyone` access). Creating the donor directories with
  a user-only restricted DACL resolved startup.
- **Cold first stage on Windows:** the first request through a cold Windows
  helper can approach the 5 s stage-attempt timeout; after helper warm-up
  repeated decode steps stayed within budget.

## Limits / still open

- These are administered lab hosts, not ≥4 independent home volunteer
  networks; target-audience network/NAT diversity remains open.
- The two Azure spot VMs are 2-vCPU Windows Server VMs with "spot" cost/lifetime
  behaviour, not representative home GPUs; no accelerator was used.
- Only Qwen3 0.6B `state_len=16`, CPU F32 ONNX slices and 4 decode steps;
  large/DeepSeek-class MoE placement, long-context decode and governed
  GPU-duty/VRAM scheduling remain open.
- The starter-line smoke Vast.ai instance used for a separate model check was
  destroyed after its ingress-bandwidth cost was flagged; Vast was not part
  of this gate.
