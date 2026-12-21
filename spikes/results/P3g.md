# P3g — Real-model established-donor stage spot-check overhead gate

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (established-donor overhead 2.500% ≤ 5%).** Repeated real
stateful Qwen3 0.6B four-step decode requests drove **60 leases per stage
donor** (15 requests × 4 steps × 9 stage donors = 540 leases), crossing the
20-lease new-donor window for every donor. With the production default stage
spot-check policy (`LeasePct=2`, `NewDonorLeases=20` and the default random
sampler), **9 of 360 established-donor leases** were selected for audit:
**2.500% spot-check overhead**, inside the ≤5% gate. All 180 first-window
leases and all 9 established samples passed the real-tensor replay/compare
path.

## Method

- **Real pipeline:** 9 stage donors for the verified stateful Qwen3 0.6B ONNX
  export (`context_max=16`, `state_len=16`, `max_seq=32`, F32 external
  weights), each running through a real Linux `qm-stage-exec` helper with CPU
  ONNX Runtime 1.22.0 (single-threaded, Landlock + seccomp confined).
- **Workload:** 15 sequential 4-step requests against the same 9 fixed donor
  IDs over a loopback TLS relay inside the test process (unthrottled local
  stage helpers; this is an overhead measurement, not a capped throughput
  run). Every request verified the S9 reference tokens
  `[9707, 9, 2303, 9707]`, nine distinct stage donors per step, and 36
  per-stage leases + dual-signed receipts.
- **Lease accounting:** each request creates 4 leases per donor, so 15
  requests produce **60 leases per donor**. The first 20 leases per donor
  (180 total) form the one-time new-donor window; the remaining 40 leases per
  donor (360 total) are established-donor leases eligible for the 2% policy.
- **Spot-check path:** `audit.StageSpotRuntime` was wired through the real
  pipeline `StageSpot.Submit` path with the default 2% policy and default
  sampler. Its replay callback returned cloned real expected outputs, so
  every sampled check exercised candidate validation, in-memory tensor
  copying, output comparison and the real Qwen3 stage tensor shapes/dtypes
  (the cross-host network replay donor path is separately demonstrated in
  [P3f](P3f.md)).

## Results

`TestRealModelQwen3StageSpotEstablishedOverheadGate`:

| Check | Result |
|---|---|
| Requests / steps | 15 × 4-step stateful decodes; all matched tokens `[9707, 9, 2303, 9707]` |
| Leases per donor | **60** (>20 new-donor window) |
| Total stage leases | **540** (9 donors × 60) |
| New-donor window audits | **180** / 180 (all first 20 leases per donor sampled) |
| Established-donor leases | **360** (leases 21–60 per donor) |
| Established audits | **9** |
| Established overhead | **2.500%** (≤5% gate; default 2% target) |
| Spot runtime stats | `Scheduled=189`, `Passed=189`, `Failed=0`, `Errors=0`, `Dropped=0`, `Skipped=351`, `Queued=0`, `Active=0` |
| Replay comparison | all 189 audited stage leases passed real-tensor comparison (`CheckedTensors>0`, alternate replay donor ID set) |
| Mean request duration | **1.771 s** (local unthrottled loopback pipeline) |
| Gated test runtime | **28.59 s** |

Test log:

```text
Phase 3b established-donor stage spot overhead gate: requests=15 steps=4
leases_per_donor=60 total_leases=540 new_window_audits=180 established_leases=360
established_audits=9 overhead_pct=2.500 stats={Scheduled:189 Passed:189 Failed:0
Errors:0 Dropped:0 Skipped:351 Queued:0 Active:0} mean_request=1.771s
tokens=[9707 9 2303 9707]
--- PASS: TestRealModelQwen3StageSpotEstablishedOverheadGate (28.59s)
```

## How to reproduce

```bash
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/path/to/qwen3-gen-ref.json \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StageSpotEstablishedOverheadGate -v)
```

The test skips when the model/helper environment variables are unset; normal
CI needs neither the model nor ONNX Runtime. The default production stage
spot sampler is used (no deterministic sample override).

## Limits / still open

- One model/export (Qwen3 0.6B stateful ONNX, 9 stages), one test host with
  in-process loopback donors and no governor duty caps; the measured overhead
  is the established-lease audit rate, matching the 2% policy gate, not a
  wall-clock slowdown measurement under capped multi-host load.
- The replay callback used real stage tensor clones for comparison but did
  not include the external alternate-donor network round trip; the cross-host
  relay replay injection path is covered in [P3f](P3f.md).
- The 180 new-donor window audits are a one-time cost per donor (20 leases)
  and are not part of the established-donor percentage.
- Target-audience ≥4-home-network diversity, long-context/large-model state
  calibration, real GPU providers and real DeepSeek-class MoE placement
  remain open.
