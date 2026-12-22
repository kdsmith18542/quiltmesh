# Shared Inference Routing and Protocol Design

Status: design specification, 18 Dec 2026. Companion to
[SPEC.md](SPEC.md) §8–10, [03-security-and-governor.md](03-security-and-governor.md),
[05-roadmap-kill-gates.md](05-roadmap-kill-gates.md),
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md) and
decisions 06 #30, #32–#34, #38.

Key words MUST, SHOULD, MAY are used as in RFC 2119. This document specifies
how a **Shared mode** request is planned, routed, metered and verified without
requiring the requester to download or run the model locally. Phase 3
protocol, state/padding, relay-session, warm-route and audit primitives plus
loopback-tested whole-model transport/requester/donor drivers and the governed
llama-server token executor are implemented in `internal/sharedproto`,
`internal/sharedflow`, `internal/relaywire`, `internal/warmroute` (with
`qm-route`), `internal/audit`, `internal/sharednet`, `internal/sharednode`,
`internal/sharedrequester`, `internal/infer` and `qm-daemon`; private-network
attestation policy/image verification primitives are in `internal/attest`, the
runtime nonce/session-key attestation handshake and pinned attested relay peer
are in `internal/attested` + `internal/sharednet`, and
operator role-certificate/revocation/possession primitives plus daemon-derived
route labels are implemented in `internal/rolecert`, `qm-sign` and
`qm-daemon`. Signed metadata-only tracker warm-route discovery is wired into
donor announcing and requester route selection. Signed manifest tokenizer
assets (`tokenizer` field, format `hf-tokenizer-json-bpe/0`) are parsed and
cached by `internal/tokenizer` for local requester tokenization and
detokenization; the requester renders the pinned chat template with a bounded
data-only Jinja subset (Qwen3/ChatML coverage), and `POST /api/models/{id}/shared-chat`
plus the app Shared requester chat (with local in-memory placeholder
protect/restore) are wired. Manifest `pipeline` descriptors drive a sequential
pipeline-stage requester path (prompt token IDs -> i64 input tensor -> chained
relay-only stage sessions -> integer output token IDs -> local detokenize)
with per-stage receipts/credit. Shared warm-route hints carry optional donor
role-certificate envelopes and session-bound node-key possession proofs
verified against pinned operator roots/revocations; requester labels are
returned by Shared APIs/app. Seeding tracker announces carry the same optional
role certificate with an announce-bound possession proof, verified by pinned
`qm-tracker` roots/revocations. The pipeline-stage donor runtime boundary is
implemented: `internal/onnx` + `internal/stageexec` + `cmd/qm-stage-exec`
validate signed stage graph/weight slices (multi-input/multi-output) and run
them through CPU ONNX Runtime in a separate process under governor
admission/duty/leases, with `qm-daemon -shared-donor-config` optional `stage`
config, tracker stage hints and real-daemon relay tests. The requester
orchestrates descriptor-driven branching DAGs (single prompt-token root,
single token-output sink, multi-output stages and fan-in joins) over
relay-only stage sessions with per-stage receipts/credit; named tensors use
`tensor_index`/`tensor_count` and chunked frames up to 256 MiB total per side
(including >16 MiB real-daemon and >64 MiB resumable relay payloads).
Per-tensor wire compression uses descriptor-allowlisted `zstd` or `lz4`
frames when smaller and falls back to raw frames otherwise; decompression is
bounded to the exact declared tensor size and receipts always bind raw
uncompressed tensor digests.
Descriptor `experts` groups execute MoE routing: the router stage's signed
integer `routing_tensor` (`top_k` IDs per token) selects covering expert-slice
stages, only selected slices fan out to their distinct donors, unselected
slices are zero-filled for the multi-input combine stage, and malformed/
out-of-range routing fails closed. Stage descriptors may also declare
explicit fixed-shape hidden/KV `states` bindings; the requester carries
those state tensors across `DecodeSteps` (default 1, max 8), zero-initializes
step 1, verifies outputs and wipes state buffers on return. Float f16/bf16/f32
logits sink outputs are decoded requester-side with deterministic temperature/
top-k/top-p/seed sampling (zero temperature = argmax). Real relay/iroh
rendezvous deployment,
advanced route/operator requester UI, real GPU-provider execution (CPU-only
provider policy is enforced fail-closed), long-context/large-model KV-cache
state decode calibration and real DeepSeek-class MoE scale/placement remain
pending. Real Qwen3 0.6B ONNX stage slices with hidden inputs and per-layer
post-RoPE KV outputs were validated against the S9 reference and across a
multi-host relay pipeline ([P3b](spikes/results/P3b.md)); fixed-shape
KV-cache/position state bindings completed 4 greedy decode steps matching the
S9 reference ([P3c](spikes/results/P3c.md)). Under default 10% volunteer
envelopes, an 11-donor-process two-host lab pipeline measured 0.107 tokens/s
for 4-step stateful decode and 6.206 s churn resume
([P3e](spikes/results/P3e.md)). That topology was then widened to five
administered hosts (two Linux, one home-LAN Windows, two Azure cloud Windows spot VMs;
nine distinct primaries plus a backup head) under the same default 10%
envelopes: 0.116 tokens/s for 4-step decode and 6.859 s churn resume on the
remote backup head ([P3n](spikes/results/P3n.md)). Scaling the stateful cache to 64 slots with a
20-token prompt and 4 decode steps matched the S9 reference tokens
`[9, 9707, 198, 9]` across 9 relay donors, with zero unwritten cache tail
([P3h](spikes/results/P3h.md)). A 128-slot cache filled completely by a
125-token prompt plus 4 decode steps also matched S9 `[9, 9707, 198, 9]`
across 9 relay donors ([P3i](spikes/results/P3i.md)). A fully-filled
256-slot cache (254-token prompt + 3 decode steps) matched S9
`[9, 9707, 198]` across 9 relay donors with chunked 1 MiB KV state tensors
([P3j](spikes/results/P3j.md)). A 512-slot cache with a 256-token prompt + 3
decode steps crossed the 256-token boundary and matched S9
`[198, 9, 9707]` across 9 relay donors with chunked 2 MiB KV states
([P3k](spikes/results/P3k.md)). On a Windows 10 host with an NVIDIA GTX
1050 Ti, the ONNX Runtime DirectML provider ran the real 9-stage stateful
pipeline and matched `[9707, 9, 2303, 9707]`, though slower than CPU on the
tiny model, and missing CUDA failed closed
([P3l](spikes/results/P3l.md)). On a Linux RTX 3090 host, ONNX Runtime CUDA
execution passed the same stateful calibration and 4-step relay decode
(tokens `[9707, 9, 2303, 9707]`), also slower than CPU on the tiny stages;
the Landlock stage sandbox currently blocks GPU device initialization, so
the measured CUDA run used the sandbox-free helper path
([P3m](spikes/results/P3m.md)). On Linux the helper
self-confines
with Landlock + seccomp before ONNX Runtime loads (read-only stage/runtime
paths only, no network/writes/child exec/ptrace; [P3d](spikes/results/P3d.md)).

**Implemented Phase 3 primitives (19 Dec 2026, not the Phase 3 gates):**
- `internal/cbor` + `internal/sharedproto`: strict canonical CBOR framing
  (`{v:0,t:<type>,...}`) for all §5 `gen_*`/`stage_*`/`queue_*`/`have` messages,
  bounded control 64 KiB / data 1 MiB frames, fixed-field validation, tensor
  shape/dtype/hash checks, allowlisted numeric `detail_meta`, fixed error codes
  and rejection of unknown/content-smuggling fields without echoing values.
- `internal/sharedflow`: requester/donor whole-model and pipeline state
  machines (direction/mode/lease/expiry/step/chunk sequencing, cancel/terminal
  fail-closed errors, metadata-only snapshots) plus prompt/output/wire padding
  buckets and fixed-cadence token batching (P5 primitives).
- `internal/relaywire`: fresh per-conversation X25519 introduces (canonical
  CBOR, timestamp skew bound), HKDF-SHA256 directional AES-256-GCM frames,
  sequence anti-replay, padded wire buckets, expiry/close handling and
  fail-closed relay-only path policy (direct inference path refused; P4
  transport primitives).
- `internal/audit`: deterministic-CBOR signed denylist records verified
  against pinned auditor keys, bounded 0600 local store with reload
  verification/OnRevoke hook, spot-check scheduling (2% of steps, first 20
  leases full; bounded/compressed ranges), strict CBOR audit requests,
  hidden-state cosine comparison (>=0.999) and a bounded in-memory
  scheduling/replay/auditor loop with metadata-only results and top-k logprob
  divergence checks. Whole-model donor `topk` logprobs are emitted over the
  wire when the executor provides them (`infer.ChatSharedTokensLogprobs` uses
  llama-server logprobs and fails closed to tokens-only when token mapping is
  not exact). Replay runs on a different donor through a fresh conversation
  key/relay session without double-counting ledger credit; failed comparisons
  void that lease locally and errors do not. The daemon enables the loop by
  default (`-shared-spot-checks`, env `QUILTMESH_SHARED_SPOT_CHECKS=0` to
  disable) and exposes counts/results via `GET /api/spot-checks` and
  `/api/status.spotChecks`; pipeline stages with float hidden-state/logit
  outputs are also scheduled for alternate-donor recomputation and cosine
  comparison with transient tensors wiped after replay (`/api/spot-checks`
  `stageStats`/`stageResults`, `/api/status.stageSpotChecks`).
- `internal/update` + `qm-sign release`/`verify-update`: hybrid-signed
  2-of-3 pinned-key releases (all pinned keys for emergency), canonical-payload
  binding, 48 h first-seen delay, per-channel monotonic sequence rollback
  protection and strict 0600 state (never enables Shared mode/caps).
- `internal/warmroute`: whole-model/pipeline route selection (relay-only path,
  fit/TTL/lease checks, distinct/adjacent-donor constraints, bounded warm cache
  with recheck/sweep/drop-on-error, and churn re-planning via `Replan`/
  `Cache.Replan` that excludes failed donors and previous donors of failed
  stages); `qm-route` exposes `plan`/`replan` over strict metadata-only JSON;
  `internal/pipeline`: ONNX stage DAG,
  op-allowlist (including signed descriptor-bound `allowed_contrib_ops`
  covered by the manifest digest), compression, tensor compatibility and MoE
  expert-slice validation; `internal/sharedsession`: composition of state machine + strict
  CBOR messages + encrypted padded relay-only frames; `internal/sharednet`:
  production TLS-only HTTPS opaque-frame relay transport (bounded in-memory
  mailboxes, introduce exchange through the relay, client/relay handlers, plus
  `qm-relay` reference TLS command) and `internal/sharednode`: separate
  requester/donor whole-model and pipeline-stage protocol drivers over that
  link (stage donors support a lease-aware dynamic output tensor executor and
  descriptor-pattern input validation); `internal/onnx`: strict bounded ONNX
  ModelProto/GraphProto validation (known fields only, standard/contrib op
  allowlist equality, forbidden control-flow/subgraph/function/training ops,
  tensor dtype/rank/dim bounds, embedded tensor-size caps, external-data
  references restricted to signed stage weight names and disjoint from
  embedded data); `internal/stageexec`: verified stage file/tensor binding,
  strict stdio helper framing, timeout/output bounds and buffer zeroization;
  `cmd/qm-stage-exec`: separate CPU ONNX Runtime helper with dynamic output
  tensor support and content-free error codes; `internal/sharedrun`:
  in-process two-party harness wiring `warmroute` routes to encrypted
  whole-model and pipeline-stage sessions, padding-bucket/ciphertext checks,
  dual-signed receipt production and ledger application (harness, not a
  network transport); `internal/relayconfig`:
  relay role-cert/revocation validation, retention/privacy metadata and
  relay-vs-compute split-trust/unlinkability checks (`qm-sign
  verify-relay-config`) with runtime daemon relay-URL pinning
  (`-relay-config`); `internal/attest`: client-side private-network image
  policy (threshold update-key signed + transparency-logged image records,
  freshness, expiry/revocation, rollback epochs and session-key/nonce binding
  with a pluggable vendor `ReportVerifier`; `qm-sign image-record`/
  `verify-image-policy`); `internal/attested`: HTTPS nonce-bound attestation
  endpoint with pluggable report issuer, bounded/expiring pending server
  session keys, client policy verification, replay/TLS/redirect refusal and
  `Dial` returning a relay peer only after binding the attested X25519 key
  (`sharednet.PeerConfig.OwnKey`/`ExpectedPeerKey` pinning) so `gen_*`/
  `stage_*` messages run inside the attested encrypted session with no Shared
  fallback; `internal/privacy` wipe helpers + relaywire key zeroization on
  Close.

Daemon-side audit/receipt wiring is implemented: `POST /api/reciprocity/receipts`
collects dual-signed metadata-only receipts into the local ledger,
`POST /api/reciprocity/receipts` plus the donor receipt wallet
(`GET /api/reciprocity/portable`, `POST /api/reciprocity/portable/redeem`,
optional `-portable-issuer`) support earned portable receipt collection and
redemption, and `-auditor-keys`/`-denylist-state` open a pinned-auditor
denylist store with `GET/POST /api/denylist`, atomic bundle import
`POST /api/denylist/bundle`, startup reconciliation and `OnRevoke` lease
voiding so later receipts fail closed.

Remaining: real relay/network deployment (iroh relay/rendezvous integration
and separate-host P4 packet capture/P5 end-to-end acceptance evidence),
advanced route/operator requester UI, private-network vendor quote
parsers/daemon route wiring/attested image deployment, long-context/large-model
KV-cache state decode calibration, real GPU-provider stage runtime,
real-model DeepSeek-class MoE scale/placement and the
Phase 3 spikes/gates. Real Qwen3 0.6B ONNX stage hidden/KV output validation
and tolerance calibration passed ([P3b](spikes/results/P3b.md)), and
stateful KV-cache multi-step decode passed ([P3c](spikes/results/P3c.md)). The
multi-tensor/branching-DAG/MoE-expert-group CPU ONNX stage boundary
(`internal/onnx`, `internal/stageexec`, `cmd/qm-stage-exec`, `sharednode`,
`sharedrequester` and governed `-shared-donor-config` stage mode) is
implemented and relay/loopback-tested with synthetic MoE routing and
real-daemon branch-stage execution.
Production transport/executor/requester wiring now exists at the
loopback-tested level: `internal/sharednet` TLS relay transport,
`internal/sharednode` requester/donor drivers with over-wire signed receipt
exchange, `infer.ChatSharedTokens` (llama-server detokenize/governed
chat/tokenize), `qm-daemon -shared-donor-config` single-session donor wiring
with guard/lease handling, and `POST /api/shared/chat` daemon requester API
with warmroute selection, denylist exclusion, receipt ledger credit and
denylist lease-void checking. In-process P4/P5 primitive tests and loopback TLS network tests are
wired into CI: `internal/sharedrun` drives full encrypted whole-model and
multi-stage pipeline flows over a simulated opaque relay with padded buckets,
decline/error/expiry/direct-path fail-closed cases, ciphertext canary checks,
receipts/ledger application and spot-check assignment; `internal/sharednet` /
`internal/sharednode` drive real loopback TLS sockets with relay ciphertext
canaries and tamper/plain-HTTP/oversize fail-closed behavior;
`infer.sharednetwork_test.go` exercises the full governor + fake llama +
TLS-relay network session, a real two-daemon loopback TLS test exercises
`/api/shared/chat` through donor `-shared-donor-config`, receipt credit and
denylist voiding, and `reciprocity.Ledger.VoidLease` rejects voided-lease
receipts. Linux AMD sysfs aggregate GPU sampling is fallback-only
(no per-process attribution -> fail closed for active donation).

## 1. Scope and invariants

- A **Local inference** request never uses this protocol; Shared mode is an
  explicit user opt-in (06 #33).
- A Shared mode requester needs **no model file** and runs no model locally.
  It receives token outputs (and can display them) while donors hold slices.
- Shared mode has its own chat, which routes to the swarm and, when needed,
  to maintainer nodes (06 #45):
  - **3b pipeline route (the swarm):** models are split into stages/expert
    slices stored on multiple donors; the requester coordinates the
    pipeline. Each slice fits inside its donor's caps (at most 10% of the
    machine's own RAM/VRAM and 10% CPU/GPU time). This is the only route a
    volunteer donor serves: a volunteer never loads a whole model, even one
    it downloaded for Local use.
  - **3a maintainer fallback:** a certified maintainer node (CPU-only, 25%
    CPU/RAM caps) fills a missing pipeline slice or, as a last resort,
    serves a small model whole. A requester accepts a whole-model route only
    with a verified maintainer (boost/premium) role certificate, and
    trackers refuse uncertified whole-model announcements.
- Donors execute only **allowlisted, signed, data-only** model/stage files
  from trusted catalogue manifests (SPEC §4–5). No message can carry code,
  a graph, a script, custom kernels or arbitrary payloads.
- Every requested tensor/token batch runs within the donor's duty-window
  caps, leases and foreground eviction rules (06 #4/#34). A request that does
  not fit memory or budget is declined/queued, never run outside caps.
- Shared mode content is donor-readable and labelled (06 #32). When Shared
  mode claims unlinkability, inference transport MUST be relay-only encrypted
  per [08-privacy-and-data-protection.md](08-privacy-and-data-protection.md)
  §5; direct-path fallback is forbidden for inference traffic. Private
  network mode runs only in attested sessions (SPEC §10.1) and never silently
  falls back to Shared mode.
- Maintainer and (after launch) premium nodes are labelled project servers
  using unique per-node role certificates (12 §2.1), follow the same signed
  manifests, receipts and audit rules, and never gain special
  ranking/control powers; their capacity envelopes are not the volunteer 10%
  caps (maintainers: CPU-only, 25% CPU/RAM).

## 2. Model variants for Shared mode

### 2.1 Whole-model variant (3a, maintainer nodes only)

Uses the existing GGUF manifest (SPEC §2–4). Only a certified maintainer node
serves this variant; a volunteer daemon refuses a whole-model donor
configuration at startup (06 #45). The maintainer MUST have the complete
verified model on local storage under explicit cache/download consent
(06 #28). The maintainer MUST reject a `gen_offer` when the model + KV/activation
headroom exceeds its current memory/VRAM allowance, when the required
context/batch exceeds its schedule, or when its duty budget cannot grant a
lease.

### 2.2 Pipeline stage variant (3b)

A tiler-produced `format: "onnx"` variant (SPEC §10.3) contains:

- stage graph files (op-allowlisted ONNX, no control flow/I/O ops, no custom
  ops outside the signed allowlist) and stage/expert weight files as ordinary
  manifest files/tiles (hashed, signed, verified like any other file);
- stage descriptors mapping stage IDs to graph files, weight files, input/
  output tensor names, dtypes and fixed shapes (plus sequence axes), and
  execution order/edges. The descriptor is part of the signed manifest
  payload (schema bump/known version; unknown descriptor version rejected).
  Optional per-stage `states` bindings (`key`, `kind` `hidden`/`kv`, `input`,
  `output`) mark fixed-shape input/output tensor pairs that carry state
  across decode steps rather than through DAG edges; state payloads are
  bounded to 32 MiB per stage;
- MoE metadata: for expert-parallel layers, stage IDs for attention/shared
  layers and expert groups, the routing tensor entry point
  (`routing_tensor`, an integer router-stage output), optional `top_k`
  expert IDs per token (default 1), expert count per layer, group sizes and
  the combine/aggregate point. The requester selects covering slices from
  the router output, fans out selected slices to their distinct donors and
  supplies zero tensors for unselected slice outputs to the combine stage.
  The manifest fixes the partition; the requester never accepts an arbitrary
  graph from a peer;
- tokenizer/config assets: tokenizer model/template files as small hashed
  manifest files so a requester can tokenize/apply the chat template and
  detokenize locally without downloading model weights (see §9).

**DeepSeek-class MoE slicing.** A model is partitioned by layer ranges
(attention/norm/shared experts) and by expert groups within MoE layers.
Non-MoE tensors are colocated with their layer stage; expert weight tensors
are grouped into slices. Each stage/slice MUST fit the target donor's RAM/VRAM
cap with KV/activation headroom (start target around 1 GiB or smaller where
caps require; calibrate in Phase 3 spikes). Every token visits the layer
stages and only the top-k selected expert slices per MoE layer; the requester
(or a designated combiner stage) combines expert outputs into the hidden
state. A slice that cannot be hosted within the smallest target envelope is
split further or marked boost/operator-only. No donor stores the whole
DeepSeek model for 3b; a 3a owner of the whole model can serve it only if its
envelope fits.

**Duty-window execution.** A donor advertises a coarse shared-mode envelope
(availability, memory allowance, max context, max batch, window/burst
schedule), never a hardware fingerprint in public discovery. It schedules
preemptible steps: per-step compute is chunked (prompt prefill batches and
decode steps), a duty token bucket meters GPU time and CPU quota, and the
lease heartbeat can pause/stop work immediately. Safety limits: max
prompt/steps/tensor bytes; reject or backpressure if activation tensors or
KV state would exceed memory cap.

## 3. Warm routes and placement

A **warm route** is a cached, requester-owned plan that maps a signed model's
stages/slices to donor session endpoints (through relays; the entry carries
the relay URL/ticket and optional per-session `sessionId`) that already have
the stage files loaded or locally cached, with live leases and pre-warmed
connections. There is no central scheduler.

1. **Catalogue:** requester verifies manifest + log proof + trust policy.
2. **Tokenizer:** requester obtains/verifies tiny tokenizer assets from
   allowlisted HTTPS/mirror (or uses already-cached copies) and tokenizes
   locally; no model weights are downloaded. Implemented signed schema:
   manifest `tokenizer` is `{format:"hf-tokenizer-json-bpe/0",
   tokenizer_path, template_path, template_hash, files:[...]}` where files are
   hashed model-style assets (bounded total 64 MiB, HTTPS sources under the
   catalogue allowlist), `template_hash` is `sha256:<hex>` over the
   `chat_template` string in `tokenizer_config.json`, and assets are cached
   content-addressed under `<state-dir>/tokenizer-cache` (0700/0600). The
   requester verifies file sizes/hashes and template hash before use; the
   daemon's `POST /api/models/{id}/shared-chat` renders the pinned
   `chat_template` with a bounded data-only Jinja subset (loops/conditionals,
   namespace variables, slicing, safe string methods, `length`/`tojson` and
   related filters; Qwen3/ChatML templates covered, unsupported constructs
   fail closed), tokenizes the rendered transcript, and detokenizes reply
   tokens locally. `enableThinking` is passed as an explicit template variable
   (default false). If the signed manifest carries a `pipeline` descriptor,
   the same endpoint uses the sequential stage requester: the first stage
   accepts an `i64` token-ID tensor (one dynamic sequence axis, fixed dims 1)
   and the final stage returns integer token IDs (rank/shape validated against
   the descriptor); each stage uses relay-only `stage_*` messages, distinct
   donors and per-stage receipts/credit. The daemon can also serve one such
   signed stage as a donor through `qm-daemon -shared-donor-config` with a
   `stage` field, `-stage-executor` and optional `-stage-onnxruntime`: the
   helper validates the graph against the stage descriptor and keeps a warm
   `qm-stage-exec` process with a bounded LRU cache (up to 4) of CPU ONNX
   Runtime sessions keyed by graph/input-output/op/weight policy, while
   re-validating signed files and graph policy before every execution;
   named multi-input/multi-output tensors and descriptor-driven branching
   DAGs (one prompt root, one token sink, multi-output stages, fan-in joins)
   are supported, and the helper is killed/restarted on error/timeout or
   daemon shutdown. MoE expert groups remain unsupported/fail closed; stage
   tensors up to 256 MiB per side support bounded chunk streams and resumable
   continuation across preempted attempts; sink outputs may be integer token tensors or
   float f16/bf16/f32 logits (last dimension is vocab) decoded requester-side
   with deterministic temperature/top-k/top-p/seed sampling (zero
   temperature = greedy). Stage config and helper requests enforce an
   explicit CPU-only execution-provider policy and reject any GPU/accelerator
   provider before graph/runtime use (real GPU provider execution remains
   unsupported). If tokenizer assets are unavailable the requester fails
   closed.
3. **Availability:** stage availability comes from index/tracker/rendezvous
   hints (manifest-scoped tickets with optional stage IDs/capability
   classes), LAN/local hints (only if Shared mode enabled) and peer exchange.
   No prompt content or request ID is placed in public tracker/index data.
   The tracker HTTP format (`/v0/routes/announce`, `/v0/routes/withdraw`,
   `/v0/routes`) uses strict metadata-only donor-signed hints with manifest,
   stage, donor node id, relay URL/ticket, per-session `session_id`, coarse
   capability class, admission bounds, optional telemetry and short expiry;
   donors withdraw hints when Shared mode is disabled or the session ends, and
   clients re-verify signatures/expiry independently of the tracker.
   Requesters configured with a pinned relay-operator config
   (`qm-daemon -relay-config` + operator roots) additionally require the
   selected relay URL to match a configured relay whose role certificate,
   revocations and expiry revalidate at request time; unlisted/invalid relays
   fail closed as no route. Iroh rendezvous transport and multi-relay ticket
   rotation remain open.
4. **Plan:** the requester selects one 3a donor (if it fits) or builds a 3b
   pipeline in stage DAG order. Placement prefers:
   - donor memory/context fit and live warm cache;
   - measured low RTT/bandwidth and same-region paths;
   - multiple independent donors (no single donor holds all slices, no donor
     holds two neighbouring stages when avoidable in Shared mode);
   - relay path availability that satisfies 08 §5 (fail closed if absent).
5. **Warm-up:** issue short probes/offers with deadlines to verify leases,
   duty budget and relay paths; cache route entries with short TTL and drop on
   error/lease expiry. Warm routes are hints only; every request rechecks
   consent, manifest, caps and leases.
6. **Execution:** stream steps through the route. On churn, the requester
   re-plans affected stages and retries within deadline; late/duplicate
   outputs from cancelled leases MUST be ignored by lease ID/step.
7. **Completion:** collect signed receipts, run/queue spot checks, release
   leases and update local priority ledger. No donor activity log contains
   prompt/answer content (08 §6).

## 4. Queue and fairness

- Donors publish coarse availability; requesters choose among donors without
  a global central queue. When a chosen donor/route is saturated, the
  requester can wait in that donor's short lease queue (`queue_join`) or try
  another warm route.
- `queue_pos` returns advisory position/estimate with a TTL; positions are
  not guarantees. Queue entries expire if the requester disconnects.
- Priority MAY use contribution receipts/credits, including blind-token
  spending in Shared mode (08 §5). Priority MUST NOT require a stable
  account/device key in the conversation, and missing credits never blocks a
  free Shared mode request; it only affects queue position within fair-use
  limits.
- Per-node rate limits, per-conversation max tokens/deadline, and global
  fair-use budgets are enforced at the donor/operator. Burst tolerance is
  bounded by the duty bucket (06 #34).
- **Runtime queue implementation (`sharednode` + daemon):** the donor
  `QueueController` bounds total entries (`max_entries`), per-session entries
  (`max_per_session`), active/ready reservations (`max_active`), entry
  deadline (`max_wait_ms`), ready-offer reservation (`ready_timeout_ms`), and
  optional sliding-window admissions (`rate_limit` per `rate_window_ms`).
  `queue_join` enqueues metadata only, `queue_pos` reports advisory
  position/ETA/expiry (0/0 when a reservation is ready), and `queue_leave`
  removes queued/ready entries. Priority ranks come from an optional
  `PriorityVerifier` hook (invalid supplied proofs fail closed; absent proofs
  are never blocked), with fair round-robin across equal-priority sessions.
  Offers without a matching ready queue entry are declined while queue mode
  is enabled. The daemon configures the controller via a strict optional
  `queue` object in `-shared-donor-config` JSON and can join donor queues
  before offers with `-shared-request-queue`. Blind-token issuance/redemption
  remains pending.

## 5. Wire messages

All messages use SPEC §8 deterministic CBOR framing (`{v:0, t:<type>, ...}`),
max 64 KiB control frames and ≤1 MiB tensor/token data frames plus proof or
length framing. Every request has a random `req` ID; every accepted work
grant has a `lease` ID signed/scoped to the donor session. Unknown `t`,
unknown schema version, invalid sizes/hashes/shapes or missing authorization
closes the stream with an error code. Message IDs are local to the
connection/session; they are not stable node/account identifiers.

### 5.1 Common fields

- `v`: protocol version (0).
- `man`: manifest digest (`man:<hex>`).
- `req`: requester-generated random request ID (not a stable identity).
- `lease`: opaque donor-granted lease ID.
- `deadline`: remaining milliseconds (bounded, capped by donor).
- `budget`: donor-side coarse schedule hint (`window_ms`, `max_burst_ms`;
  no hardware fingerprint).
- `session`: per-conversation key/session reference; in Shared mode the
  transport is relay-only and encrypted to the session key.

Error payloads use `{ code, detail_meta }`: codes include `busy`, `cap`,
`not_shared`, `unsupported_model`, `unsupported_op`, `privacy_mismatch`,
`memory_exceeded`, `context_exceeded`, `rate_limited`, `lease_expired`,
`timeout`, `cancelled`, `bad_tensor`, `bad_proof`, `relay_required`.
`detail_meta` MUST NOT contain prompt/answer content or tensor values.

### 5.2 Whole-model generation (3a)

- `gen_offer` (requester→donor): `man`, `req`, `max_tokens`, `deadline`,
  `sampling` (temperature/top-p/top-k/seed as fixed fields), `max_context`,
  `session`, `relay_ticket`, `input_digest` if resuming/replaying? No prompt
  text in headers; prompt tokens/input follow after accept.
- `gen_accept` (donor→requester): `lease`, `max_tokens`, `context_limit`,
  `budget`, `donor_caps_class` (coarse), `expires_ms`, `sampling_echo`.
  `expires_ms` is the lease for the whole session (there is no renewal
  message), not the donor's local governor lease; the daemon grants 60 s,
  the most a flow machine accepts. The same holds for `stage_accept`.
- `gen_decline` (donor→requester): `reason` (one of the error codes; no
  content).
- `gen_input` (requester→donor): `lease`, `tokens` (token IDs + template
  hash/version fixed by manifest), `sampling_seed`, optional grammar/tool
  schema from manifest allowlist; split into `gen_input_chunk` frames with
  total-byte cap if needed. Donor validates tokenizer/template hash and
  context limit; rejects with content-free error.
- `gen_output` (donor→requester): `lease`, `step_range` `[from,to)`, `tokens`
  (IDs), optional `topk` logprobs at sampled steps for spot checks, `done`,
  `receipt_digest`/receipt when done, and `out_len` (done frame only): the
  real output token count. A frame's `tokens` may hold more slots than
  its step range: the first `to − from` are real and the rest are filler
  token 0, and a frame with an empty step range (`from = to`) is all
  filler. Step ranges, `out_len` and receipts count real tokens only.
  The donor streams: frame *i* leaves at `t_input + i × cadence`
  (default 50 ms, absolute schedule), starting as soon as `gen_input`
  arrives, and carries exactly B token slots (the configured batch, at
  least 8): the tokens generated since the last frame, up to B, then
  filler. Tokens generated faster than B per beat queue for later frames.
  Once generation has finished and its tokens are sent, filler frames
  continue until the frame count is a power of two; that frame is `done`.
  The count is capped at Fmax, the largest power of two with
  Fmax × cadence ≤ the offer's `deadline` − 5 s (at most 1024, at least 1); at Fmax
  the donor stops generation and ends with the tokens sent. A deadline
  under 8.2 s (less than 3.2 s of stream after the margin) is refused: the
  requester rejects it before sending anything and a donor declines such an
  offer with `timeout`. The requester's deadline bounds getting the input to
  the donor; the stream then has its own budget of Fmax beats plus the
  margin, so a queue wait cannot cut it off. The executor takes each
  token's id from llama-server's per-token logprobs and checks their count
  against the server's reported generated-token count; text without ids,
  or a count mismatch, fails the request. Top-k on/off
  and its width k are fixed before frame 0; a step whose top-k the
  executor cannot supply goes without it. Every frame is sealed padded to
  the size of the largest possible frame for B slots and k, so frame size
  does not depend on what a frame holds. Time to the first frame, frame
  size and spacing reveal nothing about the prompt or output; the frame
  count reveals only the power-of-two bucket of how many beats generation
  and sending took. After
  each frame but the last, the donor checks the relay once without
  waiting, on the same connection as the uploads, and stops on
  `gen_cancel`; a requester that gives up sends `gen_cancel`, and a donor
  cancelled mid-stream sends `gen_error` `cancelled`. An executor failure
  after frame 0 ends the stream with `gen_error` and no receipt. The
  requester rejects a changed slot count, fewer than 8 slots, non-zero
  filler, a step gap, top-k outside a frame's real steps, a frame count
  that is not a power of two or exceeds Fmax, and an `out_len` that differs
  from the real total or exceeds the granted `max_tokens`.
- `gen_cancel` (both): `lease`, `reason` (`user_cancel`, `timeout`,
  `foreground`, `cap`, `relay_lost`). Donor stops work promptly at next
  preemptible boundary and emits no further tokens for the lease.
- `gen_error` (donor→requester): `lease`, `code` from §5.1.

### 5.3 Pipeline stage execution (3b)

- `stage_offer` (requester→donor): `man`, `stage`, `req`, `max_steps`,
  `deadline`, `input_spec_digest`, `output_spec_digest`, `context_len`,
  `batch`, `session`, `relay_ticket`, optional `checkpoint_ref`, optional
  `resume_tensor`/`resume_offset` for continuing a preempted output stream at
  a tensor/chunk boundary, and optional `compression` (`none`/`zstd`/`lz4`)
  negotiated from the signed descriptor allowlist.
- `stage_accept`: `lease`, `stage`, `max_batch`, `deadline`, `budget`,
  `tensor_spec_echo`, `expires_ms`.
- `stage_decline`: `reason` code.
- `stage_input` / `stage_input_chunk` (requester→donor): `lease`, `step`,
  `tensor_spec` (dtype/shape fixed by manifest), `data` (length-framed,
  hashed; compression algorithm only if listed in manifest allowlist and
  matching the offer), optional per-sequence positions/attention mask; total
  raw bytes MUST match declared bounds. Senders compress a tensor only when
  the compressed frame is strictly smaller, otherwise they emit raw frames;
  receivers expand with an exact expected-size bound and reject oversized,
  tampered, malformed or mismatched-codec compressed data. For MoE expert stages, includes routing metadata
  (expert IDs/top-k indices) fixed by manifest shapes.
- `stage_output` / `stage_output_chunk` (donor→requester): `lease`, `step`,
  `tensor_spec`, `data`, `sha256` or tensor digest, optional top-k logprobs
  for spot checks on logits stages, `done` for that step/range. A float
  sink output is sampled requester-side with deterministic temperature/top-k/
  top-p/seed rules; non-finite NaN/all-masked logits fail closed. The
  requester verifies dtype/shape/bytes/hash before use; invalid output
  declines lease and drops donor.
- `stage_cancel` / `stage_error`: as `gen_cancel` / `gen_error`.
- Sequence/KV handling: stage leases carry an optional metadata-only
  `checkpoint_ref`. Implemented requester behavior derives a bounded
  `ckpt:<sha256>` input/output checkpoint reference from verified stage
  tensor metadata/data hashes, includes it in `stage_offer` and
  `PipelineStageResult`, and on donor transport/protocol/output failure
  retries the stage (`MaxAttempts`, default 2, max 4) on another distinct
  route within the request deadline, reusing the same input checkpoint ref
  and recomputing from the last confirmed completed stages; receipts are
  applied only for successful attempts. Each attempt is bounded by
  `StageAttemptTimeoutMs` (default 5 s, capped by the request deadline) over
  handshake, stage offer/accept, input transport, compute and output/receipt
  receive, so a killed or stalled donor fails over instead of waiting for the
  whole pipeline deadline. Failed donors are excluded from retries and later
  decode steps in the same request, and the warm-route plan is rebuilt per
  decode step. The requester keeps prompt/output
  token IDs and rank-ordered checkpoint refs in memory. Explicit fixed-shape
  hidden/KV `states` bindings are transported as ordinary named stage input/
  output tensors on every step: the requester zero-initializes state on
  decode step 1, validates output specs/digests, carries each binding output
  into the same binding input on the next step, feeds the previous sink
  output's last token into the root token input for steps > 1, and zeroes
  in-memory state buffers when the request returns. Each decode step uses a
  fresh stage lease/session; state is never persisted or migrated donor-side
  (no disk state, no donor KV cache retention/migration), MoE expert-group
  stages with state bindings are rejected. Real Qwen3 0.6B stateful KV-cache
  decode with fixed-shape state bindings passed 4 greedy steps against the
  S9 reference (P3c); a larger 64-slot cache (`state_len=64`, 20-token prompt,
  positions through 22) also matched the S9 reference `[9, 9707, 198, 9]` with
  zero unwritten tail slots (P3h). A 128-slot state cache filled across
  positions 0–127 (125-token prompt + 4 decode steps) also matched S9
  `[9, 9707, 198, 9]` across 9 distinct relay donors, with the production
  90 s protocol lease required for the ~72 MiB `head` logits output (P3i).
  A 256-slot cache filled across positions 0–255 (254-token prompt + 3
  decode steps) matched S9 `[9, 9707, 198]` across 9 distinct relay donors;
  the longer-context logprob max delta calibrated to 0.20 for `seq > 128`
  while hidden/KV/mean bounds stayed unchanged (P3j). A 512-slot cache with
  a 256-token prompt + 3 decode steps crossed the 256-token boundary
  (positions 0–257) and matched S9 `[198, 9, 9707]` across 9 relay donors
  with chunked 2 MiB KV states; the max logprob delta calibrated to 0.30 at
  `seq >= 256` on a low-probability tail token while hidden/KV/mean/top-1
  bounds stayed unchanged (P3k). On a Windows 10 host with an NVIDIA GTX
  1050 Ti, the ONNX Runtime DirectML provider ran the real stateful pipeline
  and 4-step relay decode matching `[9707, 9, 2303, 9707]`, slower than CPU
  on the tiny model; missing CUDA failed closed (P3l). Longer-context/large-model
  state calibration remains open. Recompute is the default on churn.
- Chunked tensor continuation: stage tensors may total up to 256 MiB per side
  with ≤1 MiB wire frames. If a stream is interrupted/preempted after verified
  chunks, the requester retains only the in-memory partial output (zeroed on
  success/abandon) and retries on an alternate donor with `resume_tensor`/
  `resume_offset`; the new donor recomputes the full output but sends only the
  remaining chunk stream (local chunk sequence restarts at 0). The requester
  merges prefix+remainder and the over-wire receipt validation binds the
  merged full output to the donor's full output hash, so inconsistent
  continuation fails closed. Relay 429 mailbox-full responses are bounded
  back-pressure retries rather than dropped frames; donor output buffers are
  zeroed on send failure. Completing tensors >64 MiB and mid-tensor
  continuation are covered by real TLS relay tests.

### 5.3.1 Embedding class (post-v2, 06 #44)

Message set (`sharedproto` validation; donor runtime in `sharednode`,
daemon wiring via `-shared-donor-config` `mode: "embedding"` and
`POST /api/shared/embeddings` / `POST /api/models/{id}/shared-embeddings`).
One forward per request; **no sampling, no token stream, no top-k**.
Vectors ride in a sealed tensor payload (stage-style), not in these headers.

- `embed_offer` (requester→donor): `man`, `req`, `session`, `relay_ticket`,
  `max_context`, `deadline`, optional `input_digest`. MUST NOT carry
  `sampling`/`max_tokens`/`step_range`/`tokens`/`topk`.
- `embed_input` (requester→donor): `lease`, `template_hash`, `tokens`.
- `embed_output` (donor→requester): `lease`, `done`, `out_len` (vector dim
  on the done frame), optional `receipt_digest`. MUST NOT carry token
  stream fields.

Padding: the vector is one tensor sealed to the worst-case size for
`output_dim` and the request batch (08 §5 / P5) — the payload is exactly
`output_dim * 4` bytes per request so frame size does not track input
length. Donor-readable warning must cover embedding work (vectors
reveal topic/similarity). Spot check: alternate-donor re-embed,
cosine ≥ 0.999 (Q8_0 tolerance from S9). Receipts stay metadata-only —
no vectors.

### 5.4 Queue and discovery hints

- `queue_join` (requester→donor): `man`, `req`, `stage`/whole, `deadline`,
  optional anonymous priority proof (blind token), `max_tokens`, `session`.
- `queue_pos` (donor→requester): `req`, `position` (advisory), `eta_ms`
  (advisory), `expires_ms`; no chat content.
- `queue_leave`: `req`.

**Runtime handling (implemented in `sharednode`/`qm-daemon`):** donors with
queue mode enabled validate the manifest/stage-bound `queue_join`, reply
with bounded `queue_pos` updates until a ready reservation (`position:0`)
is granted, accept the requester's offer only for that matching request id
while reserving one active slot, and release/re-plan on completion,
`queue_leave`, expiry or cancellation. Requesters wait for `queue_pos`
position 0 before sending the offer and send best-effort `queue_leave` on
cancellation.
- `stage_have`/`have` announcements and tracker/index records carry only
  public model/stage IDs, capability classes, relay tickets/URLs and optional
  donor session IDs; no prompt, request ID or user identity. No stable
  requester identity appears in a Shared mode conversation request.

### 5.5 Receipts, spot checks, denylist

**Over-wire receipt exchange (implemented in `sharednode`/`sharedproto`):**
after the final output completes, a requester-signed deterministic-CBOR
receipt proposal (`TypeReceipt`, bounded ≤32 KiB, accepted only after
completion and at most twice per party) is sent over the encrypted session;
the donor verifies the receipt fields against its actual input/output/lease,
countersigns with its node key and returns the dual-signed receipt
(`reciprocity.SignedReceipt`) in the reverse `TypeReceipt`. The requester
verifies and applies inbound credit with `Ledger.ApplyAsRequester` using its
ephemeral conversation key; the donor records outbound visibility in its local
ledger. Rejection sends a content-free invalid receipt response and closes
the flow; denylisted leases remain voided and rejected.

- **Receipt:** deterministic CBOR map signed by both parties (identity,
  credit weighting, pairwise ledger and blind-token rules:
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md)):
  `{v, man, stage (or whole), lease, steps:[from,to], in_hash, out_hash,
  requester (conversation key), donor (donor node key), start, end}`.
  `in_hash`/`out_hash` are hashes of token/tensor frames/state (never raw
  content). Receipts prove agreement, not correctness; they contain no prompt
  text.
- **Spot checks:** auditors re-run assigned steps/leases (2% of steps, 100%
  of a new donor's first 20 leases) using the manifest/tokenizer and compare
  fp16 hidden states/logits/top-k logprobs: cosine ≥0.999 for hidden states
  (starting value) and bounded divergence for sampled logits. Requests carry
  `{lease/steps, replay inputs by digest or withheld requester data,
  comparison result}`; audit requests are indistinguishable at the
  transport level (same keys, relay path, sizes/timing) per SPEC §10.2.
- **Runtime spot-check loop (implemented in `internal/audit` + daemon):**
  completed whole-model leases with donor `topk` logprobs are scheduled using
  the per-donor lease counter and policy (first 20 leases full, later leases
  2% sampled, bounded/compressed ranges). The bounded in-memory queue keeps
  metadata plus withheld prompt tokens/expected top-k only until replay, wipes
  those slices on completion/close, and never logs/persists them. Replay
  selects a different donor route (excluding the original donor), uses a fresh
  ephemeral conversation key and normal relay-only offer/input/output flow
  (indistinguishable at transport level), and verifies the receipt without
  applying duplicate ledger credit. Comparison requires every assigned step's
  top-1 token to match, all expected top-k tokens to be present, and logprob
  deltas within the bounded tolerance (default 0.05 fixed-point); missing
  top-k/replay data fails closed. Results are metadata-only; a failed
  comparison calls `Ledger.VoidLease` for the audited lease, while replay
  errors (timeout/no alternate donor) are counted separately and do not void
  the lease. `qm-daemon` wires replay through tracker/explicit route
  discovery, adds metadata-only activity events (`spot_check`), and exposes
  `GET /api/spot-checks` plus `/api/status.spotChecks`.
  Pipeline stage hidden-state/logit spot checks are also implemented
  (`audit.StageSpotRuntime` + `sharedrequester.ReplayStageSpot`): completed
  stages with float outputs are sampled per donor lease (first 20 leases
  audited, later leases 2% by default), inputs/expected outputs are copied
  only into bounded in-memory queues and wiped after replay/close, replay
  selects an alternate relay-only donor with a fresh ephemeral key and
  ignores the replay receipt (no double credit), float outputs require
  finite nonzero vectors with cosine >=0.999 while non-float outputs require
  exact equality, mismatches void the audited lease (`Ledger.VoidLease`) and
  emit metadata-only activity (`stage_spot_check`) and API
  `stageStats`/`stageResults` plus `/api/status.stageSpotChecks`. Stage-path
  sampling overhead (2% established leases; first 20 leases per donor) and
  garbage-donor catch within the new-donor window are covered by
  `TestStageSpotSamplingOverheadStaysUnder5Pct` and
  `TestStageSpotCatchesGarbageDonorWithinNewDonorWindow`; a real-model
  cross-host injection run replayed Qwen3 0.6B `embed` leases to a separate
  garbage donor on a second host through the external TLS relay and caught
  all four with `hidden_state_divergence`, voiding each lease
  ([P3f](spikes/results/P3f.md)). Established-donor real-model overhead with
  the default 2% sampler was measured at 2.500% over 360 post-window leases
  (60 leases per donor across 15 stateful decode requests; ≤5% gate) in
  [P3g](spikes/results/P3g.md). External denylist publication/distribution
  channel deployment remains open.
- **Denylist:** auditors the user follows publish deterministic CBOR
  `{ v, donor, lease, reason, evidence_hash, time }` signed by the auditor
  (canonical publication bundles via `qm-sign denylist-bundle` /
  `verify-denylist-bundle` and atomic daemon `POST /api/denylist/bundle`);
  receipts for that lease are voided locally. No fraud proofs/slashing —
  floating-point kernels differ across GPUs; repeated/scripted failures lead
  to local denylist trust updates, not automatic global consensus.
- **Canary audits:** Shared mode canary prompts carry unique fake secrets;
  disclosure triggers denylist/deterrence per 08 §5/§6.

## 6. State machines

**Requester whole-model:**
`verify manifest/tokenizer → choose donor/relay → gen_offer → accept/decline
→ (queue_join/pos if busy) → gen_input → receive gen_output steps →
gen_cancel if needed → collect receipt → spot-check queue → release lease`.

**Requester pipeline:**
`verify manifest/tokenizer → build stage DAG → discover warm stage slices →
plan relay-only route → parallel offers/leases → step loop:
  tokenize/embed input → stage_input to first/needed stages → collect/verify
  outputs → route/combine (MoE) → next stage → stream ready tokens locally →
  on error/cancel: preempt/stop leases, re-plan/recompute → receipts/audits`.

**Donor:**
`advertise coarse capability (if opted in) → validate offer/manifest/trust/
privacy/envelope → grant lease/queue position → meter duty bucket & memory →
execute preemptible frames → verify input hashes/shapes → emit outputs →
preempt on lease/foreground/cap/cancel → sign receipts → wipe session state`.

Illegal transitions (e.g., a donor emitting output for an expired/cancelled
lease or a requester accepting a tensor with wrong shape/hash) MUST close
the session with a content-free error and not count receipts.

## 7. Performance, capacity and DeepSeek realism

- **Whole-model 3a** is the fast/simple path for models that fit one donor
  envelope (or operator node). Volunteer timing must be measured under
  default caps (06 #34); operator boost/premium nodes carry conversational
  targets (first token ≤10 s, ≥10 tok/s for 7–8B at p75; 05 Phase 3a).
- **Pipeline 3b** adds per-step stage hops and activation traffic. Each hop
  carries hidden-state/tensor frames; per-tensor `zstd`/`lz4` wire compression
  is implemented for manifest-allowlisted codecs with raw fallback when not
  smaller; padding/cadence per 08 §5. Microbatching and filling
  pipeline bubbles are required to approach usable throughput.
- **DeepSeek-class MoE:** start with DeepSeek distills/smaller MoE to validate
  stage protocol, routing and warm routes. Full 671B-class MoE has huge
  active-parameter bandwidth and per-token all-to-all expert traffic; on home
  connections with 10% caps expect low throughput/high latency. Prove it first
  on co-located high-bandwidth boost nodes, then extend volunteer slices only
  where measured bandwidth/latency targets are met. Stage sizes must respect
  per-donor memory caps; no stage spills over the cap.
- **Relay cost:** Shared mode relay-only inference traffic (08 §5) adds relay
  bandwidth/latency and requires relay capacity separate from tile relays;
  cap per-request tokens/rate and measure cost per 1k tokens. Operator relays
  may be funded by boost/premium revenue (04/06 #31).

## 8. Failure, abuse and privacy requirements

- **Fail closed:** missing relay path, failed manifest/trust check, bad
  tensor/hash, insufficient memory/budget, expired lease, or policy violation
  declines/queues; never silently switch to a direct path, to Shared mode from
  private mode, or over cap.
- **Prompt-free:** logs/errors/receipts/queue entries/telemetry MUST obey 08
  §6 (metadata allowlist only). Donor UI never shows content; crash/core/swap
  and memory-wipe rules apply.
- **No content in public discovery:** trackers/indexes see model/stage IDs,
  tickets and coarse capabilities only; no prompts, request IDs, stable user
  identity or inference output.
- **Abuse:** per-node rate limits, max context/tokens/deadline, request
  budgets, spot checks, denylist, contributor content-category opt-ins and
  abuse-report path on every Shared answer (06 #10/#29).
- **Operator/boost labeling and identity:** project and third-party
  boost/premium/relay nodes use unique per-node role certificates signed by a
  pinned project/operator root (12 §2.1) with role, privacy class, coarse
  capabilities, expiry and revocation reference; clients verify the chain
  and fail closed on unknown/expired/revoked roles. The daemon derives
  separate labels for operator provenance, content readability (maintainer-
  run never implies private) and verification from the actual route,
  certificate and attestation. Operator labels never grant special ranking,
  moderation or control powers; free Shared mode must work with all operator
  nodes off (06 #31), and premium/billing entitlements stay separate from
  role certificates and conversations. The daemon currently derives these
  labels from configured verified route certificates/revocations via
  `rolecert.RouteVerifier`/`RouteLabeler` and exposes them in `/api/status` and
  Local chat SSE. Shared warm-route hints bind optional operator certificates
  to the donor node key with a session-bound possession proof; requesters
  verify them against pinned roots/revocations (`RouteVerifier.VerifyRouteOperator`),
  reject relay roles on compute routes and derive per-route labels returned
  by `/api/shared/chat` and `/api/models/{id}/shared-chat` (invalid/untrusted
  credentials fall back to ordinary-donor labels). Seeding tracker announces
  bind an optional role certificate with an announce-scoped possession proof
  over manifest/relay/have/timestamp plus canonical ticket and certificate
  digests; daemons attach only locally verified certificates matching their
  node key, and `qm-tracker -operator-roots/-operator-revocation` verifies
  pinned trust, revocations and possession (plain ordinary-donor announces
  remain accepted).

## 9. Open design items

These need resolution/documentation during Phase 3 spikes or follow-up
specs:

1. **Tokenizer/config asset schema** in the manifest (`tokenizer` file list,
   template/version hashes) and exact client flow when assets are missing.
   The v0 `hf-tokenizer-json-bpe/0` signed schema, verified asset cache,
   local byte-level BPE encode/decode, template hash check, bounded
   chat-template rendering (Qwen3 fixture plus ChatML-style templates) and
   fail-closed missing-assets flow are implemented. The sequential pipeline
   requester tokenizer/token-tensor path uses the same signed assets with an
   optional v0 manifest `pipeline` descriptor (stage DAG/tensors validated),
   including requester-side f16/bf16/f32 logits sampling (greedy/temperature/
   top-k/top-p/deterministic seed); arbitrary tokenizer formats remain open.
2. **Pipeline manifest schema version bump**: exact stage DAG/descriptor
   fields, MoE expert-group metadata, allowed compression codecs, tensor
   shape/dtype constraints and op allowlist list (SPEC §12). The current
   implementation adds an optional validated `pipeline` descriptor to schema-0
   manifests for linear and branching single-root/single-sink DAGs; multi-
   tensor stage messages, chunked frames up to 256 MiB total per side (with
   real-daemon >16 MiB execution),
   descriptor-driven branching and MoE expert-group routing/fan-out/combine
   orchestration are implemented with real CPU ONNX Runtime, TLS relay MoE
   tests and real-daemon branch-stage tests, including per-tensor zstd/lz4
   wire compression with bounded decompression/raw fallback and resumable >64 MiB
   relay streaming with merged-output receipt validation and relay
   back-pressure. A formal schema bump, real GPU execution-provider
   support (non-CPU provider requests are rejected fail closed) and real
   DeepSeek-class MoE scale/placement remain open.
3. **KV/checkpoint representation** at stage boundaries: metadata
   checkpoint refs, stage retry/recompute from last confirmed completed
   stages, and explicit fixed-shape hidden/KV `states` bindings carried by
   the requester across `DecodeSteps` (zero-init step 1, verified tensor
   transport, in-memory zeroization, fresh lease per step) are implemented;
   real multi-token hidden/KV outputs matched the S9 reference in P3b and
   fixed-shape KV-cache state decode passed for Qwen3 0.6B in P3c, while
   donor-side persistence/storage caps, cross-donor KV migration policy and
   long-context/large-model state calibration remain open.
4. **Warm-route discovery format** for stage availability/tickets across
   trackers/rendezvous without exposing prompts or stable identities; relay
   ticket rotation/expiry. The metadata-only signed tracker hint schema and
   requester discovery/denial filtering are implemented; iroh rendezvous
   transport, relay ticket rotation and multi-relay selection remain open.
5. **Relay-only transport performance/cost**: relay selection, multiple
   relays, collusion assumptions, padding/batching overhead, throughput/cost
   targets, failover behavior; whether a less-private label is ever offered
   (operational/privacy runbook: [13-relay-operator-runbook.md](13-relay-operator-runbook.md)).
6. **Blind-token credit crypto/parameters** and queue priority issuance/
   spending rules (Privacy Pass-style) across devices/identities (design and
   open items: [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md) §8).
   Runtime bounded queueing, rate limits, fairness and the optional priority
   verifier hook are implemented in `sharednode`/daemon; `internal/blindtoken`
   implements RFC 9474 RSA blind-token issuance (device-signed request,
   pluggable `IssueAuthorizer`, per-device caps) and redemption (pinned issuer
   keys, strict token proof parsing, local spent set, expiry/epoch checks),
   and `qm-daemon -shared-priority-issuers FILE` wires the verifier into
   donor `queue_join` priority. Optional strict private 0600 `StatePath`
   persistence keeps issuer caps and verifier spent digests across restarts
   with atomic rollback; public issuer service deployment/governance,
   multi-instance/HA state and requester token-earning UI remain open.
7. **DeepSeek MoE partition sizes, router/combine model architecture and
   stage placement** validated against RAM/VRAM caps and measured home-link
   bandwidth/latency; descriptor-driven top-k slice routing/fan-out/combine
   is implemented and relay-tested on synthetic stages, while real
   DeepSeek distill/small-MoE graphs and full 671B co-located/boost-node
   measurements remain open.
8. **Stage/whole-model streaming framing under relay** (chunk sizes, back-
   pressure, timeouts/prefetch) and data-frame integrity/proof format
   (bao/BLAKE3 vs explicit digests) consistent with SPEC §7–8. Multi-tensor
   stage messages and single-tensor input/output chunking up to 256 MiB total
   per side with ≤1 MiB wire frames, per-chunk hashes, sequence checks,
   resumable partial-output continuation and relay back-pressure are
   implemented (including a real-daemon >16 MiB stage tensor and a >64 MiB
   preempted/resumed TLS relay tensor); prefetch tuning remains open.

## 10. Implementation plan and evidence to collect

Before Phase 3 claims Shared mode inference:

1. **Phase 3 spike — stage executor (partially implemented 19 Dec 2026):**
   `qm-stage-exec` runs signed ONNX subgraphs (including multi-input/
   multi-output graphs) through CPU ONNX Runtime under a governed lease;
   strict graph policy and hostile/oversize tensor/graph tests pass, and real
   daemon tests execute ONNX stages (including >1 MiB chunked tensors and a
   branching DAG with a real daemon multi-input join stage) through the TLS
   relay with receipts and privacy canaries, and fixed-shape hidden/KV
   state bindings are carried across requester decode steps with state
   wipe tests. Real-model evidence ([P3b](spikes/results/P3b.md)): 9 exported
   Qwen3 0.6B ONNX stage slices ran through the real helper and 9 distinct
   relay donors (including across two hosts), with final hidden cosine
   0.988480, per-layer K/V min cosine 0.999133 and matching top-1/top-15
   tokens against the S9 reference. Stateful KV-cache/position bindings then
   passed 4 greedy decode steps across 9 relay donors matching the S9
   reference tokens `[9707, 9, 2303, 9707]` ([P3c](spikes/results/P3c.md)).
   The same stateful path with `state_len=64`/`max_seq=64`, a 20-token prompt
   and 4 decode steps matched S9 `[9, 9707, 198, 9]`, with prefill KV min
   cosine 0.999326 and zero unwritten cache tail ([P3h](spikes/results/P3h.md)).
   Filling a 128-slot cache completely (125-token prompt + 4 decode steps)
   matched S9 `[9, 9707, 198, 9]` across 9 relay donors with prefill KV min
   cosine 0.999243 ([P3i](spikes/results/P3i.md)). Filling a 256-slot cache
   completely (254-token prompt + 3 decode steps) matched S9 `[9, 9707, 198]`
   across 9 relay donors with chunked 1 MiB KV states
   ([P3j](spikes/results/P3j.md)). A 512-slot cache crossing the 256-token
   boundary with a 256-token prompt + 3 decode steps matched S9
   `[198, 9, 9707]` across 9 relay donors with chunked 2 MiB KV states
   ([P3k](spikes/results/P3k.md)). Real Windows DirectML provider execution
   on a consumer NVIDIA GPU passed the real stateful Qwen3 0.6B calibration
   and 4-step relay decode (tokens `[9707, 9, 2303, 9707]`; DirectML slower
   than CPU on the tiny stages) ([P3l](spikes/results/P3l.md)); real Linux
   CUDA execution on an RTX 3090 passed both with exact tokens and was also
   slower than CPU; Linux Landlock GPU device-node access is provided through
   the provider-gated `-sandbox-gpu` allowlist and was revalidated under the
   sandbox on a GTX 1080 ([P3m](spikes/results/P3m.md)).
   Linux helper confinement ([P3d](spikes/results/P3d.md)): a tighter
   Landlock read-only allowlist + seccomp filter blocks network, writes,
   child execution, ptrace and administrative syscalls; escape probes and all
   real stage tests pass through the sandboxed helper. Still required:
   longer-context/large-model state decode calibration beyond 512 slots,
   non-Linux helper-only sandbox wrappers, real TensorRT/CoreML/OpenVINO
   provider measurements and governed GPU-duty/VRAM caps (DirectML measured
   in P3l, CUDA in P3m) and hostile real-model/oversize tensor gates.
2. **Phase 3 spike — relay-only transport:** Shared mode request path over relay-only E2E session;
   packet capture confirms donor sees relay, relay sees no plaintext; direct
   path/failure refuses or queues; padding/cadence test; privacy tests P4/P5
   in 08.
3. **Phase 3 spike — duty scheduler:** duty-window scheduler on Linux/Windows/macOS for
   preemptible inference chunks: verify burst bounds, preemption/lease loss,
   foreground eviction and no cap violations; test 06 #34 semantics.
4. **Phase 3 spike — pipeline:** small multi-stage model or synthetic stage DAG
   across ≥4 home donors under default caps; throughput measured and pass
   line set by spike (not full-GPU assumption); churn/resume and receipts.
   **Lab evidence (21 Dec 2026):** 11 donor processes across two lab Linux
   hosts under default 10% caps served repeated stateful Qwen3 0.6B 4-step
   decodes at 0.107 tokens/s (9 distinct donor IDs/request, receipts, exact
   reference tokens) and resumed from a step-2 `SIGKILL` in 6.206 s on an
   alternate donor ([P3e](spikes/results/P3e.md)); ≥4 distinct home networks
   in one region remain open.
5. **Phase 3 spike — DeepSeek MoE (routing runtime partially implemented):**
   descriptor-driven top-k expert-slice selection, distinct-donor fan-out,
   zero-filled unselected slices, combine aggregation and executed-stage
   receipts pass synthetic TLS relay tests. Still required: real DeepSeek
   distill/small-MoE model graphs, stage placement within caps, then full
   671B-class MoE evaluation on co-located boost nodes with documented
   measured limits before any home-swarm claim.
6. **Gate wiring:** Phase 3 gates in 05 link directly to these spikes and
   privacy tests in 08; no UI/trust label claims a guarantee before they pass.

## 11. Backlog: context/state economics and app-layer follow-ups

Non-gating follow-ups are tracked in
[docs/design/context-state-economics.md](docs/design/context-state-economics.md):
KV-state wire/memory profiling and compact-state experiments, explicit
per-envelope context/state budgets, verified public-prefix caches on operator
mirrors, optional app-layer long-document map-reduce/RAG orchestration, and
operator-tier speculative/teacher-assisted experiments. These do not relax
the relay-only, privacy, 10%-cap or spot-check rules, and do not replace the
Phase 3 gates above.
