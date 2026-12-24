# Public network status page

Date: 23 Dec 2026. Status: plan, deferred. Builds on:
[speed-and-capacity](speed-and-capacity.md),
[shared-mode-assignment](shared-mode-assignment.md),
[headless-cli](headless-cli.md), and [README](../../README.md).

## Decision

Keep the **full interactive capacity view in the app**. Add a small,
read-only, aggregate **Network status** page on `quiltmesh.com` later, once
public builds expose Shared mode and the tracker has a speed estimate.

The app is where a person sees what their PC can run, whether a model is
ready here, how many more donors are needed, queue position and what this
PC is helping with. The website should only answer "how is the network
doing?" and "what can I help with?" for the public.

## Goals

- Transparency: publish aggregate donor totals and per-model readiness so
  users can see the network is real and where it is thin.
- Recruitment: show which models need more donors, with a plain link to
  the app and "Share & donate" guidance.
- Low-risk delivery: static HTML compatible with the current strict site
  CSP, no third-party scripts, no cookies, no analytics, no new public
  services and no extra load on the tracker.
- Honest freshness: show the UTC time of the snapshot and mark a stale
  snapshot instead of pretending it is live.

## Non-goals

- No per-donor identities, node IDs, hostnames, addresses, queue tickets,
  per-node memory/RTT/bandwidth, request history, user counts or operator
  fleet details.
- No login, admin controls or write endpoints. Not a monitoring or alerting
  system; maintainer alerts stay in the relay monitor and CLI/operator
  tooling.
- Not a replacement for the app's model availability/capacity view and not
  a promise that a model can serve a request immediately.
- No live speed promise until the tracker has a measured speed estimate.
- No web page while public builds keep Shared inference off or while live
  coverage is mostly empty; an empty "needs 20 donors" page would discourage
  rather than inform.

## Data and privacy

The tracker already exposes aggregate capacity at
`GET /v0/capacity` (`daemon/internal/tracker/capacity.go`): per-model
manifest, layer total, layers covered, free route, waiting count, estimated
donors needed, and totals of helping/busy/fetching/waiting donor PCs. It
identifies no donor, and `TestCapacityNamesNoDonor` guards that.

For the page:

- Use only those aggregate fields. Do not add donor IDs, per-node data,
  addresses, topology, route hints or queue tickets to the tracker API.
- Show only models that appear in the public catalogue; map the manifest
  digest to the catalogue's public name and size. Ignore unknown or
  development manifests so test fixtures do not appear on the site.
- Counts are aggregate; the page does not link a count to a donor or
  address.
- Keep the existing privacy/operator note linked and update it only if the
  page introduces new public data (it should not).

## Delivery

Preserve the site's current security posture: static files served by Caddy
with a strict CSP (`default-src 'none'`, inline styles only), no browser
JavaScript required:

1. Add a small, fixture-tested generator (repository script, non-inference)
   that reads `https://tracker.quiltmesh.com/v0/capacity` and the public
   catalogue, sanitizes/escapes model names, and renders
   `network.html` into the web root.
2. Run it from a timer/oneshot service on the web host every few minutes
   (the server is already the public web host). Deploy configuration stays
   in ignored `infra/server/`, not in git. Write to a temporary file in the
   same directory and atomically replace the page; keep the last good page
   if the tracker or catalogue fetch fails.
3. Page structure:
   - Summary: donors helping, waiting and fetching (optional busy), last
     updated UTC.
   - Model list: public model name, layers covered / total, status
     (`Ready`, `Needs N more donors`, `Full right now`, `Waiting` when
     applicable) and waiting count.
   - Footer: link to the app/GitHub, privacy note and an explanation that
     capacity is aggregate and changes as donors come and go.
4. Match the existing site style, colors, mark and favicon; responsive,
   light/dark, semantic table/list headings and readable without CSS.
   Keep the page static and cacheable for a short period; do not add
   third-party fonts, scripts or analytics.

A client-side fetch is not preferred: it would require loosening the CSP
and/or CORS on the tracker for no real gain over a periodically generated
static page.

## Display rules

- `free: true` and `needed: 0`: **Ready** (with a neutral "may be slow"
  note until the speed estimate exists).
- `waiting > 0` and not free: **Waiting** plus the waiting count.
- `needed > 0`: **Needs N more donors**.
- Covered layers are shown against the model's total layer count; a
  partially covered model is never shown as ready.
- If tracker/catalogue fetch fails or the page is older than a set stale
  threshold (for example 15 minutes), retain the last good page with a
  visible stale notice; if there is no page yet, keep the site's existing
  landing page and do not publish an empty/broken page.

## Phases

1. **Now:** document the decision only; leave the full capacity view in
   the app and do not polish the website content.
2. **After Shared mode is public and a speed estimate exists:** add the
   generator, fixtures and tests; review output for aggregate-only fields
   and escaping.
3. **Then:** deploy `/network` (or `/status`, decide before launch) and the
   timer, verify CSP/HTML/content types and stale handling, and link it from
   the landing page's service list.

## Acceptance checks

- Fixture capacity data renders expected readiness strings, counts,
  covered/total layers and updated time; empty/all-ready/waiting/stale cases
  are covered.
- Rendered output contains no donor IDs, node keys, IPs/hostnames, queue
  tokens, per-node metrics or internal paths; unknown manifests are
  omitted.
- Model names from catalogue data are HTML-escaped; no script executes;
  page works with JavaScript disabled; CSP remains strict.
- Generator failure keeps the previous page and never writes outside the
  web root; deployment files use the existing service account and 0644
  permissions.
- Page contains no analytics, cookies or external network requests.

## Open decisions

- URL path: `/network` recommended over `/status`.
- Snapshot cadence: 2–5 minutes recommended, with an explicit updated time
  and stale threshold; no need for true real-time data.
- Whether to publish an optional static `network.json` for external status
  monitors; the public tracker endpoint already exists, so this can stay
  omitted.
- Exact launch timing once public Shared builds and the speed estimate are
  ready.
