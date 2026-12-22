# Context, KV-state economics, and optional app-layer inference backlog

Status: planning/backlog note (21 Dec 2026). It does not add a v1/v2 gate or
relax any privacy, relay-only, donor-share cap, receipt or spot-check rule.

## Evidence and problem statement

The stateful Qwen3 0.6B calibration runs (P3h–P3k) show that at longer
contexts the fixed KV state transported by the requester dominates memory and
wire volume:

| `state_len` | KV-state bytes per layer stage per step | Layer stages | Approx. KV state per step |
|---|---|---|---|
| 64 | 2,097,160 B | 7 | ~14 MiB |
| 128 | 4,194,312 B | 7 | ~28 MiB |
| 256 | 8,388,616 B | 7 | ~56 MiB |
| 512 | 16,777,224 B | 7 | ~112 MiB |

That is ~32 KiB of KV state per layer stage per context slot; hidden
activations are much smaller. The requester currently carries every stage's
state in memory, sends it to stage donors each step, and zeroes it on return;
no donor persists state. This keeps the trust model simple but limits
long-context requests, especially on modest requesters and low-share donors.
P3k also showed 2 MiB KV tensors exercising chunked stage framing.

## Worth using/trying sooner (tracked follow-ups after current Phase 3 gates)

1. **KV-state profiling and compact-state experiment.**
   - Measure KV-state bytes vs hidden-activation bytes and their share of
     request latency/bandwidth in capped multi-donor runs.
   - Evaluate lossless wire compression for state tensors through the existing
     manifest `allowed_compression` and per-tensor frame compression hooks
     (currently the Qwen3 descriptors use `none`) before considering lossy
     state representations.
   - If compression is insufficient, prototype an explicitly signed,
     versioned state precision/encoding option (`f16`/`bf16`/quantized) with
     recalibrated hidden/KV/logit tolerances and corresponding spot-check
     comparison rules. Never change state precision silently.
   - Keep requester-carried state, fresh leases per step, in-memory wipe and
     no donor-side persistence; accept only manifest-declared state bindings.
2. **Per-envelope context and state budgets.**
   - Make the trade-off explicit in requester placement/warm-route limits:
     longer context increases requester state memory and per-step wire bytes,
     not just donor compute. Define practical context ceilings per donor and
     requester envelope and fail closed rather than thrashing caps.
   - Research sliding-window/attention-sink or chunked attention variants
     only as explicit model variants with quality evidence; do not claim they
     preserve full-context behaviour without calibration.

## Worth doing later (operator tier or app layer, not core protocol)

1. **Public-prefix KV caching on verified operator mirrors.**
   - Potentially useful for popular public system prompts, documentation or
     boilerplate once several requests share a prefix.
   - Only for public/shared content, never private user prompts; only across
     identical model weights, tokenizer/template, precision, runtime and cache
     layout/version, with signed/digested artifacts and integrity checks.
   - Operator mirrors may seed these caches; ordinary donors should not be
     asked to persist user-derived KV state.

2. **Optional long-document map-reduce/summarization/RAG orchestration.**
   - Build on top of the inference API as an application workflow: split a
     large document into chunks, run extraction/summarization calls, then
     synthesize a bounded result. Useful for huge documents but it is **not**
     equivalent to a larger model context window and should not be described
     as such.
   - Preserve the Shared-mode donor-readable warning, chunk privacy boundaries,
     budget/cost limits, and signed per-stage/per-request receipts.
   - Public indexes can live on operator mirrors; private document RAG should
     stay local/trusted or on user-approved storage, and should not require a
     DHT/Kademlia layer.

3. **Speculative decoding / teacher-assisted aggregation experiments.**
   - Only after profiling shows network versus compute is the bottleneck, and
     preferably in operator/private-network or single-host setups where draft
     and verifier state can be coordinated cheaply.
   - Any operator-tier feature must remain off the free Shared-mode critical
     path and must not create special ranking or control powers.

## Explicitly not adopting for the core network

- **Blanket 5–10% spot-checking:** would fail the ≤5% overhead gate; keep the
  calibrated 2% established sampling, first-20-lease new-donor window and
  targeted/risk-based audits.
- **Direct P2P/QUIC inference paths:** inference stays relay-only so donors
  do not learn requester IPs; direct paths remain limited to tile transfer.
- **DHT/Kademlia discovery:** keep HTTPS trackers/mirrors and signed route
  hints; avoid re-adding the DHT rejected in 06 #6.
- **Untrusted donor-side KV persistence/paging/migration:** KV can leak prompt
  content, depends on runtime/precision/layout, and conflicts with the current
  fresh-lease/in-memory-wipe model.
- **Global reputation/slashing consensus:** floating-point nondeterminism
  makes global slashing unsafe; keep signed receipts, spot checks, lease
  voiding, local denylist updates and opt-in trust labels.
- **Default Mixture-of-Agents/teacher/router orchestration or
  triple-redundant tile execution:** multiplies cost and privacy surface ahead
  of measured need; retry/recompute already handles churn.
