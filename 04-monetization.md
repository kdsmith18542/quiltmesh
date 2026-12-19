# Monetization

Principle (17 Dec 2026): light, non-crazy sustainability for
the maintainer — pay bills/development, maintain regardless.
Monetize speed and convenience, never access. Customers are ordinary
people only — no institutional tier or revenue.

## Tiers

- **Free local:** unlimited, never metered or ad-gated.
- **Free swarm:** slow/queued public inference + distribution,
  fair-use queue; donation credits earn priority.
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
token from a small billing service outside the protocol. Network runs
without the maintainer; premium is a service on top, not a leash.
Donation stays opt-in for the public swarm even if premium/sponsor
revenue later covers hosting; surplus expands free capacity instead of
removing donation (network boost, below). Revenue allocation published
openly (seed servers, indexes, log, boost nodes, development).

## Network boost: revenue-funded free capacity (06 #31)

As ad, sponsor and premium revenue grows, surplus buys capacity for the
**free** network — not for premium. Boost nodes are maintainer-run
peers speaking the same protocol, joining the same public queue under
the same fair-use rules as donors:

- **Egress / seed nodes:** well-connected seeders (the HTTPS mirror is
  already funded as fixed infrastructure; surplus adds extra seed
  capacity). They prioritise rare tiles, newly published models and
  launch-day rushes, so downloads stay fast when few people hold a model
  and less load falls on the upstream host. Can start in v1.
- **GPU nodes:** serve free whole-model requests (Phase 3a) and fill
  pipeline stages nobody donates (3b), cutting queue time for everyone.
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
- **Private mode:** boost GPU nodes serving chats run on attested
  confidential hardware with a published image (SPEC §10.1), so free
  network chat is private by default and "no logging" is checkable,
  not a promise. Free private capacity therefore grows with revenue;
  community mode on donors stays available as an opt-in.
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

Core stays free; no tracking ads; no paywalling local use; premium
never intentionally degrades the free swarm; monetization changes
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
  bytes/tokens never count (wash/farm resistance).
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
