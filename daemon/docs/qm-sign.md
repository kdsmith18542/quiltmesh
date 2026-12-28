# Operator signing CLI (`qm-sign`)

```bash
go build -p 8 -o qm-sign ./cmd/qm-sign
./qm-sign keygen -out index.key.json -trust-root trust-roots.json
./qm-sign keygen -out tiler.key.json
./qm-sign keygen -out operator-root.key.json -operator-roots operator-roots.json
./qm-sign keygen -out log.key.json -transparency-roots log-roots.json
./qm-sign manifest  -key tiler.key.json -in manifest.json  -out signed/manifests/model.json
./qm-sign tiler-list -key index.key.json -in tiler-list.json -out signed/tiler-list.json
./qm-sign catalogue -key catalog.key.json -in catalogue.json -out catalogue.dsse.json
./qm-sign tombstone -key tiler.key.json -in tombstone.json -out signed/tombstones/t.json
./qm-sign role-cert -key operator-root.key.json -in role-cert.json -out signed/role-cert.dsse.json
./qm-sign role-revoke -key operator-root.key.json -in revocation.json -out signed/revocation.dsse.json
./qm-sign verify-role-cert -in signed/role-cert.dsse.json -roots operator-roots.json \
  [-revocation signed/revocation.dsse.json]
./qm-sign verify-inclusion -proof signed/manifests/model.json.proof.json \
  -log-roots log-roots.json [-manifest man:<hex>]
./qm-sign release -key update-key-a.json -key update-key-b.json \
  -in release.json -out release.dsse.json
./qm-sign verify-update -in release.dsse.json -keys update-roots.json \
  [-at 2026-12-19T12:00:00Z]
./qm-sign denylist -key auditor.key.json -in deny-record.json -out deny.cbor
./qm-sign verify-denylist -in deny.cbor -auditor ed25519:<base64url>
./qm-sign denylist-bundle -in deny-a.cbor -in deny-b.cbor \
  -auditor ed25519:<base64url> -out deny-bundle.cbor
./qm-sign verify-denylist-bundle -in deny-bundle.cbor -auditor ed25519:<base64url>
./qm-sign log-append -dir signed/log -manifest man:<hex>
./qm-sign log-proof -dir signed/log -manifest man:<hex> -key log.key.json \
  -log-id project-log -origin project/quiltmesh/transparency/v0 \
  -out signed/manifests/model.json.proof.json
./qm-sign catalog-publish -src staged -dest published \
  -trust-roots trust-roots.json -log-roots log-roots.json
./qm-sign verify-index-policy -in index-policy.json [-index partner]
./qm-sign update-roots -key update-a.key.json -key update-b.key.json \
  -key update-c.key.json -out update-roots.json
./qm-sign update-observe -state update-state.json -keys update-roots.json -in release.dsse.json
./qm-sign update-install -state update-state.json -keys update-roots.json -in release.dsse.json
./qm-sign update-status -state update-state.json -keys update-roots.json
./qm-sign verify-relay-config -config relay-config.json -roots operator-roots.json \
  [-split-trust=true] [-compute-operator compute-gamma]
./qm-sign image-record -key update-a.key.json -key update-b.key.json \
  -in image-record.json -out image-record.dsse.json
./qm-sign verify-image-policy -in image-policy.json \
  -image sha256:<hex> -platform sev-snp [-at 2026-12-19T12:00:00Z]
```

Maintainer request-board CLI:

```bash
go build -p 8 -o qm-requests-admin ./cmd/qm-requests-admin
./qm-requests-admin reports -url https://requests.quiltmesh.com -admin-token-file admin.token
./qm-requests-admin patch req-2026-0001 -url https://requests.quiltmesh.com \
  -admin-token-file admin.token -status accepted -manifest man:<hex>
./qm-requests-admin tombstone -url https://requests.quiltmesh.com \
  -admin-token-file admin.token -manifest man:<hex> -note "upstream takedown"
```

`qm-requests-admin` uses a separate 0600 admin token file (never printed),
rejects plain http for non-loopback URLs, and calls only authenticated admin
endpoints. `tombstone` marks accepted requests linked to that manifest
`tombstoned` while preserving votes and leaving local files untouched.

Explicit donor cache CLI:

```bash
go build -p 8 -o qm-cache ./cmd/qm-cache
./qm-cache add -state-dir /path/to/state -id cached-model-1 -manifest man:<hex> \
  -file Qwen3-0.6B-Q8_0.gguf=/path/to/verified.gguf
./qm-cache list -state-dir /path/to/state
./qm-cache stats -state-dir /path/to/state
./qm-cache remove -state-dir /path/to/state -id cached-model-1
./qm-cache enforce -state-dir /path/to/state -max-bytes 50000000000 -max-free-pct 10
./qm-cache prune -state-dir /path/to/state -max-age 720h
```

Cached entries matching a redistributable catalogued manifest are seeded by
`qm-daemon` only when Shared mode, seeding and storage-cache donation are all
enabled; disabling storage-cache stops those cache seeders immediately.

Warm-route hint CLI:

```bash
go build -p 8 -o qm-route ./cmd/qm-route
./qm-route plan -request request.json -routes routes.json -out plan.json
./qm-route plan -request request.json -tracker https://tracker.example -out plan.json
./qm-route replan -request request.json -routes routes.json \
  -previous plan.json -failed-stage layer-1 -failed-donor ed25519:... \
  -out replanned.json
```

`qm-route` reads strict metadata-only JSON request/route hints (route entries
may carry the donor's relay `sessionId`), or discovers signed donor hints from
one or more `-tracker` base URLs (re-verifying each announcement's signature
and expiry), enforces relay-only paths/leases/fit/TTL and
distinct/adjacent-donor pipeline constraints, and on churn excludes failed
donors and previous donors of failed stages. It never contacts donors/relays
or handles prompt content.

Signed manifest `pipeline` descriptors may pin `allowed_contrib_ops`
(namespaced `domain:OpType` entries, never standard/forbidden ops) so ONNX
Runtime contrib ops are allowlisted by the signed descriptor and covered by
the manifest digest; unknown/unlisted/forbidden ops fail closed during
descriptor, manifest and stage graph validation.

Signed manifest tokenizer assets (`tokenizer` field; format
`hf-tokenizer-json-bpe/0`) pin hashed tokenizer.json/tokenizer_config.json
files and the chat-template SHA-256. `qm-tile` can add them with
`-tokenizer-json FILE -tokenizer-json-source URL -tokenizer-config FILE
-tokenizer-config-source URL`. For a model with a separate template, add
`-chat-template FILE.jinja -chat-template-source URL`; the config is then
needed only if the template prints `bos_token` or `eos_token`. The daemon
tries the project mirror first, then the listed sources, and caches verified assets under
`<state-dir>/tokenizer-cache` (0700, files 0600, SHA-256/size checked) using
the same HTTPS source allowlist as model files. The requester compiles the
pinned chat template into a bounded interpreter (loops/conditionals, macros,
namespace variables, slices, safe string methods/filters including `length`,
`tojson`, `split`, `first`/`last`) and fails
closed on unsupported constructs. The built-in manifests
reference pinned Hugging Face tokenizer assets. Optional manifest `pipeline`
descriptors are validated against manifest files/ops and drive the sequential
multi-tensor stage requester. Optional per-stage fixed-shape `states` bindings
(`kind` `hidden`/`kv`) are carried across requester `decodeSteps` (default 1,
max 8): step 1 zero-initializes state, later steps carry each verified state
output into its input and feed the previous final token back to the root
token tensor, and in-memory state is zeroed on return; each step uses a fresh
stage lease with no donor-side state persistence or KV migration. The daemon
can now serve a signed multi-input/multi-output stage slice as a governed donor via
`-shared-donor-config` with a `"stage"` field and
`-stage-executor`/`-stage-onnxruntime`. Descriptor-driven branching DAGs with
a single prompt root, single token sink, multi-output stages and fan-in joins
are supported, and descriptor `experts` groups drive MoE router-stage
selection, selected slice fan-out to distinct donors, zero-filled unselected
slices, combine aggregation and executed-stage receipts. Optional `queue`
config enables bounded donor queue/rate/fairness control
(`queue_join`/`queue_pos`/`queue_leave`); `-shared-request-queue` makes the
daemon requester wait for a donor queue reservation before offers. Whole-model
donors also capture bounded top-k logprobs from llama-server when token mapping
is exact, and the requester runs a metadata-only spot-check scheduler/replay
loop (`-shared-spot-checks`, default on; `QUILTMESH_SHARED_SPOT_CHECKS=0`
disables): withheld prompt tokens/expected top-k live only in memory and are
wiped after replay/close, replay uses a different donor with a fresh
ephemeral key and non-double-counted receipt, mismatches call
`Ledger.VoidLease`, and counts/results are exposed at `GET /api/spot-checks`
and `/api/status.spotChecks`. Pipeline stages with float hidden-state/logit
outputs are also spot-checked asynchronously: stage inputs/expected outputs
are copied only into bounded memory and wiped after replay/close, an
alternate donor is replayed with a fresh ephemeral key and ignored receipt,
float tensors must match by cosine >=0.999 and non-float tensors exactly,
mismatches void the lease, and metadata-only `stageStats`/`stageResults` plus
`/api/status.stageSpotChecks` are exposed. `internal/blindtoken` implements RFC 9474
blind-token issuance/redemption (device-signed TLS issue endpoint, pluggable
`IssueAuthorizer`, per-device caps, pinned-key/epoch/denomination/expiry
checks, bounded local spent set, <=512-byte proofs), and
`-shared-priority-issuers FILE` (or `QUILTMESH_PRIORITY_ISSUERS`) loads strict
issuer public-key JSON to give donor queues a concrete `PriorityVerifier`.
Stage offers send metadata-only `checkpoint_ref` hashes derived from verified
tensor inputs/outputs; failed stage attempts retry/recompute up to
`MaxAttempts` (default 2) on another distinct donor within the request
deadline and only successful attempts apply receipts. Each stage attempt is
bounded by `StageAttemptTimeoutMs` (default 5 s, capped by the request
deadline), and donors that fail are excluded from retries and later decode
steps of the same request. Optional descriptor
`states` bindings carry explicit fixed-shape hidden/KV tensors across
`DecodeSteps` (zero-initialized, transported over stage input/output frames
with digests, wiped from memory on return; no donor-side persistence/migration
and MoE expert-group stages with state bindings are rejected). Descriptor
`compression` values `none`/`zstd`/`lz4` are validated against
`allowed_compression`; stage tensors are compressed per tensor on the wire
only when the frame shrinks, raw frames are the fallback, decompression is
bounded to the exact declared tensor size, and signed receipts bind raw
uncompressed tensor digests. Stage
config/helper requests enforce an explicit CPU-only execution-provider policy
and reject non-CPU/GPU providers before graph/runtime use. Sink outputs may be
integer token tensors or float f16/bf16/f32 logits decoded requester-side with
deterministic temperature/top-k/top-p/seed sampling (zero temperature =
argmax); real GPU execution-provider support, long-context/large-model KV-cache
state-binding decode calibration, public
blind-token issuer deployment/multi-instance state (optional private 0600
persistence across restarts is implemented), external denylist distribution
and real-model DeepSeek-class MoE scale remain pending. Real Qwen3 0.6B ONNX
stage hidden/KV output validation and tolerance calibration passed (P3b), and
stateful fixed-shape KV-cache/position bindings passed 4 greedy decode steps
across 9 relay donors matching the S9 reference tokens (P3c). Scaling the
stateful cache to `state_len=64`/`max_seq=64` with a 20-token prompt and 4
decode steps matched S9 reference `[9, 9707, 198, 9]` (P3h;
`spikes/results/P3h.md`). A 128-slot cache filled completely with a
125-token prompt + 4 decode steps also matched S9 reference
`[9, 9707, 198, 9]` across 9 distinct relay donors, using the production
90 s stage lease for the ~72 MiB head logits output (P3i;
`spikes/results/P3i.md`). A fully-filled 256-slot cache with a 254-token
prompt + 3 decode steps matched S9 `[9, 9707, 198]` across 9 relay donors
with chunked 1 MiB KV states and calibrated longer-context logprob tolerance
(P3j; `spikes/results/P3j.md`). A 512-slot cache with a 256-token prompt + 3
decode steps crossed the 256-token boundary, matched S9 `[198, 9, 9707]`
across 9 relay donors with chunked 2 MiB KV states, and calibrated the
≥256-token tail-token logprob limit to 0.30 (P3k;
`spikes/results/P3k.md`). On a real Windows 10 host with an NVIDIA GTX
1050 Ti, the ONNX Runtime 1.22.0 DirectML provider ran the real stateful
Qwen3 0.6B stages and 4-step relay decode with exact reference tokens, while
missing CUDA failed closed; DirectML was slower than CPU on the tiny stages
(P3l; `spikes/results/P3l.md`). On a real Linux RTX 3090 host, ONNX Runtime
1.22.0 CUDA execution ran the same stages and relay decode with exact
reference tokens, also slower than CPU on the tiny stages; the stage sandbox
now grants accelerator device nodes and narrow CUDA UVM IPC only to an
explicitly requested GPU provider, revalidated under the sandbox on a local
GTX 1080 (P3m; `spikes/results/P3m.md`). Gated real-model tests now accept
`QM_STAGE_PROVIDER` (`cpu`/`dml`/`cuda`/`tensorrt`/`coreml`/`openvino`) and
log the active provider. Under default
10% volunteer envelopes, an 11-donor-process two-host lab pipeline measured
0.107 tokens/s for 4-step stateful decode and resumed from a mid-decode
step-2 donor `SIGKILL` in 6.206 s on an alternate donor (P3e;
`spikes/results/P3e.md`). A five-host run mixing Linux, a home-LAN Windows
host and two Azure cloud Windows spot VMs with nine distinct primaries plus a remote
backup head measured 0.116 tokens/s and a 6.859 s churn resume (P3n;
`spikes/results/P3n.md`). Stage spot audits also caught injected garbage
`embed` outputs from a second-host alternate relay donor on all four sampled
leases, voiding each lease and ignoring the replay receipt (P3f;
`spikes/results/P3f.md`). With 60 leases per donor across 15 real stateful
decode requests and the default 2% sampler, 9 of 360 established leases were
audited — **2.500% established-donor overhead** against the ≤5% gate (P3g;
`spikes/results/P3g.md`).
Stage execution debits measured helper process CPU time normalized by logical
CPUs (falling back to one busy core) rather than wall time.
`qm-stage-exec` runs persistently per stage with up to 4 warm CPU ONNX
Runtime sessions cached by graph/IO/op/weight policy; the helper is killed
on error/timeout and closed on daemon shutdown, while signed files/policy
are re-validated before every request.

Reference HTTPS opaque-frame relay for `internal/sharednet`:

```bash
go build -p 8 -o qm-relay ./cmd/qm-relay
./qm-relay -addr 127.0.0.1:8790 -tls-cert relay.crt -tls-key relay.key
```

`qm-relay` is TLS-only (refuses plaintext listeners), keeps bounded
in-memory per-session requester/donor mailboxes, forwards opaque padded frames
without decrypting/logging payloads, and expires idle mailboxes. It is the
reference transport for `sharednode`/`sharednet` loopback and deployment
tests; iroh-relay deployment from `13-relay-operator-runbook.md` remains
separate operational work. `internal/attested` adds the private-network
attestation runtime primitive: a TLS-only `/v1/attest` handler issuing
nonce-bound reports for bounded expiring X25519 session keys through a
pluggable report issuer, a matching client that verifies policy/vendor
`ReportVerifier` and pins the attested peer key during `sharednet` introduce,
and tests running whole-model/stage protocol sessions only inside a verified
attested channel with fail-closed no-Shared-fallback behavior. Real vendor
quote parsers/daemon private-route flags/UI and attested image deployment
remain pending.

Single-session production Shared donor wiring:

```bash
./qm-daemon -state-dir /path/to/state -shared-donor-config donor-session.json \
  [-shared-ca-cert relay-ca.pem] \
  [-stage-executor /path/to/qm-stage-exec -stage-onnxruntime /path/to/libonnxruntime.so]
```

`-shared-ca-cert FILE` (or `QUILTMESH_SHARED_CA_CERT`) pins an additional CA
for Shared relay TLS connections (private/test relays); it applies to both
`sharednet` requester API calls and `-shared-donor-config` sessions.

`donor-session.json` is strict JSON (`schema:0`) containing the HTTPS
`relay_url`/`relay_ticket`/`session_id`, downloaded `model_id`/`manifest`/
`template_hash`, admission bounds and KV dimensions. Optional
`execution_provider` may be `cpu` (default) only; GPU/accelerator provider
names fail startup validation closed before any stage graph/runtime load.
Optional strict `queue`
object fields set bounded donor queue/rate/fairness behavior: `max_entries`
(default 32), `max_per_session` (default 4), `max_active` (default 1),
optional sliding-window `rate_limit` + `rate_window_ms`, `max_wait_ms`
(default 30000), `ready_timeout_ms` (default 5000), `estimated_service_ms`
(default 1000) and `poll_interval_ms` (default 50). Queue mode accepts
`queue_join`/`queue_pos`/`queue_leave` before offers, declines direct offers
with `busy`, reserves ready slots for at most `ready_timeout_ms`, and keeps
queue state metadata-only. Priority proof verification is concrete when
`-shared-priority-issuers FILE` pins blind-token issuer public keys
(`internal/blindtoken` strict JSON keyset: `key_id`, `epoch`,
`denomination`, `not_before_ms`, `expires_ms`, `public_key_pem`); valid
first-seen proofs contribute their fixed denomination rank and
expired/spent/malformed proofs fail closed to `bad_proof`, while token-free
joins remain free. Route hints handed to a
requester carry that `sessionId` alongside the relay URL/ticket so it contacts
the configured donor session without out-of-band session setup. `qm-daemon` validates it
at startup, reports guards and requests/renews/revokes watchdog leases, and
runs `sharednode.ServeWholeDonor` through `infer.Manager.ChatSharedTokens`
(llama-server `/detokenize` → governed `/v1/chat/completions` stream →
`/tokenize`). Adding an optional `"stage": "<stage-id>"` selects a signed
pipeline manifest stage instead: `template_hash` becomes optional, the stage
graph/weight files must be present locally under the downloaded model and
pass strict `internal/onnx` graph validation (allowlisted ops exactly
matching the stage descriptor, no control-flow/subgraph/function/training/
sparse ops, bounded embedded tensors, external-data refs only to signed stage
weight names), and the configured bounds must not exceed the stage
descriptor. The daemon then serves `sharednode.ServeStageDonor` over the
relay-only TLS peer with descriptor-pattern input validation, dynamic output
tensor specs, governor admission/duty/lease renew/revoke, and per-stage
receipts; each stage execution runs in the separate `qm-stage-exec` process
(CPU ONNX Runtime, up to 64 named input/output tensors using
`tensor_index`/`tensor_count`, stage data chunked over
`stage_input_chunk`/`stage_output_chunk` up to 256 MiB total per side
(including >16 MiB real-daemon and resumable >64 MiB preempted output
streaming with relay 429 back-pressure and receipt-bound merged outputs),
descriptor-allowlisted per-tensor zstd/lz4 wire compression with raw fallback
and exact-size bounded decompression, with ≤1 MiB wire frames,
output/timeout bounds, stderr discarded, content-free
error codes and best-effort buffer zeroization). `-relay-config`/
`-operator-roots` relay validation applies to both donor and requester paths.
Warm helper process/session reuse (up to 4 cached CPU ONNX Runtime sessions,
revalidated files/policy per request, helper killed on error/timeout or
daemon shutdown) is implemented. Real GPU execution-provider support (non-CPU
provider requests fail closed) and real-model DeepSeek-class MoE scale remain
open. Prompt/answer/tensor content is never logged or
persisted; errors are content-free codes. Successful sessions exchange a requester-signed receipt
proposal and donor-countersigned dual-signed receipt over the encrypted link
(`sharedproto.TypeReceipt`), apply donor outbound coverage to the local
ledger, and the daemon requester API applies inbound credit via
`Ledger.ApplyAsRequester`; denylist `OnRevoke` voids leases. The donor
session remains dormant with no relay connection while Local; with configured
`-tracker` URLs it serves sequential sessions, rotates its session id,
publishes/withdraws signed warm-route hints per session, and cancels the relay
session when Shared mode/resources are disabled. The requester API discovers
those hints when explicit `routes` are omitted. iroh rendezvous deployment,
concurrent/operator multi-session scheduling and advanced route/operator
requester UI remain pending.

Inputs are raw JSON payloads; outputs are DSSE envelopes ready for
`-signed-catalog` (or operator role-certificate consumers). `keygen` writes
private key files with `0600` and refuses to overwrite; signing commands
reject group/world-accessible key files. Role certificates/revocations use
the same hybrid Ed25519+ML-DSA-65 roots (`internal/rolecert`, 12 §2.1):
boost/premium/relay roles, constrained privacy classes, max 32 coarse
capability tokens, max 7-day cert TTL / 30-day revocation TTL, canonical
payload checks, strict expiry, trusted-root and fail-closed revocation
verification plus node-key possession-proof helpers. `verify-role-cert` prints
metadata only; daemon route labels derive per request via
`RouteVerifier`/`RouteLabeler` (`/api/status` and chat SSE), Shared
warm-route hints and seeding tracker announces carry optional role
certificates with session/announce-scoped possession proofs, and pinned
tracker roots/revocations verify them.
`verify-inclusion` verifies a proof bundle's embedded hybrid-signed checkpoint
against pinned `log-roots.json` keys and RFC 6962 inclusion path for the
manifest digest (`internal/transparency`); `keygen -transparency-roots` writes
that pinned roots file. `release` combines repeated hybrid signer keys into a
threshold release envelope (`internal/update`); `verify-update` verifies a
2-of-3 pinned `update-roots.json` (`{"schema":0,"update_keys":[...]}`; emergency
releases require every pinned key), canonical payload and metadata bounds, and
prints metadata only. `denylist` signs a fixed-field denylist record as
canonical CBOR; `verify-denylist` checks a pinned auditor Ed25519 node id and
prints metadata only (`internal/audit`); `denylist-bundle` /
`verify-denylist-bundle` canonicalize and verify deterministic-CBOR
publication bundles for `POST /api/denylist/bundle` atomic import. `verify-relay-config` validates a
strict relay config against pinned operator roots, relay-only role
certificates/revocations, retention/privacy metadata and split-trust/at-least-
two-independent-relay requirements (`internal/relayconfig`); the same config
can be pinned by `qm-daemon -relay-config FILE -operator-roots FILE`, whose
requester revalidates configured relay URLs/role certs/revocations at each
Shared request and fails closed with no route for unlisted or invalid relays.
`image-record`
combines threshold hybrid signers over a canonical attested image record and
`verify-image-policy` checks it against pinned update keys, a transparency-log
inclusion proof, expiry/revocation and rollback epochs (`internal/attest`);
the vendor hardware report verifier itself remains pluggable/pending. The
2-of-3 production key custody policy (06 #13),
public Rekor S7 acceptance/log deployment and hosted index publishing remain
operational decisions.
