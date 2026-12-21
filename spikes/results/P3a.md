# P3a — Maintainer fallback over production relay and tracker

Date: 21 Dec 2026. Spec: [05 Phase 3a](../../05-roadmap-kill-gates.md),
[06 #45](../../06-decisions.md), [09 §2.1](../../09-shared-inference-routing.md).

**Result: pass (first real role-certified maintainer whole-model route).**
A CPU-only certified maintainer node announced a whole-model route through the
production tracker and served a Shared chat request through the production
opaque-frame relay. The requester had no model file and received a streamed
reply, metadata-only receipt credit and operator labels.

| Check | Result |
|---|---|
| Operator role certificate verifies against pinned project root and revocation list | pass — `boost`, `privacy_class: operator-readable`, `root: project`, capability `inference` |
| Production tracker accepts the whole-model route announce with operator certificate + session-bound possession proof | pass |
| Requester pins operator roots/revocation and discovers the route from the tracker | pass |
| Shared chat completes through the relay | pass — 32 tokens, **7.76 s** end-to-end (4.5 s donor inference), Qwen3 0.6B Q8_0 from the mirror |
| Receipt and reciprocity credit applied | pass — `peer_served_us`, units 32, credited 33,554,432 |
| Labels | pass — `operatorProvenance: project-boost`, `contentReadability: operator-readable`, `verification.operatorRole: true`, `verification.manifest: preview` |
| Repeat request after session rotation and a >5 min idle period | pass — 32 tokens in **7.83 s**; idle session refreshed before the introduce timestamp could expire |
| Spot check | scheduled; with a single maintainer route there is no alternate donor to replay |

## Setup

- **Maintainer node:** project-run, CPU-only, `operator: true` envelope with CPU
  duty 25%, RAM allowance within 25% of the machine, GPU disabled, Qwen3 0.6B Q8_0
  model verified on disk, whole-model donor session over `relay1`.
- **Requester:** unmodified daemon with pinned operator roots and revocation
  list, Shared mode enabled, no local model.
- **Trust:** project operator root signs a short-lived boost role certificate
  for the maintainer node's persistent Ed25519 node key and a signed revocation
  snapshot. The production tracker and requester both pin the root and
  revocation list; the tracker rejects whole-model routes without a verified
  maintainer certificate.

## CPU duty finding fixed during this run

The first request failed after **206 ms** with executor error `cap`: the
maintainer CPU duty was set to 25%, but the duty bucket debited stream wall
time as if only one core existed. On a multi-core machine 25% of total CPU
time across all cores (06 #4) is more than one core and the OS cgroup limits
the service to that share, so the commit path wrongly exhausted the bucket.

Fixed in `governor` + `infer`:

- `DutyBucket.DebitInterval(now, wall, actual)` / `Governor.DebitInterval` and
  watchdog `/v1/debit` accept a wall interval separate from actual
  resource-time; refill accrues over the full wall interval.
- `infer` samples the executor process CPU time (`/proc/<pid>/stat` on Linux,
  `GetProcessTimes` on Windows), normalizes it by logical CPU count and debits
  that over the wall interval; GPU duty still debits busy wall time.
- The maintainer service is additionally bounded by a cgroup CPU quota of 25%
  of the machine's 12 logical CPUs (300%) and a 4 GiB memory maximum.

The re-run completed with the 25% duty envelope and the 4.5 s inference
duration. Focused unit tests cover normalized CPU intervals and the Linux stat
parser.

## Idle-session finding fixed during this run

The second request after a 12-minute idle period failed the relay handshake
with `relaywire: invalid introduce message`: the route hint refreshed every
15 s, but the donor's introduce message was created when its session started
and `relaywire.Establish` rejects introduces older than 5 minutes. A quiet
maintainer route therefore failed the first request after five idle minutes.

Fixed in `qm-daemon`: whole-model, embedding and stage donors now refresh an
idle handshake at **4 minutes** (before the 5-minute introduce skew ceiling)
and rotate to a fresh session id/tracker route. Verified live: the route
rotated while idle and a request made well over five minutes after the prior
session's introduce succeeded (7.83 s), followed by normal one-shot session
rotation.

## Limits

- One maintainer node, one donor route; alternate-donor spot replay still
  needs a second maintainer route or slice donor.
- Preview catalogue manifest is unsigned, so the route label reports
  `manifest: preview` while the operator labels are verified.
- Operator root is currently a single offline project key (not threshold
  split); the role certificate is capped at 7 days and the revocation snapshot
  at 30 days, so certificates/revocations must be rotated before expiry.
- Relay, tracker and maintainer share the same operator; this proves the
  maintainer fallback protocol and labels, not operator split-trust.
- No signed catalogue/hosted index release yet.
