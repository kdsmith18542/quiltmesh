# Monetization

Principle (17 Dec 2026): light, non-crazy sustainability for
the maintainer — pay bills/development, maintain regardless.
Monetize speed and convenience, never access. Customers are ordinary
people only — no institutional tier or revenue.

## Tiers

- **Free Local inference:** unlimited, private, never metered or
  ad-gated; no donation or swarm traffic.
- **Free Shared mode:** slow/queued shared inference + distribution,
  fair-use queue; contribution credits earn priority. Requesters do
  not need to download or run a model locally.
- **Ad-boost:** optional short ad/sponsor view → temporary queue
  priority or premium-server session. Capped frequency, labelled.
  Buy speed with attention instead of money.
- **Premium:** modest subscription; fast maintainer-run GPU-backed
  servers on attested confidential hardware (SPEC §10.1), bigger
  models, longer context, provably private sessions, API, no ads.
  Not offered at launch; planned 1–3 months after launch once
  early sponsor revenue and demand justify starting the servers. The
  tier that can actually pay bills long-term.

## Launch order (06 #14)

1. **Static sponsor zone at launch** — one small, non-invasive static
   ad zone (flat-rate sponsors, no SDK/tracking) from day one; early
   revenue helps fund infrastructure and prepares for premium server
   startup.
2. **Premium servers 1–3 months after launch** — starting price about
   US$8/month, revised against real server costs; start with small,
   capacity-limited maintainer-hosted servers only when sponsor revenue
   and paid demand justify the cost.
3. **Ad-boost** last, and only after the Phase 4 farming gate passes.
Reward pool: 10% of revenue; credit→premium conversion off until the
farming gate passes. Payments through a merchant-of-record provider
(handles global sales tax/VAT); donations via GitHub Sponsors/Open
Collective.

## Ads guardrails

- One light stationary sponsor zone in GUI; never in chat output,
  never interrupting generation, no popups/autoplay.
- **No ad SDK, no tracking.** Static signed ad manifests
  (image/text + link, verified like tiles; click opens browser).
  Direct sponsors or privacy-respecting network; contextual at most.
- Sponsored listings labelled; never silently distort rankings.

## Dynamic pricing (17 Dec 2026)

Yes — ad and boost prices move, so design for it explicitly:

- **Sponsor side is dynamic:** direct-sponsor rates and any
  privacy-respecting network CPM/CPC vary by season, demand, region,
  and audience size. Sell sponsorships in tranches with rate cards
  revised periodically; never promise a fixed CPM forever.
- **User side is bounded-dynamic:** ad-boost exchange rate (one view
  → N priority minutes / premium requests) floats with sponsor yield,
  premium-server cost, queue load, model size/context, and region —
  but inside published floor/ceiling bands, changed at most daily,
  shown before the user watches. No minute-by-minute volatility,
  no surprise devaluation of earned credits.
- **Premium price** revises on a slow cadence (quarterly) against
  GPU/server costs; existing subscribers grandfathered for a term.
- **Reward pool** is a published % of actual revenue, so contributor
  rewards scale with real income, not promises.
- Anti-gaming: boost value capped per day/identity; dynamic price
  never applies to free local use or earned-credit redemption terms
  already granted.
- **Bot views are the main ad-boost risk.** With no ad SDK and no
  tracking, real views can't be told from scripted ones, and sponsors
  discount unverifiable impressions. Mitigations: boost limited per
  device key per day, boost only redeemable as queue priority (never
  premium minutes) until a farming check passes, and sponsors sold
  flat-rate placements rather than per-view pricing. Gated in 05
  Phase 4.

## Architecture

Premium servers = well-provisioned maintainer-hosted nodes, same
protocol/manifests/receipts, funded from premium/sponsor revenue and
never from donated user resources. Entitlement = signed capability
token from a small billing service outside the protocol, never a node
role certificate or a trust/privacy claim; operator nodes carry unique
per-node role certificates/labels (12 §2.1) kept separate from billing
and admin keys. Network runs without the maintainer; premium is a
service on top, not a leash.
Donation exists only in Shared mode (06 #33) and stays opt-in even if
premium/sponsor revenue later covers hosting; surplus expands free
capacity instead of removing donation (network boost, below). Revenue
allocation published openly (seed servers, indexes, log, boost nodes,
development). Shared mode serves only the curated signed catalogue;
arbitrary user uploads are not accepted (06 #35). Users submit/vote on
model requests; maintainers review license, upstream and safety before
tiling, signing and mirroring a model.

## Network boost: revenue-funded free capacity (06 #31)

As ad, sponsor and premium revenue grows, surplus buys capacity for the
**free** network — not for premium. Boost nodes are maintainer-run
peers speaking the same protocol, joining the same Shared mode queue
under the same fair-use rules as donors and labelled as project servers:

- **Egress / seed nodes:** well-connected seeders (the HTTPS mirror is
  already funded as fixed infrastructure; surplus adds extra seed
  capacity). They prioritise rare tiles, newly published models and
  launch-day rushes, so downloads stay fast when few people hold a model
  and less load falls on the upstream host. Can start in v1.
- **GPU nodes (after launch):** premium ad-backed inference servers
  provide pipeline/expert capacity for models nobody's home machine can
  hold, including DeepSeek-class MoE, cutting queue time for everyone.
  At launch, maintainer nodes are CPU-only and capped at 25% CPU (06 #45):
  they fill missing slices and serve small models as a fallback, and
  their main job is seeding, mirror, relay and tracker.
- **CPU nodes:** spot-check audits, small models, relays for
  connection setup, and pipeline stages that run acceptably on CPU.

Rules:
- **Funding order:** fixed costs first (relays, indexes, log, mirror,
  signing, update server, development), then a reserve, then the
  reward pool (10% of revenue), then boost from what remains. The
  boost budget and its use (bytes served, requests, queue-time effect)
  are published with the revenue allocation, reviewed quarterly.
- **Additive, never a dependency:** the free network must keep working
  with every boost node off; boost raises speed and availability, it
  does not replace donors or the protocol. No boost node gets special
  powers (no control plane, no admin keys, no ranking).
- **Not premium in disguise:** boost serves the free queue only; premium
  stays separate, paid capacity. Free users can't buy boost priority.
- **Private network mode:** boost GPU nodes serving private chats run
  on attested confidential hardware with a published image (SPEC §10.1),
  so "no logging" is checkable, not a promise. Ordinary-donor Shared
  mode is the opt-in free path and is labelled donor-readable; free
  private capacity grows with revenue.
- **Operator identity and labels:** each boost/premium/relay node has a
  unique role certificate (12 §2.1); labels show operator provenance,
  content readability and verification separately. "Project server"
  never implies private and grants no ranking, moderation or control
  powers; free Shared mode works with every operator node off.
- **Scales down cleanly:** if revenue falls, boost shrinks first; fixed
  costs and the reserve are protected.

## Honest economics

Stationary ads alone won't pay bills until real scale. With no
institutional revenue, the realistic stack is: a small static sponsor
zone from launch, then premium subscriptions once ad revenue and demand
justify premium server capacity, with ads/boosts + user
donations/grants as supplement. Premium conversion is the number that
decides long-term sustainability — set a concrete target before Phase 4
(paying users needed to cover seed servers, indexes, log, relays,
code-signing and development).

## Charter (bake in from start)

Core stays free; no tracking ads; no paywalling Local inference; premium
never intentionally degrades Shared mode; monetization changes
announced with rationale. Prevents enshittification pressure.

## Leaderboard and contributor rewards (17 Dec 2026)

- **Opt-in public profile or anonymous.** Default anonymous/private;
  users may publish a pseudonymous profile (name/avatar/badges) or
  appear as anonymous contributor. No IP/location/model-usage exposure.
- **Celebrate contributors, don't shame consumers.** Public boards:
  top seeders (verified bytes/rare-tile availability), top inference
  donors (verified stage work), reliability/uptime, opt-in household/
  team boards, weekly/monthly/all-time windows. No public
  consumption-ratio board — consumption is private to the user;
  shaming harms mass adoption and privacy. At most an opt-in
  "power users" board framed positively.
- **Metrics = measured useful work only:** signed receipts, spot-check
  pass rate, rare-tile availability, completed stages. Raw claimed
  bytes/tokens never count (wash/farm resistance). Identity, receipts,
  blind priority tokens and farming tests: [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md).
- **Rewards: premium requests for contribution.** Credits convert at
  a capped, diminishing rate into premium-server requests/minutes,
  funded from premium/ad/sponsor revenue pool with a published budget.
  Non-transferable, expiring, per-identity/device caps, slow accrual,
  fraud clawback. Recognition (badges/leaderboard) is the main
  incentive; premium rewards are a thank-you, not a wage — otherwise
  it becomes a farm with extra steps.
- **Honest caveat:** premium requests cost real money to serve, so
  converting credits into them is a reward with cash value — in
  tension with "no liquid reward worth farming" (00 pillar 8). Keep
  the conversion small, and gate it on a farming/Sybil test (05
  Phase 4) before turning it on.
