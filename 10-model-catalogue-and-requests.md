# Model Catalogue and Requests Workflow

Status: design specification, 18 Dec 2026; metadata-only request/vote API,
`qm-requests` CLI, embedded maintainer console (`qm-requests /admin` when an
admin token is configured), app Model requests page and preview board at
`https://requests.quiltmesh.com` implemented (§11); hosted signed project-index
deployment pending. Companion to
[00-vision.md](00-vision.md) pillar 1,
[03-security-and-governor.md](03-security-and-governor.md) §2,
[05-roadmap-kill-gates.md](05-roadmap-kill-gates.md),
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md) §8 and
decisions 06 #10, #35, #39.

Key words MUST, SHOULD, MAY are used as in RFC 2119. No arbitrary user model
weight uploads; this document specifies the curated catalogue, the advisory
Model requests/vote flow, review workflow, third-party indexes and privacy/
abuse requirements.

**Embedding model class:** `embedding` models (signed `pooling`,
Local `POST /api/models/{id}/embeddings`) enter the same curated catalogue and request
flow with a `class=embedding` bucket. The requests API accepts
`class: "chat" | "embedding"` on `POST /v0/requests` (default `chat`);
unknown class is rejected; still no weight uploads. First eval numbers:
[spikes/results/E1.md](spikes/results/E1.md). Design:
[docs/design/embedding-models.md](docs/design/embedding-models.md);
decision 06 #44.

## 1. Goals and non-goals

Goals:

- Users can ask for a model they want and see transparent status/votes.
- Maintainers review license, upstream provenance, safety and tiling before
  any model becomes available in Shared mode or served by donors.
- Shared mode serves only signed manifests from trusted catalogues the user
  follows; no unmoderated file host.
- Request/vote participation requires no account and does not link to model
  usage (08 §8).

Non-goals:

- No user-uploaded weight files, arbitrary model binaries or direct storage
  in the Shared mode catalogue.
- No automatic acceptance by vote count; votes are advisory priority only.
- No default following of third-party indexes; each requires explicit user
  trust-root opt-in.
- No Local-only personal model import UI in Phase 1 (future separate
  feature; §9).

## 2. Catalogue authority and trust model

- The default catalogue is the project index, signed by the project index
  key(s) under 06 #13 custody and published in the transparency log (S7).
- Its tiler list (`{tilers, hosts, expires}`, hybrid-signed) is the only
  default source of runnable manifests; mirrors in the signed host list join
  the HTTPS allowlist (SPEC §4.3).
- Every accepted model is tiled deterministically (SPEC §2), verified against
  upstream file SHA-256, hybrid-signed by a trusted tiler, logged, and
  mirrored with its manifest. Indexes SHOULD re-tile/co-sign independently.
- **No arbitrary uploads:** users and third parties cannot upload model
  weights or manifests directly into the default Shared mode catalogue.
  Model files are fetched from pinned allowlisted upstream sources/mirrors
  after review. The catalogue stores metadata/manifests, not raw uploads.
- **Optional third-party curated indexes:** a third-party index may run its
  own catalogue/trust root and sign its own tiler list/manifests. It is not
  included by default; the user must explicitly add its trust root after a
  plain-language warning that the project does not moderate or vouch for it.
  Owners/operators remain responsible for their index's moderation, licenses
  and takedowns. Shared mode donors MUST separately opt in to cache/share
  models from added indexes (per-model/content-category opt-in, 06 #28/#29).

## 3. Model request data model

Public, account-free records. The request board may be hosted by the project
index (HTTPS API + web/app page) or mirrored; the daemon/app can also queue a
request locally while offline and submit later. Example record:

```json
{
  "id": "req-2026-0001",
  "modelName": "DeepSeek-R1-Distill-Qwen-14B",
  "upstream": {
    "host": "huggingface.co",
    "repo": "deepseek-ai/DeepSeek-R1-Distill-Qwen-14B",
    "commit": "<optional pinned commit>",
    "file": "<optional exact GGUF filename>",
    "url": "<optional upstream URL>"
  },
  "license": {
    "spdx": "MIT",
    "evidenceUrl": "<optional repo LICENSE/card URL>"
  },
  "wantedVariants": ["Q4_K_M", "Q8_0"],
  "notes": "user text (public; warn not to include personal data)",
  "status": "open",
  "statusNote": "",
  "createdAt": "2026-12-18T00:00:00Z",
  "updatedAt": "2026-12-18T00:00:00Z",
  "votes": 17
}
```

Fields:

- `id` immutable public identifier; `modelName`/upstream/license fields as
  submitted but validated as URL/allowlisted host strings where applicable.
- `status` one of `open`, `duplicate` (with `duplicateOf`), `under_review`,
  `accepted`, `declined`, `blocked` (legal/safety/takedown), `tombstoned`
  (was accepted, later delisted), `withdrawn`.
- `votes`: aggregate count only; no voter list, device key, IP or account.
- `notes` and all submitted text is public; UI warns to include no personal
  data. Server limits lengths/types and rejects file/raw weight uploads
  (only metadata fields accepted).
- Once accepted, the record links `manifests: [{id/man digest, variants}]`
  and the catalogue's signed entries; status change publishes a signed/
  logged update (or index-signed catalogue version).

## 4. Request/vote API and UX

HTTPS index endpoints (versioned; exact URL configured by the app/index):

- `GET /v0/requests?status=open|accepted|declined|...&q=...&limit=...&cursor=...`
  — public list, aggregate fields only; no voter identity/IP data.
- `POST /v0/requests` — create request body: model name, upstream host/repo/
  commit/file/url, license SPDX/evidence, wanted variants, notes. No auth
  required; metadata only; caps: max field lengths, ≤10 new requests per
  anonymous rate token and per address a day, a global daily create cap (200),
  duplicate detection by normalized upstream URL/repo/variant; rejected raw
  weight/file/multipart uploads.
- `GET /v0/requests/{id}` — detail/status/history.
- `POST /v0/requests/{id}/vote` — body carries an anonymous per-request rate
  token/bucket proof; server stores only an aggregate counter and per-bucket
  dedupe; no voter list, no stable account/device key, no IP retained with
  votes (short-lived edge rate limiting only). `DELETE`/toggle semantics may
  be defined with the same anonymity; a user can change a vote by rotating
  rate bucket, and maintainers ignore brigading.
- `POST /v0/requests/{id}/report` — abuse/legal report (free-text warning, no
  account required; optional contact not public); routes to maintainer queue.
- Maintainer operations (authenticated separately by project keys/
  admin tooling, never exposed anonymously):
  `PATCH /v0/requests/{id}` status/duplicate/statusNote/note, `merge`,
  `decline`, `accept` linked manifest digest, `tombstone`. All catalogue
  mutations go through signed catalogue publishing, not raw DB edits.

App page (**Model requests**):

- Searchable list with filters: requested, under review, accepted, declined;
  sort by votes/recency.
- Each card: model/upstream/license links, aggregate votes, status, reviewer
  note, accepted manifest link(s) to Local inference download / Shared mode
  request (if logged in to Shared mode).
- "Request a model" form with fields above and a clear note: submissions are
  public metadata; do not upload weights or include personal data; maintainer
  review/acceptance is not guaranteed.
- Vote button is advisory and rate-limited anonymously; UI never shows a
  voter identity or links votes to usage.
- Accepted models appear in the normal Discover/Shared catalogue only after
  signed tiler/catalogue publication; request status alone does not make a
  model runnable or servable.

Offline/app behavior: the request page can be a static web view/HTTPS link
from the app; native app integration can cache list/status but MUST NOT send
prompt/model-usage data with requests/votes.

## 5. Privacy requirements (from 08 §8)

- No account, email or public voter identity required; no public list of
  voters or vote timestamps tied to a user.
- Device keys are never sent in clear with a vote/request; rate limiting uses
  rotating anonymous bucket tokens or short-lived edge limits not stored with
  the request.
- Requests/votes are not linked to model downloads, inference usage, receipts
  or local chat history; no prompt/answer content ever enters request data.
- User-entered text (`notes`) is public; UI warns; server strips control
  characters, limits length, renders as plain text/escaped (no HTML/scripts)
  and never executes links/embedded content.
- Rate-limit/dedupe metadata is short-lived and not used for profiling;
  published schema/retention in the index privacy notes.
- Model searches and request page views are normal HTTPS; no cross-site
  tracking/ad SDK; no third-party analytics in app.

## 6. Moderation/review workflow

Intake (automated):

1. Validate fields/URLs/lengths; reject blobs/multipart; normalize model/
   upstream identifiers; detect duplicates (same repo/file/variant/license)
   and merge into existing request unless clearly different quant/variant.
2. Apply cheap allowlist/URL syntax checks; flag blocked/malicious patterns;
   require license SPDX/evidence URL; note model size/variant if known.
3. Rate-limit by anonymous bucket; spam/abuse reports go to maintainer queue;
   maintainers may lock/decline spam.

Maintainer review (`under_review`):

1. **License/redistribution:** confirm exact license on exact repo/files
   (LICENSE file and model card), `redistribute: true`; reject non-
   redistributable/gated/unknown-license files; record SPDX + evidence.
2. **Upstream/provenance:** allowlisted HTTPS source (Hugging Face/mirror per
   SPEC §5), pinned commit, expected SHA-256/LFS hash; reject unverifiable,
   mutable or non-allowlisted sources; check file names/format (GGUF v1;
   Shared mode slices are layer ranges of the same GGUF, 06 #50).
3. **Quality/tiling fit:** representative quant/variant, known quantizer,
   size/hardware fit and mirror capacity; run tiler/validator determinism
   checks (`qm-tile` validates + emits the manifest; `qm-sign` signs it);
   choose variants to publish (small-fit first, larger as capacity allows;
   DeepSeek distills/small MoE before full 671B).
4. **Safety/content:** content labels (default `general`), age/abuse risk,
   malicious/tampered files, hostile GGUF parser tests in sandbox.
5. **Decision:** `accepted` (create signed manifest, mirror files, publish
   signed catalogue/tiler list + transparency log, link request), `declined`
   with reason, `duplicate`, `blocked`, or `open` for more info. Maintainer
   can prioritise by votes/community need but decides independently.
6. **Publication checks:** hybrid signature, log proof, mirror/source hashes,
   manifest diff/co-signer, download allowlist, cat/tombstone registry;
   accepted model appears only after all verify.
7. **Post-publication:** upstream takedown/bug/legal issue → signed tombstone
   (delist, warn; clients stop sharing; local copies remain per SPEC §4.2);
   request becomes `tombstoned`/`blocked`; notify mirrors/operators per
   policy. Security vulnerability → tombstone/update guidance and validator
   fix.

SLA: none promised; status visible to users. Maintainers may close requests
without review if unsafe/illegal/spam or outside scope.

## 7. Third-party curated indexes

- An index is just another signed view: it publishes a hybrid-signed tiler
  list + manifests and a trust root. Users add its trust root explicitly;
  the app shows "Third-party index `<name>` — not reviewed by Quiltmesh" with
  plain-language warning before fetching/running/serving its models.
- A user-added index's trusted tilers can run locally and in Shared mode
  only after the user explicitly enables that index for Shared mode and
  donors separately opt in to cache/share those manifests (never automatic).
- Third-party index operator responsibilities: moderation/licensing/abuse
  handling, transparency log anchoring (or its own log/witness policy),
  tombstones. Project tracker/index endpoints do not automatically index/
  mirror third-party content; operators self-host or use opt-in peering.
- Removing a trust root stops following future manifests; cached/downloaded
  local files remain visible/deletable; tombstones still honored if the
  index was followed at signing/listing time.

## 8. Abuse, reports and legal handling

- Every Shared mode answer carries an abuse report control (06 #10); report
  metadata carries no prompt content by default; optional user-supplied note
  is local/opted-in and handled under 08 retention. The app control sends the
  model id, selected reason and optional note through the daemon's
  `/api/shared/reports` proxy to `POST /v0/answers/report`; prompt and reply
  fields are rejected, and reports stay in the private admin queue.
- Model request page has report links; illegal content/CSAM/copyright
  complaints route to maintainer escalation, tombstone/delist and mirror
  removal; no claim of ability to erase copies already distributed (honest
  tradeoff SPEC §4.2).
- Maintainers keep a public moderation log (request decisions, tombstones,
  operator identity as key/fingerprint not personal data) under 06 #16.

## 9. Local-only personal model import (future, separate)

If a later local UI allows importing a user's own GGUF for Local inference:

- It is explicitly untrusted local data: strict GGUF validator + executor
  sandbox + plain warning; no signing requirement for private local use.
- It is never added to the curated catalogue, never served in Shared mode,
  never seeded/cached for others, and never appears in model request/report
  data unless the user separately requests it through review.
- UI clearly distinguishes "Local file (unverified, never shared)" from
  "Catalogue/Shared mode (signed, reviewed)".

## 10. Acceptance tests and rollout

- **C1 Metadata only:** request endpoint rejects multipart/raw weight blobs;
  accepts only bounded metadata fields; stored responses contain no hidden
  upload paths/weights.
- **C2 Privacy (P8):** no account/voter identity/device key in public
  responses or logs; votes aggregate only; no usage linkage; rate-limit data
  short-lived; request text rendered safe.
- **C3 Dedupe/merge:** normalized duplicate requests merge/point to canonical;
  votes/status preserved visibly.
- **C4 Review gate:** no model manifest is created/published/served from a
  request without license/upstream/hash/tiler validation, hybrid signature,
  log proof, mirror/source checks and maintainer action.
- **C5 Advisory votes:** changing/clearing votes or high vote counts never
  auto-accept/publish; maintainers can decline/block; status reflects review.
- **C6 Third-party index:** default app cannot follow/serve third-party index
  without explicit trust-root opt-in; donor cache/share opt-in required per
  manifest; removing trust root stops future follow; tombstones honored.
- **C7 Tombstone:** delisting hides/warns/stops sharing; local files remain
  visible/deletable; request/catalogue status updates.
- **C8 UI/usability:** ≥4 of 5 non-technical testers can submit/vote/find
  status without being misled that voting guarantees acceptance or uploads
  model weights.

Rollout:

1. **Now/Phase 0–1:** repo doc/template + GitHub issue/request form (if used)
   as stopgap; no hosted uploads; no automatic promotion.
2. **Phase 1:** static app link / hosted metadata request-vote page (no
   weight upload), maintainer review console, status/list/vote APIs.
3. **Phase 3:** accepted requests feed signed catalogue/mirror/tiling/Shared
   mode; third-party index support after project catalogue works;
   abuse/takedown runbook before opening Shared mode inference.

## 11. Implementation status (18 Dec 2026)

Implemented in `daemon/internal/requests` (served by `daemon/cmd/qm-requests`):

- **Metadata only (C1):** strict JSON body decoding rejects multipart/raw
  content types, unknown upload-like fields and oversize bodies; only bounded
  metadata fields are accepted and stored, with no upload paths or weights.
- **Privacy (C2/P8):** no accounts, device keys, IPs or voter identities are
  accepted or stored with requests, votes or reports. Write routes require a
  client-generated anonymous `bucket` token. Limits apply per bucket and per
  client address (IPv6: per /56), because clients choose their own bucket, and a
  global daily cap stops many addresses filling the board together. Only an
  HMAC of each bucket/address is kept, in memory, until the UTC day ends (never
  persisted, logged or returned). `-trust-proxy` reads the address from a
  reverse proxy. Votes are aggregate
  counts only; tests scan the 0600 data file and logs for raw bucket/canary
  values. Reports and contacts are private to the admin-token report endpoint.
- **Dedupe/merge (C3):** normalized host/repo (or URL)/file/license keys merge
  into the canonical active request, unioning wanted variants and preserving
  votes/status/timestamps accordingly. Declined/blocked/tombstoned requests do
  not absorb new submissions.
- **Review gate (C4/C5):** public endpoints cannot change status. Maintainer
  `PATCH` requires a 0600 admin token file (routes are 404 when disabled),
  validates status/duplicate targets and `man:<64 hex>` manifest digests, and
  requires a linked manifest before `accepted`. The service never creates,
  publishes or serves manifests/model files; votes never change status, and
  maintainers can decline/block/tombstone regardless of vote count.
- **Storage/ops:** atomic 0600 JSON file in a 0700 directory, report queue,
  list filters/search/sort/cursor pagination, `GET /healthz` and `GET /v0/stats`.
  CLI is built and cross-built in the daemon CI workflow.

- **Shared answer abuse reports (23 Dec 2026):** the app shows a Report abuse
  control on every completed Shared mode answer with a reason selector and
  optional note (never prompt or reply content). The daemon only exposes
  `POST /api/shared/reports` when Shared inference is enabled and proxies it
  to the requests board's `POST /v0/answers/report`; the board strictly
  rejects unknown fields, rate-limits anonymous buckets, stores private
  metadata-only answer reports (`kind`, model id, reason, optional
  note/contact) and shows them in the admin reports queue. App, daemon proxy
  and requests-board tests cover privacy, validation, gating and persistence.
- **App Model requests page (UI portion of §4):** searchable/filterable/sortable
  status list with vote counts, advisory vote action, private report form,
  accepted signed-manifest digest display and a metadata-only request form with
  plain-text rendering and client-side validation. It calls the daemon API
  `/api/requests*` proxy (configured with `-requests-url` /
  `QUILTMESH_REQUESTS_URL`, default loopback `http://127.0.0.1:8788`), which
  forwards only public list/create/get/vote/report routes to `qm-requests`,
  never forwards the local daemon bearer token, rejects oversized bodies and
  does not expose maintainer admin routes. The UI uses an in-memory anonymous
  per-session bucket (never `localStorage`/IndexedDB/cookies), shows the
  public-metadata/no-upload warning and never claims voting guarantees
  acceptance. Component/App tests cover list/load-more, voting, reporting,
  metadata submission and unavailable-board retry.

- **Maintainer CLI + tombstone automation (19 Dec 2026):** `qm-requests-admin`
  (`reports`, `patch`, `tombstone`) uses a separate 0600 admin token file,
  refuses plain http for non-loopback URLs and never prints the token;
  `POST /v0/admin/tombstone` atomically marks every accepted request linking a
  manifest as `tombstoned` with a sanitized status note (votes preserved; no
  local files touched). When an admin token is configured, `qm-requests` also
  serves a self-contained same-origin maintainer console at `/admin`
  (`/admin/console.js`, `/admin/console.css`) with strict CSP, no remote
  assets, plain-text rendering, admin token held only in page memory (never
  stored/cookie), and the same authenticated admin APIs for reports/review/
  tombstone workflows; with no admin token those routes return 404. The
  preview board and console are live at `https://requests.quiltmesh.com`;
  automated signed catalogue publication remains separate.
- **Catalogue publication/trust policy primitives:** `catalog.PublishSignedDir`
  re-verifies a staged signed catalogue with pinned index/log roots and
  required proof bundles, then atomically replaces/publishes the destination;
  `catalog.IndexPolicy` stores default project vs explicitly acknowledged
  third-party index roots with separate Shared-mode enablement, per-manifest
  donor share opt-in, root removal, warning labels and proof-aware follow
  loading.

Not yet implemented, so **not** claimed shipped: hosted HTTPS signed
project-index deployment (§4), automated signed catalogue
publication from accepted requests (the verified publication helper and index
policy exist; linking review/tiler/signing workflow remains manual),
third-party hosted index onboarding (C6 policy/warning primitives exist),
and the C8 usability test.
