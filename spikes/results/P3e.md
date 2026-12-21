# P3e — Multi-donor throughput and churn/resume gate (Qwen3 0.6B stateful pipeline)

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §2.2/§5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: lab pass for the process-level throughput and churn/resume gates,
with target-audience home-network diversity still open.** Under default 10%
volunteer duty envelopes, an 11-donor-process pipeline across two Linux lab
hosts ran repeated 4-step stateful Qwen3 0.6B decode requests through the
tracker-discovered TLS-relay path with correct tokens and per-stage receipts,
measuring **0.107 tokens/s** (37.4 s mean per 4-token request). Hard-killing
the active head donor mid-stage during decode step 2 recovered on an
alternate donor in **6.206 s** (<10 s), stayed on the alternate for steps 3–4,
and produced the exact reference sequence `[9707, 9, 2303, 9707]`.

## Lab topology and duty envelopes

- **Hosts:** two Linux lab machines — host A (12 logical CPUs, ~24 GB RAM)
  and host B (12 logical CPUs, ~64 GB RAM) — connected through the deployed
  project TLS relay. Host B is a separate remote host; no other pipeline
  tests ran during the gate.
- **Donors:** 11 real `qm-daemon` stage donors registered through a temporary
  tracker, serving the verified stateful Qwen3 0.6B 9-stage export (F32
  external weights, `context_max=16`, `state_len=16`, `max_seq=32`):
  - host A (7): `embed`, `layers-00-03`, `layers-04-07`, `layers-08-11`,
    `layers-12-15` reserve, `head`, `head-b`;
  - host B (4): `layers-12-15`, `layers-16-19`, `layers-20-23`,
    `layers-24-27`.
  - Nine distinct stage donors serve each decode step; the two reserve
    donors stay warm as alternates for churn.
- **Envelopes (default volunteer caps on every donor):** CPU duty **10%**
  over a 10 s window with a **250 ms** burst; RAM ceiling **10%** of host
  memory (2.46 GB on host A, 6.72 GB on host B); GPU disabled; Shared mode
  enabled; operator mode disabled. `qm-daemon` runs under `qm-governor`,
  and each stage execution runs in the Linux `qm-stage-exec` helper with
  Landlock + seccomp confinement from P3d and CPU ONNX Runtime 1.22.0
  (single-threaded per helper).
- **Requester:** a fresh requester identity with tracker route discovery
  (`Service.TrackerURLs`), no local model, no fixed routes. Each stage
  attempt carries a metadata checkpoint ref and produces a lease plus
  dual-signed receipt.

The temporary signed catalogue, donor state, tickets and tracker were run
outside the repository and removed after testing.

## Throughput result

Warmup request: 1 × 4-step decode, **37.322 s**. Measured requests: 3 ×
4-step decodes (12 generated tokens, 108 stage executions total):

| Check | Result |
|---|---|
| Request durations | 34.460 s, 39.624 s, 38.120 s |
| Mean / throughput | 37.401 s per 4-token request; **0.107 tokens/s** (9350.3 ms/token) |
| Stage executions | 9 stages × 4 steps × 3 requests = **108**, each with lease + dual-signed receipt |
| Distinct donors | **9** distinct donor IDs serving the pipeline (one per stage; reserve donors idle) |
| Output verification | every request matched S9 reference tokens `[9707, 9, 2303, 9707]`; `StepOutputs` and final token `[9707]` checked |

**Pass line set from this spike:** for this 9-stage Qwen3 0.6B CPU F32 ONNX
export under the default 10% volunteer CPU/RAM envelope, sustained
**≥0.10 tokens/s** with 9 distinct donors and verified tokens/receipts. This
is a constrained CPU-only slice-pipeline baseline, not a full-GPU or
conversational-speed claim.

## Churn / resume result

`TestRealModelQwen3ChurnResumeGate` warmed the pipeline with a 1-step
request, then issued a 4-step stateful decode request and `SIGKILL`ed the
primary `head` donor daemon while its `qm-stage-exec` helper was consuming
CPU for **decode step 2** (after step 1's head stage completed):

| Check | Result |
|---|---|
| Kill point | primary `head` donor `SIGKILL` during step 2 stage execution |
| Failed-attempt handling | requester bounded the stalled attempt, then retried the stage on the warm alternate `head` donor; result `Attempts=2`, different donor ID |
| Kill-to-resume latency | **6.206 s** (alternate donor stage completion minus kill time; gate <10 s) |
| Later decode steps | steps 3–4 stayed on the alternate `head` donor with `Attempts=1` (failed donor excluded even while its cached tracker route remained) |
| Full request completion | 23.416 s after kill (remaining steps under the 10% duty envelopes) |
| Output verification | all 36 stage executions carried leases/receipts; `StepOutputs=[[9707], [9], [2303], [9707]]`, final token `[9707]` |

## Requester fixes required by the gate

- **Bounded stage attempts:** `PipelineRequest.StageAttemptTimeoutMs`
  (default 5 s, bounded by the request deadline; `ErrTimeout` surfaces a
  single-attempt timeout). One attempt context now bounds relay handshake,
  stage offer/accept, input send, compute and output receipt exchange, so a
  killed or unresponsive donor is detected and recomputed on an alternate
  route instead of waiting for the whole pipeline deadline.
- **Dead-donor exclusion across the request:** donors that fail an attempt
  are recorded in `failedDonors` and filtered from both retries and later
  decode steps. Warm-route plans are rebuilt per decode step (including
  fixed-route inputs), so a killed donor whose tracker route is still cached
  is not selected again in steps 3–4.
- **Regression tests:** `TestRequestPipelineSharedStageAttemptTimeoutRetriesStalledDonor`
  (stalled stage donor, timeout, alternate retry and receipts) and
  `TestRequestPipelineSharedExcludesFailedDonorFromLaterDecodeSteps`
  (failed donor is not retried in a later decode step) in
  `internal/sharedrequester/pipeline_test.go`.
- **Gated real-model harness:** `cmd/qm-daemon/real_model_gate_test.go`
  (`TestRealModelQwen3MultiDonorThroughputGate`,
  `TestRealModelQwen3ChurnResumeGate`), skipped unless the `QM_REAL_MODEL_*`
  environment variables are set.

## How to reproduce (lab only)

```bash
# Start a temporary tracker plus donor daemons for the 9-stage stateful export
# with fresh relay tickets/session IDs and the default 10% envelopes; verify
# that all stages are registered in the tracker. Temporary state is not
# committed.
#
# Throughput gate:
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/path/to/qwen3-gen-ref.json \
  QM_REAL_MODEL_TRACKER_URL=https://tracker.example \
  QM_REAL_MODEL_MANIFEST_DIGEST=man:<digest> \
  QM_REAL_MODEL_BENCH_REQUESTS=3 \
  go test ./cmd/qm-daemon -run TestRealModelQwen3MultiDonorThroughputGate -v)
#
# Churn gate (kill the configured primary head donor during step 2):
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/path/to/qwen3-gen-ref.json \
  QM_REAL_MODEL_TRACKER_URL=https://tracker.example \
  QM_REAL_MODEL_MANIFEST_DIGEST=man:<digest> \
  QM_REAL_MODEL_CHURN_PRIMARY_ID=ed25519:<primary> \
  QM_REAL_MODEL_CHURN_PRIMARY_PIDFILE=/run/donor/daemon.pid \
  QM_REAL_MODEL_CHURN_BACKUP_LOG=/run/backup/daemon.log \
  go test ./cmd/qm-daemon -run TestRealModelQwen3ChurnResumeGate -v)
```

The generation reference comes from the S9 oracle:

```bash
/tmp/qm-onnx-llama-ref -model Qwen3-0.6B-Q8_0.gguf -tokens 9707,198,9 \
  -generate-steps 4 -generate-json /tmp/qwen3-gen-ref.json
```

## Limits / still open

- **Target-audience topology:** 11 donor processes on two lab Linux hosts is
  not the same as ≥4 distinct home networks/volunteer machines in one region;
  home NAT, residential uplink loss/jitter, relay mailing and day-30
  retention remain to be measured on the target audience.
- **Model/scale:** Qwen3 0.6B with fixed 16-token context and 9 CPU stages
  only; long-context/large-model KV state and DeepSeek-class MoE real graph/
  placement remain open.
- **Churn scope:** process kill of the primary stage donor with a warm
  alternate on the same host; cross-host churn and relay outage/recovery
  paths are not separately measured in this gate.
- **Stage spot checks:** the gate verified receipts and outputs, not the
  stage-path spot-check overhead/cross-host garbage-injection gate (still
  open).
- The temporary tracker and signed catalogue are not a published catalogue
  release; hosted signed catalogue publication remains open.
