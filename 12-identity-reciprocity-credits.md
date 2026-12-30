# Identity, Reciprocity and Blind Credits Design

Status: design specification, 18 Dec 2026; v1 pairwise receipts, local
reciprocity ledger, portable receipt bundle/issuer primitives and operator
role-certificate/revocation verification implemented (§10). Companion to
[01-architecture.md](01-architecture.md), [03-security-and-governor.md](03-security-and-governor.md),
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md),
[09-shared-inference-routing.md](09-shared-inference-routing.md),
[11-resource-governor-design.md](11-resource-governor-design.md) and decisions
06 #7, #8, #29, #32–#34, #41.

Key words MUST, SHOULD, MAY are used as in RFC 2119. Credits have **no
monetary value**, are **not transferable, sellable or cashable**, and never
gate free access. This document specifies identity, reciprocity, receipt
accounting, optional privacy-preserving priority tokens and their acceptance
tests. Portable receipt bundles/issuer primitives, donor receipt collection
with daemon API redemption, and the RFC 9474 blind priority token runtime
are implemented; public issuer service deployment, multi-instance/HA issuer
state, multi-issuer policy, app UI redemption and premium conversion
(Phase 3/4) remain open.

## 1. Goals and honest limits

- Anonymous leaf use: no account is required to download, run Local
  inference, or use free Shared mode inference.
- Donors get priority from **measured useful work** (verified seeding bytes,
  completed inference stages/steps that pass spot checks), never from claimed
  work, raw token counts or consumption ratios.
- Reciprocity is local-first (pairwise tit-for-tat) and cannot be used to
  deanonymize users or link voting/model requests/usage.
- Shared mode queue priority MAY be paid with unlinkable blind tokens once
  issued against earned credits, so spending reveals nothing about who earned
  them.
- Honest limits: without global identity or hardware attestation, Sybil
  resistance is probabilistic. Because credits only affect queue priority,
  are capped/decaying and have no liquid value, the farming payoff is low;
  caps, diminishing returns, random spot checks, canary audits and the Phase 4
  farming gate limit abuse. Non-transferability is a protocol/policy rule;
  bearer tokens can be copied/shared, so tokens are short-lived, small
  denominations, verifier/epoch-scoped and issuance-capped. No fraud
  proofs/slashing.

## 2. Identity layers

| Identity | Lifetime | Scope / visibility | Requirements |
|---|---|---|---|
| Conversation/session key | One Shared mode conversation (or short session) | Ephemeral node/encryption key; used for session E2E, receipts' `requester`, fresh per conversation | MUST NOT be reused across conversations; never sent in public discovery/leaderboard/requests; generated locally; no account |
| Donor/device node key | Long-lived local key (silently generated when opting into Shared mode/donating) | Donor identity for receipts, denylist/reputation and per-device caps; never tied to local user identity; `0600` in `0700` state | Rotatable; losing/replacing it loses old uncashed/unbacked credit; no private key in logs/argv/tracked files |
| Passkey/profile | Optional, user-initiated | Optional pseudonymous profile, rewards, premium, publishing; not required for downloading, Local inference, Shared mode requesting or donating | Plain warning; unlinkable from conversations by default; user can delete profile/rewards link |
| Index/issuer/relay operator key | Operator key set | Signs catalogues/tiler lists/relay config/receipt issuers as applicable | Threshold/transparency/TUF rules (06 #13); never used as user identity |
| Operator node role key | Per node/role (boost, premium, relay) | Runtime key for one maintainer/operator node; proves its role and privacy class to clients and signs its own receipts/announcements | Unique per node and role, short-lived role certificate, rotatable/revocable, never shared with signing/admin/user keys (see §2.1) |

Rules:

- No global username, email, phone or stable node ID in Shared mode requests,
  receipts presented for priority, tracker/index announcements or leaderboard
  entries by default.
- Device key creation is silent and local; passkey only at explicit opt-in
  (profile/rewards/premium/publishing).
- Key rotation: donor key rotation is local; reputation/credit backed by the
  old key does not auto-transfer to a new key (prevents cloning/transfer).
  Lost-key recovery only through explicit issuer policy with caps; no
  account-recovery backdoor.
- Voting/model usage MUST NOT be linked to device/conversation keys
  (10 §5, 08 §8).
- Local inference has no identity at all (no account, no node key needed).

### 2.1 Operator node role certificates and trust labels

Implemented cryptographic primitives and daemon route labels:
`internal/rolecert`, `qm-sign` `role-cert`/`role-revoke`/
`verify-role-cert`, and the daemon `RouteVerifier`/`RouteLabeler`
(`qm-daemon -operator-roots -operator-cert -operator-revocation`,
`/api/status` labels, Local chat SSE route labels, fail-closed
ordinary-donor fallback). Shared warm-route hints carry optional donor role
certificate envelopes plus a canonical session-bound node-key possession
proof; requesters verify pinned roots/revocations and possession
(`RouteVerifier.VerifyRouteOperator`), reject relay-role credentials for
compute routes, and return daemon-derived route labels in Shared API responses
and app chat. Unknown/expired/revoked/tampered/unpinned credentials fall back
to ordinary-donor labels. Seeding tracker announces use the same optional role
certificate with an announce-bound node-key possession proof; daemons attach
only locally verified certificates matching their node key and pinned
`qm-tracker` roots/revocations verify them, rejecting invalid credentials
while plain ordinary-donor announces remain accepted.

Project/maintainer and third-party operator infrastructure separates three
identity layers; none is a user identity or a per-request stable ID:

1. **Root/operator signing keys (offline, threshold):** sign catalogue/tiler
   lists, release/update metadata, operator role-certificate roots and
   revocation lists. They follow the threshold/transparency/TUF rules in 03
   and 06 #13 and are never used as online runtime or per-request keys.
2. **Per-node role identity (online):** every boost, premium or relay node
   has its own rotatable node key (one key per node and role), certified by a
   trusted project/operator root with a short-lived role certificate binding:
   - `v`: schema version;
   - `role`: `boost | premium | relay`;
   - `node_key`: the node's runtime public key (Ed25519);
   - `privacy_class`: `shared-donor-readable | operator-readable |
     relay-only | attested-private` as an issuer claim about the deployment's
     intended mode (runtime attestation is still REQUIRED before showing an
     attested-private tier; the certificate alone never proves it);
   - `capabilities`: coarse model/stage classes or `setup`/`inference` — no
     hardware fingerprint, user/account data, request IDs or prompt content in
     public discovery;
   - `issued_at`, `expires_at`, `serial`, `revocation_ref`.

   The node proves possession of `node_key` in the session handshake; its
   receipts and tracker/availability records are signed with that node key.
   Clients verify the certificate chain to pinned project/operator roots and
   fail closed on unknown, expired or revoked role certificates. Separate keys
   per node and role limit blast radius; relay nodes and compute nodes MUST
   have distinct identities (see 13). Root/operator revocation lists/tombstones
   are signed and rotated; transparency logging is used where practical.
3. **Entitlements and admin identities (never node identities):**
   - catalogue/model-review and request-board moderation/admin keys are
     separate roles (`catalogue-sign`, `request-admin`) and MUST NOT grant any
     runtime node privilege, and node role certificates MUST NOT grant admin
     or control-plane powers;
   - premium entitlement is a signed capability token from a small billing
     service outside the protocol (06 #14), not a node role certificate; it never
     elevates trust or attests privacy. Do not put account/billing IDs in
     conversation keys, receipts or public discovery. If the same operator
     handles billing, relay and compute, that potential linkage MUST be
     disclosed in the label/runbook and unlinkability claims fail closed
     unless the trust parties are actually split.

**Daemon-derived labels.** The daemon computes three independent label
dimensions from the actual route, verified operator certificate and hardware
attestation — never from remote index data or UI text:

- **Operator provenance:** project boost / project premium / third-party
  relay / ordinary donor / none.
- **Who can read content:** local-private / shared-donor-readable /
  operator-readable / attested-private. "Maintainer-run" or "project server"
  does **not** imply private; an unattested boost/premium node is
  operator-readable and labelled donor-readable/operator-readable.
- **Verification:** unsigned/preview vs signed catalogue manifest, operator
  role verified, and spot-check/audit status.

Operator labels grant no queue ranking, moderation or control powers
(06 #31): boost nodes are ordinary peers in the Shared mode queue, free
Shared mode works with all operator nodes off, and premium capacity is paid
service capacity, not elevated trust. An unknown/expired/revoked role
certificate falls back to unlabelled ordinary-donor status or refuses a
private/operator route (fail closed); it never silently raises trust.

## 3. Receipts and measured work

### 3.1 Receipt forms

Receipts use deterministic CBOR (SPEC §3/§10.3, 09 §5.5), domain-separated
by protocol/version and purpose, with no prompt/answer content (08 §6).
Minimum fields:

- `v` schema version; `kind` (`seed_bytes`, `cache_bytes`, `gen_steps`,
  `stage_steps`, `spot_check`);
- `man` manifest digest (or tile digest for seeding), optional `stage`;
- `donor` donor key (long-lived donor node key or lease-scoped key certified
  by it); `requester` conversation key (ephemeral) or peer node key for
  pairwise seeding;
- `units`: byte count/steps completed, verified work units only;
- `lease` (Shared mode), `start`, `end`, `in_hash`, `out_hash` (no content);
- optional `spot_check`/audit result reference (not private content);
- signatures by both parties (or donor + requester acknowledgement);
  `receipt_id` derived deterministically from canonical bytes.

Receipts prove agreement, not correctness; spot audits/TOPLOC-style
re-execution carry correctness (03/SPEC §10.3). A receipt with tampered
fields/signatures/expired replay context is rejected locally.

### 3.2 Work weighting (starting values; tune with gates)

Verified work is weighted so rare/tail useful work counts more and
unverified/claimed work counts zero:

- seeding/caching: verified uploaded/served bytes of redistributable,
  non-tombstoned, opted-in model tiles; rare-tile/availability weight MAY
  boost tail models (avoid rewarding duplicate popular bytes only);
- inference: completed output tokens/stage steps tied to a valid lease,
  within duty caps, weighted after spot-check pass rate; failed/cancelled
  steps do not earn; spot-check overhead is not double-counted;
- audits: valid spot-check results earn a small fixed credit;
- multipliers and caps are deterministic, published in protocol docs and
  bounded per device/day so a single machine cannot dominate priority.

### 3.3 v1 pairwise ledger (local, no global identity)

In v1:

- Each peer daemon keeps a **local pairwise ledger** keyed by peer/node key:
  verified bytes/steps served to/by that peer, bounded/deduplicated receipt
  IDs, timestamps and decayed priority balance. No upload to a server, no
  global leaderboard unless the user explicitly opts in.
- Reciprocity on requests: a peer that has been served by a requester/peer
  gets queue/download priority (tit-for-tat) based on its local ledger;
  peers with no history still get fair-use access, not denial. This is an
  accelerator, never access control.
- Decay: balances use a time-decay function (starting proposal: exponential
  half-life 30 days, cap per peer and per day, diminishing returns after
  daily thresholds); decay prevents hoarding/farming and limits value of
  stolen keys. Parameters are starting values and recorded in 06 when tuned.
- Local ledger is metadata-only (peer key/receipt hashes/units/timing); no
  prompts, model use history, IPs or device identifiers beyond the local
  key; delete/reset clears it (resets reciprocity, does not affect local
  files).
- Pairwise receipts/ledger do not prove work globally and are not redeemable
  across peers in v1.

### 3.4 Share ratio, contribution score and rewards

Shown in the app (06 #47, #48):

- **Share ratio:** uploaded ÷ downloaded tile bytes, per model and in
  total, computed from the local ledger. Display only: it never gates
  access or sets priority, so heavy downloaders are not penalised and
  nothing rewards uploading junk.
- **Contribution score:** the decayed, capped sum of verified work from
  §3.2: tile bytes uploaded that the receiving peer receipted and
  verified, slice steps that passed spot checks, audits. Slice compute
  and seeding of models with few seeders weigh more than seeding popular
  models, which the mirror already serves well; self-dealing (the same few peers, own devices) earns
  little because of the distinct-peer limits in §6.
- **Tiers:** the score maps to a small number of tiers with published
  thresholds per epoch. There is no global ranking; the app shows the
  user's own tier. An opt-in pseudonymous leaderboard may come later.
- **Impact stats:** people helped to download, bytes shared and tokens
  computed for others, from the local ledger. Recognition only, with
  nothing to redeem, so nothing to farm.
- The app shows a reward only once it exists and its gate has passed.

Rewards, each gated as listed:

| Reward | How it is paid | Gate |
|---|---|---|
| Download priority from peers | local pairwise ledger (§3.3) | shipped primitive |
| Shared mode queue priority | blind priority tokens (§4.2) | donor queue verified; tracker line priority comes later |
| Contributor lane on premium servers | blind priority tokens of a premium-lane denomination, issued to the highest tiers; the lane is a capped share of premium capacity, so paying users keep their service | premium servers live and the Phase 4 farming gate |

Spending a token reveals only its tier and epoch, so a premium server
learns that a request comes from a contributor, not which one. Tokens
stay short-lived, non-transferable by policy and with no cash value
(§4.2).

## 4. Portable receipts and blind priority tokens (Phase 3/4)

Portable credits/priority tokens are only introduced behind the Phase 3
privacy tests and Phase 4 farming gate.

### 4.1 Portable receipts

- To make verified work portable across peers/routes, a donor may present a
  receipt bundle (deterministic CBOR, both signatures + optional spot-check
  attestations) to a **credit issuer**. The issuer verifies signatures,
  manifest/tombstone/lease validity, work units/caps/decay, spot-check pass
  (or queues audit), and that receipts are not already redeemed (per-issuer
  spent-receipt set/pruning policy) before granting credit.
- Self-dealing/Sybil defense: receipts where requester and donor keys are
  controlled by one party are limited by per-device issuance caps,
  distinct-requester diversity heuristics (privacy-preserving rate limits,
  not persistent identity), random re-execution/spot checks and canary
  audits; no claimed-work payout; no cash value. No global identity is
  required, so Sybil resistance is explicitly best-effort and gated in
  Phase 4.
- Portable receipts are not public; leaderboard entries are opt-in aggregate
  statistics or pseudonymous profiles, never raw receipts/prompts.

Runtime implementation (19 Dec 2026): `internal/reciprocity` provides a
bounded deterministic-CBOR `ReceiptBundle` (1–64 dual-signed receipts plus
optional metadata-only spot-check references, strict canonical decode,
duplicate/unknown-field rejection) and a `PortableIssuer` that verifies a
device-signed bundle submission (`SignReceiptBundleSubmission`), enforces
receipt age/skew bounds and optional manifest/lease/policy callbacks
(`AllowManifest`, `DenyLease` returning `ErrReceiptVoided`, `AuthorizeReceipt`,
`AuthorizeBundle`), and atomically accepts or rejects the whole bundle with
no state mutation on failure. It keeps only receipt IDs/digest hashes and
per-device-key-hash daily credit counters in bounded memory (default 65536
spent IDs / 4096 device keys, hard caps 1M/65536), applies the same
diminishing/daily-cap credit curve per device and prunes spent entries only
after the full `End+MaxReceiptAge` replay window. A privacy-preserving
distinct-requester diversity heuristic bounds each requester key's daily
contribution per device to 50% of `DailyCreditCap` by default
(`RequesterDailyCap` overrides), keyed by a per-device/day salted SHA-256
(`sha256("quiltmesh/portable-requester/v0\x00" || deviceHash || day ||
requester)`) so raw requester keys are never stored or persisted. Per-device
requester tables are bounded (default 64, hard max 256 tracked requesters):
once full, new requester keys are untracked best-effort and can still consume
the device daily cap rather than blocking honest ephemeral-key diversity;
`RequesterLimited` reports per-requester limiting in metadata-only results.
Optional `StatePath`
persists only receipt IDs/expiry and hashed device-key/day-credit counters
(plus hashed requester counters) in a strict private 0600 atomic JSON file;
malformed/unknown-field/insecure files fail closed, old-day device rows and
expired spent IDs are pruned on load, and failed writes roll back the
in-memory spent/device/requester mutation. `PortableIssuer.Handler()`
serves TLS-only strict JSON `POST /v1/receipts/redeem` (426 plain HTTP, 415
wrong content type, 409 spent/replay, 403 policy/signature/voided lease, 400
malformed/expired, 503 spent/device capacity) with generic content-free errors
and metadata-only responses. Donor-side collection is implemented by a
bounded `ReceiptWallet` (default 128 / hard max 256 receipts and 4 MiB signed
bytes) that verifies and de-duplicates donor-node receipts, builds a signed
deterministic-CBOR bundle redemption request with the donor/device key, and
optionally persists only metadata-only signed receipts in a strict private
0600 state file (daemon default `<state-dir>/portable-receipts.json`).
`PortableRedeemClient` submits over HTTPS-only fixed endpoints with strict
bounded JSON response validation and maps failures without echoing body text.
The daemon collects whole-model/pipeline-stage donor receipts in the wallet,
exposes metadata-only `GET /api/reciprocity/portable` (also
`/api/status.portable`) and `POST /api/reciprocity/portable/redeem`, and wires
an optional `-portable-issuer URL` (or `QUILTMESH_PORTABLE_ISSUER`). The
desktop app does not currently expose receipt collection or redemption; only
the daemon API does. Public issuer deployment, multi-instance/HA state
coordination, multi-issuer selection/settlement policy, app UI redemption and
Phase 4 distinct-requester Sybil policy tuning remain open.

### 4.2 Blind priority tokens (Privacy Pass-style)

Runtime implementation: `internal/blindtoken` uses RFC 9474 RSABSSA-SHA384-
PSS-Randomized blind signatures with issuer keys pinned by id/epoch/fixed
denomination/expiry. Issuance requests are signed by an ephemeral/device
Ed25519 key, optionally gated by a pluggable `IssueAuthorizer` (for
credited-receipt policy), and bounded by per-device caps (in memory or in an
optional strict private 0600 metadata-only state file via `StatePath`); the
issuer sees only the blinded message and never the token nonce/prefix/
signature or any verifier destination. Redemption parses strict <=512-byte
proofs, checks key metadata/expiry, verifies the blind signature, and records
only token digests in a bounded local spent set (duplicate spend fails closed;
optional `StatePath` persists only digests/expiry atomically in 0600 JSON,
rolls back on write failure and fails closed on invalid/insecure files).
`Verifier.VerifyProof` is the queue `PriorityVerifier` adapter returning the
fixed denomination rank; `qm-daemon -shared-priority-issuers FILE` loads the
strict issuer-key JSON and wires it into donor `queue_join`. Issuer HTTP
endpoint (`/v1/tokens/issue`) is TLS-only, strict JSON, bounded and
content-free on errors. Public issuer service deployment/governance,
multi-instance/HA state coordination and client blind-token earning/spend UX
remain open.

Priority tokens MUST satisfy:

- **Issuance:** a credit issuer (project credit service and/or independent
  issuers configured by the client) verifies earned credit/receipts and
  issues fixed small-denomination, epoch-scoped blind tokens. The issuance
  link authenticates the earning device/key to the issuer only (to enforce
  per-device caps); the issuer signs a blinded token without seeing its final
  value. Issuer public keys/epochs are published in client config/docs;
  clients fail closed on unknown/expired issuer keys.
- **Spending:** a requester sends/spends unblinded tokens to a donor/route
  verifier (via the encrypted Shared mode session, 08 §5) for queue/priority
  consideration. The verifier checks the issuer signature, epoch/expiry,
  denomination, verifier-context/rate limit and local spent set; an accepted
  token MUST NOT reveal account, device key, IP-linked identity or issuance
  time beyond epoch. Tokens are accepted at most once per verifier/epoch
  context; cross-verifier reuse is bounded by short epochs, small
  denominations and per-verifier/route caps (a shared global spent list
  would link spenders and is not used; honest limitation documented).
- **No access gating:** free Shared mode inference works without tokens; no
  tokens = default fair queue; tokens only improve position within published
  fair-use bounds. Operators/donors MUST NOT require tokens for basic access.
  Queue priority from tokens applies to donor `queue_join` only for now. The
  tracker's waiting line for planned chains is fair with per-address limits
  and gives no paid priority; line priority comes later (23 Dec 2026).
- **No transferability/cash:** tokens have no monetary value, cannot be
  redeemed for cash/premium directly, are non-transferable by policy/terms
  and expire; no secondary market/sale support. Copying/sharing tokens is
  technically possible for bearer tokens; caps/expiry/verifier limits make it
  low-value, and terms allow revocation/voiding of farming/transferred
  tokens.
- **Premium conversion:** separate from queue tokens except the
  contributor lane in §3.4; off until Phase 4 farming gate passes; capped, diminishing, per-identity/device, funded from
  the published reward pool; conversion terms approved before enabling.

### 4.3 Issuer governance

- Multiple issuers SHOULD be possible (project + independent/index
  operators); client config lists trusted issuer keys, with a plain warning
  when adding one. The network runs without the maintainer: if an issuer is
  down/untrusted, existing local ledger/tit-for-tat and token-free Shared
  mode still work; only optional portable priority pauses.
- Issuer keys follow threshold/rotation/transparency-log practices where
  possible (06 #13/#36); issuers keep only minimal metadata needed for
  double-redeem prevention/caps, publish a retention/privacy note, and never
  see prompts/answers or request voting data.
- Issuer outage MUST NOT become a central control plane or kill switch for
  downloads, Local inference or token-free Shared mode.

## 5. Privacy and anti-linkage requirements

- Receipts/ledgers/token issuance/spending MUST NOT contain prompts, answers,
  token IDs, activations, model usage tied to a person, browsing/request
  votes, IP addresses or stable user identifiers.
- Blind token spending is unlinkable to issuance from the verifier's view;
  issuer logs do not include where/when tokens are spent; verifier logs do
  not include who earned them. Canary/audit tests verify no token value/
  identity linkage in logs (08 P4/P7/P8 extensions).
- Conversation receipts use the ephemeral conversation key as `requester`
  (SPEC/09); donor receipts are not published raw; per-device caps use
  local/issuer-authenticated keys without exposing them publicly.
- Leaderboards: default anonymous/opt-in pseudonymous profile; no public
  consumption-ratio board; no IP/location/model-usage exposure; opt-out
  deletes profile/reward linkage where feasible; verified work only.
- Request/vote metadata remains unlinked to credits/model use (10 §5).

## 6. Anti-farming and Sybil controls

- No cash value, no transfer/premium conversion gated, low priority-only
  payoff; per-device/day caps, diminishing returns, decay, queue fairness and
  concurrency limits.
- Spot checks (2% steps, 100% new-donor first 20 leases), canary audits,
  denylist; receipts voided on failed audit.
- Distinct-requester/peer diversity and receipt uniqueness limits at issue/
  redeem; self-dealing/farming patterns flagged for manual/automated review;
  no biometric/central identity required.
- Replay/double-spend: receipt IDs unique, token epoch/spent-set checks;
  duplicate/cancelled lease receipts rejected.
- Farming gate (05 Phase 4) tests scripted Sybil/farm/leak load before any
  premium conversion or significant reward pool conversion.

## 7. Wire/API sketches

- Receipt: per §3.1 deterministic CBOR; hash/ID = BLAKE3/SHA-256 over domain-
  separated canonical bytes.
- Pairwise ledger (local state): `{version, peers:{key:{verified_units,
  balance, last_receipts[], updated_at}}, daily_counters}`; metadata only;
  atomic persisted 0600, bounded size.
- Blind token (Privacy Pass-style; exact blind signature scheme open in §8):
  `{issuer_key_id, epoch, denomination, expiry, signature_blob}`; token
  request/response messages happen over the issuer's HTTPS endpoint using a
  device-authenticated challenge and blinded token bytes; no prompt content.
- Shared mode `queue_join` carries optional anonymous token proof (09 §5.4);
  donor verifies and applies bounded queue priority without logging token
  values long-term.

## 8. Open items

- Blind-token runtime currently selects RFC 9474 RSABSSA-SHA384-PSS-
  Randomized with issuer-key-scoped epoch/denomination/expiry metadata and a
  local verifier spent set; still open are production test vectors/cross-
  implementation review, whether verifier-specific/nullifier constructions
  improve cross-verifier double-spend handling, and persistent cap/spent
  storage semantics.
- Issuer deployment/governance (project service vs multiple independent
  issuers), threshold key custody, key rotation/trust-root publication,
  retention/double-spend pruning windows.
- Sybil/farming resistance parameters without central identity: device-key
  binding options per OS, per-day caps/decay half-life/denominations,
  distinct-requester heuristics, manual audit thresholds.
- Portable receipt redemption/stop-loss policy and premium conversion terms
  (gated by Phase 4 farming test; reward pool budget).
- Local pairwise ledger implementation and whether v1 exposes a visible
  reciprocity meter (metadata only) to users; seed/cache vs inference work
  weights and rare-tile weights to calibrate in Phase 2/3 tests.

## 9. Acceptance tests and rollout

Tests (extend 08 P-tests):

- **I1 Anonymous access:** fresh install / cleared keys can download, run
  Local inference and use token-free Shared mode fair queue with no account
  or device registration beyond silent donor key creation.
- **I2 Pairwise reciprocity:** verified seeding/inference steps yield
  bounded decayed local priority; claimed/duplicate/failed/invalid receipts
  earn zero; cap/decay rollover; deleting ledger resets without deleting
  local files.
- **I3 Receipt integrity/privacy:** tampered signatures/fields/replays
  rejected; logs/ledger/receipts/leaderboards contain no prompt/answer/
  usage/identity/IP content (canary scan).
- **I4 Blind token unlinkability:** issuance requester-authenticated session
  and spending session cannot be correlated from verifier logs/tokens;
  issuer sees no verifier/spend destination; token-free queue still works;
  issuer outage does not block local/Shared access.
- **I5 Replay/caps:** duplicate token spend rejected per verifier/epoch;
  expired/wrong-issuer/over-denomination tokens rejected; per-device issuance
  cap/enforcement; no cash/transfer API.
- **I6 Leaderboard/privacy:** opt-in only; no consumption-ratio board; no raw
  receipts or stable identifiers; delete/opt-out behavior verified.
- **I7 Farming/Sybil (Phase 4 gate):** scripted self-dealing/Sybil receipts
  cannot exceed caps/extract value; spot/canary checks and queue fairness
  hold; farming test passes before credit→premium conversion.

Rollout:

1. **v1/Phase 2:** pairwise local receipts/ledger only (metadata only);
   no portable credits/tokens; fair-use queues with tit-for-tat priority;
   leaderboards remain opt-in aggregate.
2. **Phase 3:** portable receipt collection/audit and optional blind priority
   tokens issued by project issuer; queue uses them only for priority;
   privacy tests I1–I6 pass; no premium conversion.
3. **Phase 4:** farming/Sybil gate, legal/terms review, reward-pool conversion
   policy and independent issuer onboarding before any credit→premium
   conversion or broader rewards.

## 10. Implementation status (18 Dec 2026)

Implemented in `daemon/internal/reciprocity` (Go library primitives; wired
into the transfer fetch/upload scheduler via the daemon, exposed through
metadata-only daemon API/UI stats and receipt collection, and used by the
Shared whole-model/stage protocol receipt exchange via
`SignReceiptProposal`/`Countersign` + `Ledger.ApplyAsRequester`; infer/daemon
receipt generation now covers `-shared-donor-config` and `POST
/api/shared/chat` loopback flows):

- **Receipts (v1, deterministic CBOR):** canonical RFC 8949 deterministic
  encoding of the metadata-only receipt map with `v=0`, `kind` (`seed_bytes`,
  `cache_bytes`, `gen_steps`, `stage_steps`, `spot_check`), `man`, optional
  `stage`/`lease`/`steps:[from,to]`/`spot_check`, distinct donor/requester
  Ed25519 node ids, `units`, millisecond `start`/`end`, and `in_hash`/`out_hash`
  in `sha256:`/`blake3:` form. Signatures are deterministic Ed25519 over a
  domain-separated canonical payload; receipt id is
  `rcpt:<sha256>` over an id-domain-separated canonical payload (fixed vector in
  tests). Strict decoding rejects unknown fields (no prompt/answer/usage
  smuggling), duplicate keys, non-canonical encoding, wrong types, trailing
  bytes, oversize inputs, tampered fields and bad signatures; donor and
  requester keys must be distinct.
- **Local pairwise ledger (v1):** atomic `0600` JSON in a `0700` directory,
  bound to the local node key (cross-key open fails closed), keyed by peer node
  key with metadata only (`served_us`/`served_by_us`/verified units, decayed
  priority balance, per-day credited counter, bounded receipt ids, timestamps).
  Default starting values: 30-day exponential half-life; 100 GiB-equivalent
  per-peer cap; 10 GiB-equivalent daily credit cap with 25% marginal credit
  above the 2 GiB-equivalent threshold; 30-day receipt replay age, 5-minute
  clock skew; 4096 peers and 256 recent receipt ids per peer. Work weights are
  seed/cache byte = 1, generation/stage step = 1 MiB-equivalent, spot-check
  unit = 1 MiB-equivalent (all tunable via `Config`). Inbound receipts
  (peer served us) earn decayed priority credit; outbound receipts (we served
  the peer) are recorded for visibility without local priority; duplicate
  receipts are rejected while retained (bounded window); reset deletes only the
  ledger file and keeps local model files. Metadata-only canary tests check
  receipts/ledger files contain no prompt/answer content.

Tests cover I2/I3 primitives partially: decay/caps/daily rollover, replay
dedupe in the bounded window, outbound/inbound directions, time/party/peer
limits, permissions, reset isolation, deterministic vector, tamper/unknown/
non-canonical rejection and privacy canaries.

- **Operator role certificates and revocations (`internal/rolecert`,
  `qm-sign`):** hybrid Ed25519+ML-DSA-65 signed canonical certificates for
  `boost`, `premium` and `relay` nodes with `ed25519:<base64url>` runtime node
  keys, privacy class (`shared-donor-readable`, `operator-readable`,
  `relay-only`, `attested-private`; relay-only identities cannot be compute
  roles and vice versa), bounded coarse capabilities (max 32 tokens, no
  free-text/content fields), issued/expires times (max 7-day TTL), serial and
  revocation reference. Pinned operator roots load from strict
  `operator_roots` JSON with project/third-party metadata and duplicate
  rejection. Verification checks hybrid signatures, canonical payload
  (rejecting unknown fields/whitespace/content smuggling), pinned root,
  not-yet-valid skew and strict expiry (including exact-boundary expiry).
  Signed revocation snapshots (max 30-day TTL, bounded unique serials) are
  verified against trusted roots and unioned fail-closed into a revocation
  set; `VerifyCertificateWithRevocations` rejects revoked serials. Node-key
  possession proofs use a domain-separated Ed25519 challenge helper. Route
  labels are derived on each daemon request from pinned-root verified
  certificates/revocations (`RouteVerifier`/`RouteLabeler`) and fail closed to
  ordinary-donor labels on unknown/expired/revoked/tampered certificates;
  `/api/status` and chat SSE expose daemon-derived labels. Tests
  cover all roles/roots, tampering/non-canonical payloads, content canaries,
  time boundaries, malformed capabilities/keys/serials, revocation expiry/
  untrusted/mixed-list failure, roots parsing, possession proofs and route
  label fail-closed/Local cases; `qm-sign` tests cover keygen operator roots,
  signing and CLI verification.
  Seeding tracker announces now bind optional role certificates and
  announce-scoped possession proofs; daemons attach only locally verified
  certificates matching their node key and `qm-tracker` verifies pinned roots,
  revocations and possession. Shared warm-route hints bind operator
  certificates and session possession proofs into route selection/labels;
  whole-model/pipeline-stage receipt proposals/countersignatures and
  `Ledger.ApplyAsRequester` inbound credit are implemented over encrypted
  Shared sessions.
  **Not yet implemented:** permanent global replay prevention, public
  portable receipt issuer deployment and multi-instance/HA issuer state,
  multi-issuer settlement policy, public blind-token issuer
  deployment/governance, leaderboards
  (I6), Phase 4 farming gate (I7). `internal/reciprocity` implements portable
  receipt bundles and a TLS redemption issuer primitive with optional
  0600 state persistence and privacy-preserving distinct-requester caps
  (§4.1 above); `internal/blindtoken`
  implements the RFC 9474 RSA blind-token runtime primitive with
  device-authenticated issuance requests, pluggable `IssueAuthorizer`,
  bounded per-device caps, strict <=512-byte proofs, pinned-key/epoch/
  denomination/expiry verification, a bounded local spent set and a fixed
  32-byte-digest queue priority adapter; `qm-daemon
  -shared-priority-issuers FILE` wires it into donor `queue_join` proofs.
  (The metadata-only reciprocity meter is implemented in the daemon API/UI.)
- **Audit/spot-check primitives and runtime loop (`internal/audit`):**
  deterministic CBOR signed denylist records verified against pinned auditor
  node keys, bounded 0600 local store with reload signature verification and
  `OnRevoke` lease callback, spot-check assignment (2% of steps, first 20
  leases in full, unique compressed step ranges), strict metadata-only audit
  requests (including manifest/stage), hidden-state cosine comparison
  (>=0.999), bounded top-k logprob divergence comparison (top-1 token match and
  fixed-point logprob tolerance), and a bounded in-memory scheduling/replay/
  auditor loop. The loop copies withheld prompt tokens/expected top-k only into
  the in-memory queue, wipes them after replay/close, never logs or persists
  them, replays on a different donor with a fresh conversation key and verifies
  without double-counting replay receipts, records metadata-only results, and
  voids the audited lease on mismatch (errors are counted separately). Pipeline
  stage hidden-state/logit spot checks use a bounded in-memory queue of stage
  inputs/expected outputs (wiped after replay/close), alternate-donor replay
  with a fresh ephemeral key and ignored replay receipt, cosine comparison
  (>=0.999) for float tensors and exact equality for non-float outputs,
  metadata-only `stageStats`/`stageResults`, and `Ledger.VoidLease` on mismatch.
  `qm-daemon` enables it by default (`-shared-spot-checks`) and exposes
  `GET /api/spot-checks` plus `/api/status.spotChecks`; whole-model donors emit
  bounded top-k logprobs from llama-server when exact token mapping is
  available. `reciprocity.Ledger.VoidLease`
  records a bounded persisted voided-lease set so future receipts carrying a
  denylisted lease are rejected (`ErrReceiptVoided`). The daemon opens the
  optional pinned-auditor store (`-auditor-keys FILE` / `qm-sign`-signed
  records, default `<state-dir>/denylist.json`, optional `-denylist-state`),
  reconciles persisted lease voids at startup, exposes `GET/POST /api/denylist`
  plus atomic bundle import `POST /api/denylist/bundle`, and wires
  `OnRevoke` into `Ledger.VoidLease`. Auditor publication bundles use
  canonical deterministic CBOR (`qm-sign denylist-bundle` /
  `verify-denylist-bundle`, `audit.BuildDenyBundle` /
  `DecodeDenyBundle`), reject untrusted/tampered/unsorted/smuggled records,
  skip identical re-imports idempotently, and roll back on persistence
  failure; `POST
  /api/reciprocity/receipts` collects dual-signed receipts with replay/party/
  lease-void checks. Whole-model and pipeline-stage sessions exchange
  requester-signed receipt proposals over the encrypted link, donor
  countersigns them into dual-signed receipts, and requester daemon applies
  inbound credit through `Ledger.ApplyAsRequester` with the ephemeral
  conversation key (denylist voiding verified via `voidedLeaseCount`);
  `POST /api/shared/chat` exposes this over a warm route. Runtime whole-model
  spot-check scheduling/replay is implemented with metadata-only results and
  failure lease voiding; pipeline stage hidden-state/logit spot checks are
  implemented with in-memory wiped inputs/expected outputs, alternate-donor
  cosine/exact replay comparison, metadata-only `stageStats`/`stageResults`
  and failure lease voiding; `internal/blindtoken` implements blind-token
  issuance/redemption and queue priority proofs with device-authenticated,
  receipt-policy-gated issuance and unlinkable redemption; issuer caps and
  verifier spent sets support optional strict private 0600 metadata-only
  `StatePath` persistence across restarts with atomic rollback. Portable
  receipt bundle/issuer primitives (`ReceiptBundle`, `PortableIssuer`,
  TLS-only `/v1/receipts/redeem` handler with signed atomic redemption,
  policies, bounded spent/device tables, privacy-preserving distinct-requester
  caps with bounded hashed requester tracking, optional 0600 `StatePath`
  persistence and privacy canary tests) plus `ReceiptWallet` collection and
  `PortableRedeemClient` daemon/API redemption are implemented; public
  issuer deployment, multi-instance/HA issuer state, multi-issuer settlement
  policy, app UI redemption, Phase 4 Sybil policy tuning, external denylist
  distribution channels and real-model stage hidden-state/logit tolerance
  calibration remain pending.
- **Reciprocity meter API/UI (19 Dec 2026):** `qm-daemon` passes the local
  ledger to the API; `GET /api/reciprocity?limit=1..100` returns sorted
  metadata-only peer stats (node id, decayed balance, verified/served units,
  timestamps; no prompt/content) and `/api/status` exposes peer count/balance;
  Share & donate renders a local reciprocity meter (peers + priority) while
  Local inference remains outside donation caps. Reciprocity ledger wiring
  into Shared inference receipt generation/inbound credit is implemented via
  `sharednode` proposals and `Ledger.ApplyAsRequester`; blind-token
  issuance/redemption and donor queue verification are implemented in
  `internal/blindtoken` + `qm-daemon -shared-priority-issuers` (public issuer
  deployment/governance and multi-instance/HA issuer state remain pending;
  optional private state persistence across restarts is implemented); portable
  receipt bundle/issuer primitives are implemented in `internal/reciprocity`
  (public issuer deployment, multi-issuer settlement policy and
  multi-instance/HA state remain pending); the Phase 4 farming gate remains
  pending.
Credits still have no monetary value or transfer API.
