# P3f — Real-model cross-host garbage-stage spot-check injection gate

Date: 21 Dec 2026. Spec: [05 Phase 3b](../../05-roadmap-kill-gates.md),
[09 §5.2/§10](../../09-shared-inference-routing.md),
[SPEC §10.3](../../SPEC.md).
Tooling: [infra/onnx/export_qwen3.py](../../infra/onnx/export_qwen3.py).

**Result: pass (real-model cross-host garbage-stage injection detected and
voided).** A stateful Qwen3 0.6B four-step decode ran through nine real
`qm-stage-exec` stage donors with stage spot checks enabled. A separate
alternate donor process on a second host, reached through the deployed
external TLS relay, returned finite same-shape/same-dtype garbage for every
replayed `embed` lease. The audit detected `hidden_state_divergence` on all
four sampled `embed` leases (the entire first four leases of that donor's
new-donor window), voided every audited lease, ignored the replay receipt,
and left the request output and primary receipts intact.

## Lab topology

- **Host A:** test harness hosting the requester and nine warm local stage
  donor sessions for the verified stateful Qwen3 0.6B export (`context_max=16`,
  `state_len=16`, `max_seq=32`, F32 external weights). Each stage executes
  through a fresh Linux `qm-stage-exec` helper with CPU ONNX Runtime 1.22.0
  (single-threaded, Landlock + seccomp confined). Primary stage traffic uses
  a loopback TLS relay inside the harness.
- **Host B:** a separate remote host running a temporary alternate garbage
  donor process. It speaks the same relay-only stage protocol and uses its
  own ephemeral donor key, relay ticket and session ID; it is reached only
  through the deployed external TLS relay.
- **Injection:** the alternate donor runs the pipeline stage protocol but
  returns only a deterministic finite garbage `hidden_00` tensor of shape
  `[1, seq, 1024]` f32 based on the replay input length — never the real
  stage output. The test requires the alternate route to use an HTTPS
  external relay (loopback rejected), the matching signed-style manifest
  digest, and target stage `embed`.
- **Sampling policy:** `StageSpotRuntime` defaults exercised here:
  `LeasePct=2`, `NewDonorLeases=20`, so all first 20 leases per donor are
  audited (the gate's new-donor window).

## Results

`TestRealModelQwen3StageSpotGarbageInjectionGate`:

| Check | Result |
|---|---|
| Primary stateful decode | 4 steps × 9 stages = 36 stage leases with receipts; exact tokens `[9707, 9, 2303, 9707]`, final token `[9707]` |
| Spot jobs scheduled | 36 (all 36 leases fell within each donor's first-20-lease window) |
| Sampled target (`embed`) leases | 4/4 replayed to the remote alternate donor |
| Audit outcomes | `failed=4`, `passed=0`, `dropped=0`, `skipped=0` |
| Detection | every `embed` result: `Outcome=failed`, `Reason=hidden_state_divergence`, `ReplayDonor` = remote garbage donor, `Attempts=1`, `NewDonor=true`, `CheckedTensors=1` |
| Cosine | minimum **-0.005853** (threshold 0.999) |
| Lease voiding | all 4 failed `embed` leases voided via `Ledger.VoidLease` |
| Receipt isolation | garbage replay donor absent from local ledger; primary `embed` donor present |
| Request completion | **4.11 s** local pipeline elapsed (not a capped throughput measurement); tokens and all stage receipts still verified |
| Test runtime | **6.71 s** including model/ONNX Runtime init and remote replay |

The remote alternate donor log recorded four replay sessions served
sequentially; the test log recorded `stage=embed leases=4 failed=4
external_relay=true replay_donor_matched=true min_cosine=-0.005853
request_elapsed=4.11s tokens=[9707]`.

## How to reproduce

1. Build the real stage helper from `daemon` (CGO + ONNX Runtime):

```bash
(cd daemon && CGO_ENABLED=1 go build -o /tmp/qm-stage-exec ./cmd/qm-stage-exec)
```

2. Start a temporary alternate garbage donor on a second host implementing
   the relay-only stage donor protocol for stage `embed`. It must accept
   replay inputs and return a finite `f32` tensor named `hidden_00` with shape
   `[1, seq, 1024]` (garbage values), signed by the donor key named in its
   route entry. Write a temporary route JSON (not committed):

```json
{
  "relay_url": "https://relay.example",
  "relay_ticket": "<fresh relay ticket>",
  "session_id": "<fresh session id>",
  "donor_id": "ed25519:<alternate donor public key>",
  "manifest": "man:<sha256 of stateful descriptor.json>",
  "stage": "embed"
}
```

3. Run the gated test against the stateful export and S9 generation reference:

```bash
(cd daemon && \
  QM_REAL_MODEL_STATEFUL_ONNX_DIR=/path/to/qwen3-onnx-stateful \
  QM_REAL_MODEL_STATEFUL_GENERATION_JSON=/path/to/qwen3-gen-ref.json \
  QM_STAGE_EXECUTOR=/tmp/qm-stage-exec \
  QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so \
  QM_REAL_MODEL_SPOT_GARBAGE_ROUTE_JSON=/path/to/alternate-route.json \
  go test ./cmd/qm-daemon -run TestRealModelQwen3StageSpotGarbageInjectionGate -v)
```

All gated tests skip when their environment variables are unset; normal CI
does not need the model, ONNX Runtime, alternate donor or external relay.

## Limits / still open

- One target stage (`embed`, one float hidden output) and one injection mode
  (finite same-spec garbage). Logits-stage injection and multi-output KV
  garbage are covered only by comparison/runtime tests, not by a cross-host
  real-model run.
- The alternate donor was supplied explicitly through the test's alternate
  route callback; tracker-discovered alternate routes and hostile relay
  behavior are not part of this run.
- This run exercised the new-donor window (all first 20 leases audited);
  established-donor 2% overhead remains measured by
  `TestStageSpotSamplingOverheadStaysUnder5Pct`, not by a long real-model
  established-donor run.
- Real-model cross-host spot-check overhead of ≤5% on established donors,
  target-audience ≥4-home-network diversity, long-context/large-model state
  calibration, real GPU providers and real DeepSeek-class MoE scale remain
  open.
