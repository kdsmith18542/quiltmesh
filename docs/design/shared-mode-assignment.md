# Shared mode assignment and routing

Status: built, tested in the lab (23 Dec 2026, CPU, one Linux machine:
[P6](../../spikes/results/P6.md)) and exercised in a live development rollout
(23 Dec 2026): ordinary volunteer chain donors and maintainer fallback stages
served real chats through the public relay, including a requester on a
separate network. Implements [06 #46](../../06-decisions.md) (assigned
slices), #52 (the tracker plans) and #59 (availability) for the donor chain
in [skippy-chain](skippy-chain.md) and the downloads in
[slice-downloads](slice-downloads.md). Covers C1 and C2 of
[speed-and-capacity](speed-and-capacity.md). Linux and Windows packaging and the app
screens are built, and public builds have Shared inference from alpha.12
(06 #66).

## Intent

A person turns on Shared mode, picks a share, and their PC starts helping
with no configuration file. Another person picks a model they have not
downloaded and chats with it.

**Goals**

- The tracker decides which donor holds which layers, and proposes the donors
  for each reply.
- Qwen3 8B works from the app, start to finish, before any other model.
- Maintainer nodes cover missing layers, so a route exists with few or no
  volunteers.
- The app says plainly what this PC is helping with and which models are
  ready.

**Non-goals (first version)**

- Donating from macOS: the chain worker runs on Linux and Windows. Asking
  works on every platform.
- Keeping a chain's links and leases open across replies. Each reply still
  opens fresh links and a lease, though the donor's stage workers stay loaded
  between replies and keep conversation state warm where the runtime supports
  it ([warm chats](warm-chats.md)).
- Donor-to-donor slice downloads; slices come from the mirror and the
  manifest's sources.
- Catalog chat models other than Qwen3 8B, Qwen4 35B A3B, GLM-4.7-Flash, Muse Glimmer 1.5 30B, Qwen3.5 9B, Kimi Linear 48B A3B and Inkling 2 Mini.

**Must not happen**

- A donor runs or downloads anything outside its own signed catalog, its
  share, or its disk limit because a tracker said so.
- A volunteer holds or runs a whole model.
- The app says "helping" when no verified slice is held and announced.
- The tracker stores prompts, requester identity or donor history.

## Approaches

| Approach | For | Against |
|---|---|---|
| **A. Tracker assigns layer runs** (chosen) | Overlapping runs back each other up; a leaving donor rarely breaks a model | The most tracker work |
| B. Fixed teams of donors | Simple to keep loaded | One donor leaving stops the team |
| C. Donors choose from a coverage list | The least tracker work | Donors rush to the same gap and download again |

## Shape

```
donor ──1 what can I hold?──▶ tracker      requester ──4 who can answer?──▶ tracker
donor ◀─2 layers 12–20────── tracker       requester ◀─5 donors + ranges── tracker
donor ──3 slice from mirror, verify, announce
requester ══6 chain through the relay══ donor 0 ▶ donor 1 ▶ … ▶ donor 0
```

## Donor: getting layers

1. When Shared mode is on and the share is above 0, the daemon asks each
   configured tracker in turn for an assignment. The request is signed by
   the node key and carries only: memory it can give (rounded down to
   256 MiB), CPU or GPU, runtime version, and the run it already holds. A
   donor without the disk space for every run it could get also sends what it
   can give, rounded down to 1 GiB; others leave it out.
2. The tracker answers with a manifest digest and a layer range, or with a
   reason for none: `too_small`, `no_disk`, `no_need` or `unsupported`.
3. The daemon checks the answer against its **own** signed catalog: the
   manifest is known and allowed for Shared mode, the range is valid and not
   the whole model, and its memory and disk need fit the donor's limits. A
   failed check is refused and shown as "no work right now".
4. It downloads and verifies the slice, then announces its range. A donor
   that already has the full file serves the range from that.
5. It asks again every 30 minutes and whenever the share changes. Losing the
   tracker changes nothing: it keeps its run and keeps trying.

No configuration file is needed. `-shared-donor-config` stays for tests and
maintainer nodes, and wins when both are present.

The daemon gives each chain session a fresh session ID, as other donor
sessions already do, and announces it. A donor with memory for more chats is listed again as soon as
it serves one, with a new session; one without is unlisted until a chat ends
([skippy-chain](skippy-chain.md#several-chats-on-one-donor)).

## Tracker: choosing layers

The tracker reads per-layer sizes from the signed manifests, whose tiles are
already labelled by layer, and a short ordered list of models enabled for
Shared mode. It keeps live state in memory only; entries expire.

- **Order of models:** fill the first model until every layer has two
  volunteers, then the next. Maintainer nodes do not count toward the two.
  After that, further donors go where volunteers are fewest, up to 64 per
  layer, because each extra copy lets a model answer more people at once.
- **Choice of run:** as many layers as fit the donor's memory, never the
  whole model, placed where the least-covered layers are and so that the
  fewest more donors of the same size fill the rest. The first and last
  runs are costed with the embedding and output head they also load. The last
  also stores the model's next-token prediction blocks and the embedding they
  read, which count toward its disk space only: donors run with that prediction
  turned off and do not load them. A table that Skippy reads from disk row by row (Qwen4's
  `per_layer_token_embd`) counts toward the disk space, not the memory, of
  the run holding the layer that uses it.
  The memory for a run is its tensors, the KV cache for 8,192 tokens and
  512 MiB of working space. A model can declare more; Qwen4 needs 256 MiB
  extra, while Muse Glimmer 1.5 30B and Qwen3.5 9B need 512 MiB more and
  Kimi Linear 48B A3B needs 2 GiB more. Qwen3.5 9B's header KV figure charges
  every block and conservatively covers its recurrent layers; Kimi Linear
  48B A3B's header does the same for its KDA blocks, charging all 27 blocks
  one 576-key, 72-value head (packed as 324 in the planner's single KV-head
  dimension). Inkling 2 Mini runs its [6,18) core three times per token: a
  run touching the core must contain all of it (cuts at 6 and 18 separate
  the prelude 0-6, core 6-18 and tail 18-24), memory charges core KV once per
  pass, and Skippy expands the core's visits on the helper that holds it.
  Once every layer has two volunteers, a further donor gets a run that leaves
  room for the KV caches of four chats, if there is one.
- **Smallest run:** the layer count divided by 8, rounded up (5 of Qwen3
  8B's 36), because a chain has at most 8 stages. A donor that cannot hold
  that gets `too_small`. Runs start on multiples of that size where the donor's
  memory allows, so that short runs still join up within 8 stages.
- **Promised runs count.** An assignment counts as coverage for one hour
  while the donor downloads, so simultaneous joiners get different layers.
- **Stay put.** A donor keeps its run unless its share no longer fits it, or
  its layers have at least three volunteers while others have none and the
  new run covers some of those. That second kind of move happens at most once a day per donor. The donor
  enforces the limit itself, so the tracker needs no history.

The assignment is a suggestion. A false memory claim gains nothing but a
larger slice to download. A donor that announces layers and fails to serve
them is skipped by the requester (below).

## Knowing the capacity

Capacity is counted from what donors sign and keep renewing, never from
settings.

- **Heartbeat.** A listed donor renews its announcement every 15 seconds and
  the tracker drops it 45 seconds after the last one, as for other donor
  routes. A PC that sleeps or loses its connection stops counting within a
  minute. A clean stop withdraws at once. A PC that only waits for work counts
  until its next assignment request is overdue, 35 minutes at most.
- **Every Shared mode PC with a share is counted**, including one that cannot
  help yet. The assignment request tells the tracker it is there, and
  `/v0/capacity` reports totals of helping, busy, getting a piece and waiting
  PCs, with no list of who they are.
- **The donor checks that it is seen.** After announcing, the daemon looks
  itself up in the tracker's donor list. The app shows "Seen by the network"
  with the time of the last check only when it found itself there; otherwise
  it shows the reason.

## Requester: getting a route

1. The app sends a chat to its own daemon. The daemon asks the tracker for a
   route for that manifest. The request carries no prompt and no identity.
2. The tracker returns an ordered list of donors' **signed** announcements,
   each with the layers to run. It prefers the fewest stages, then volunteers
   over maintainer nodes, and holds the chosen donors for 30 seconds so two
   requesters are not given the same ones. The hold ends when a donor lists a
   new session. Donors that serve fewer chats already are preferred.
3. The daemon verifies every signature, that each range lies inside what its
   donor announced, that the ranges cover the model with no gaps, and that no
   donor appears twice or is on the denylist. All donors must be on one
   relay.
4. It runs the existing chain request and streams the reply to the app.
5. If a donor fails before any text arrives, the daemon retries once, leaving
   out the donors that failed, or the whole chain when it is unclear which
   donor failed and enough others are free. If a donor reported a lost link and
   there is no route without it, the retry waits up to about 30 seconds for the
   donors to be listed again and uses it once more. After text has arrived, the partial reply stays
   and the app offers "Try again".
6. If no tracker can plan, the daemon plans from the plain donor list with the
   same code, which lives in a shared package.

### When a relay is down

A donor has an ordered list of relays (`-shared-relay` more than once, or
`backup_relay_urls` in a donor configuration file) and waits on one of them.

- It uses the first one that answers, checked when it starts, after a failed
  session and while it is on a backup.
- A donor waiting on a relay that stops answering leaves it once the usual
  repeats of a lost request have run out, about 12 seconds in all.
- On a backup it checks the first relay every 15 seconds and returns after two
  answers in a row, so that the donors of a chain gather on one relay again.
  A session that has a requester is never moved.
- The donor announces the relay it is on and requesters follow it, so they need
  no list. A reply that is running when its relay stops is lost.
- A donor that alone cannot reach the first relay waits on the backup, where it
  is of use only with others.

### When a tracker is down

The daemon takes several trackers (`-tracker` more than once), in order.

- Donors announce to all of them, each on its own, so every tracker lists the
  same donors. Trackers do not talk to each other.
- Requests, the availability list and assignments use the first that answers.
  Each gets 5 seconds. Requests and the availability list ask one that failed
  after the others for the next minute.
- "No route" from one tracker is final only when no other one that is up has a
  route: a tracker that has just started knows no donors until they announce
  again. "Full" is final, because the waiting line is the first tracker's.
- Holds and the waiting line are kept by one tracker. A requester that waits in
  the line of a tracker that stops starts again at the next one. If two
  trackers give out the same donor, that donor refuses the second request.

### When everything is busy

- If a model has full coverage but no free route, the tracker gives the
  requester a place in a waiting line: a random ticket, a position and when
  to ask again. The app shows "Busy, you're number 4 in line", explains that
  it retries automatically while the requester waits, and asks every 5
  seconds; a ticket not renewed for 15 seconds is dropped.
- The line holds at most 20 per model and a requester waits at most 5
  minutes. Beyond either, the app shows "Shared mode is full right now, try
  again soon", offers a model that fits this PC for Local mode and an
  "Open Share & donate" action; a missing-route error likewise shows the
  donors needed and the same action.
- One address holds at most 2 places and 2 held routes; someone waiting
  behind the same address keeps their place meanwhile. Addresses are kept in
  memory only while a ticket is live. Rate limits use a keyed digest of the
  address, with a key made when the tracker starts, and forget it after 20
  idle minutes.
- A relay that refuses a session because it is full is treated the same as no
  free route.
- When no full route exists at all, there is no line: the app shows how many
  more donors are needed.
- Donors going ahead of others uses the priority tokens of
  [12](../../12-identity-reciprocity-credits.md) and comes later.

Limits: 8,192 tokens of context and 1,024 tokens per reply. The first
version used 4,096 tokens of context. Requests need a donor whose announced
context covers the request; donors that announce less are left out.

## Maintainer nodes

A volunteer chain needs at least two donors, and one maintainer node may not
hold a large model whole. Two maintainer donors therefore each hold half of
Qwen3 8B and announce like any other donor, with their role certificate. The
25% limit (06 #45) applies to both together. The app labels a reply that used
them "helped by project servers".

Maintainer nodes serve one reply at a time and stay inside their operating
system limit however many people ask, so demand lengthens the line and never
the load. Volunteers are used first.

Both halves run under one operator, so such a reply gives no split exposure.
The Shared mode warning already says donors can read prompts.

## Messages

| Endpoint | Purpose |
|---|---|
| `POST /v0/assign` | Signed donor request; returns a range or a reason |
| `POST /v0/routes/announce` | Existing; gains `layer_start` and `layer_end` for stage `chain` |
| `GET /v0/chain?man=` | A proposed route (signed announcements with the range each runs), or a place in line, or a reason for neither |
| `DELETE /v0/chain?man=&ticket=` | Gives up a place in line or a held route |
| `GET /v0/capacity` | Per model: layers covered, whether a route is free now, people waiting, donors still needed; totals of donor PCs by state |

Both new announcement fields and the disk space are left out when empty, so
signatures from existing donors stay valid. The tracker rejects unknown fields, so it is
updated before any donor. Rate limits follow the existing announce limits, and
`/v0/chain` is limited per address to stop one client holding every donor.

The tracker accepts a donor's chain announcements and withdrawals only in the
order they were signed. New donor records are limited per address (a burst of
16, then one a minute), and places are reserved for verified project nodes.

"Donors still needed" is an estimate from a typical 1.5 GiB contribution.

## What people see

```
Shared mode   [on]     Share: 25%
Helping with: Qwen3 8B, layers 12–20 (0.9 GB)

Qwen3 8B       Ready in Shared mode
GLM-4.7 Flash  Needs 4 more donors
```

| State | Text |
|---|---|
| Asking or no need | "Shared mode on · waiting for work" |
| No tracker answers | "Can't reach the tracker" · "Trying again every minute." |
| The assigned layers do not fit this PC | "This PC can't use the model piece it was offered" · "Asking again within half an hour." |
| Downloading | "Getting a piece of Qwen3 8B · 40%" |
| Verified and announced | "Helping with Qwen3 8B, layers 12–20" · "Seen by the network 1 minute ago" |
| Graphics card could not load the layers twice in a row | the same title · "Using the processor: the graphics card couldn't load this piece." |
| Layers did not load three times in a row; the donor leaves for 10 minutes | "This PC couldn't load its model piece" · "Trying again in a few minutes." |
| Announced but not found | "The network can't see this PC yet", and "Couldn't reach the tracker." if so |
| Guard active | "Paused while you use your PC" (or on battery, or metered) |
| `too_small` | "At this level your PC can't hold a model piece yet" |
| Disk limit | "Not enough free disk for a model piece" |
| macOS | "Helping isn't available on this system yet. You can still use Shared mode models." |

In chat, a model not on this PC but ready in Shared mode can be opened
directly, with the existing Shared mode warning. A reply shows "Connecting to
donors…" while the chain loads.

Asking does not require donating: a share of 0 is allowed.

## Installers

Linux and Windows installers gain the pinned Skippy binary and its CPU and
Vulkan runtime, checked by hash. The app passes them and the tracker address to the
daemon. The governor opens the donor sandbox only while Shared mode is on. GPU
donation uses Vulkan, chosen from the bundled `skippy-vulkan/runtime` through
`-skippy-gpu-runtime`, and falls back to asking for a CPU assignment when the
GPU cannot be used or twice fails to load the stage.

## Constraints

- **Abuse reporting.** Every Shared mode answer carries an abuse report
  control backed by the private maintainer answer-report queue. Public builds
  have Shared inference from alpha.12 (06 #66).
- **Speed.** 06 #59 offers a model only when it is estimated to meet its
  speed targets. No estimate exists yet. Loading layers for each reply took
  18.7–20.6 s to first text and 3.9–4.0 tokens/s in the one-machine CPU lab
  run ([P6](../../spikes/results/P6.md)), over the 10 s target. The first
  version therefore shows "Ready in Shared mode · may be slow" when a route
  is free; 06 #59 carries the dated amendment.

## Tests

- **Assignment:** gaps filled first, simultaneous joiners get different runs,
  staying put, `too_small`, and first and last runs costed with their extra
  tensors.
- **Donor checks:** an unknown manifest, a whole-model range, and a range over
  the memory or disk limit are each refused.
- **Routes:** full coverage with overlaps, no repeated donor, over 8 stages
  refused, forged or widened announcements refused, and the same result from
  the tracker and the local fallback.
- **Failure:** a donor killed before the first token leads to one retry
  without it; one killed later leaves the partial reply.
- **Capacity:** a donor that stops renewing is gone after 45 seconds; a PC that
  cannot help is still counted as waiting; a donor not found on the tracker is
  not shown as seen.
- **Busy:** positions are in order, an abandoned place is freed, the line and
  per-address limits hold, and a full relay gives "busy".
- **Load:** 1,000 simulated requesters against a tracker, a relay and two
  slow stand-in donors on one machine: one reply at a time per listed session, bounded
  memory, and everyone else gets a place in line or a clear "full".
- **End to end:** a tracker, a relay, three donors with no configuration files
  and one requester on one machine; the reply matches the full model on
  greedy sampling.
- **Relay outage:** in the same setup with two relays, the first is stopped and
  started again; the donors move and return, and replies stay right.
- **By hand:** the same from the installed app, with a second PC asking. Done
  with three Windows donors ([skippy-chain](skippy-chain.md)).

## Order of work

Steps 1–4 are built and passed the P6 lab; step 5's Linux development
packaging is built and its maintainer and volunteer stages served live
development chats through the public relay. The daemon side stays off unless
`-shared-inference` and `-shared-relay` are given; development app builds
pass them automatically.

1. Tracker: assignment, chain planning and the capacity list. Built and live.
2. Daemon donor: automatic assignment, session rotation and status. Built
   and live.
3. Daemon requester: planned chains with streaming in the chat API. Built
   and live.
4. App: donor status, model availability and Shared mode chat. In public
   builds from alpha.12.
5. Maintainer nodes and the Linux and Windows installers. In public builds from
   alpha.12. Maintainer fallback and
   ordinary volunteer chain donors served live development chats and a
   cross-network requester.

Lab result (P6, 23 Dec 2026): three automatic donors with shares of 10/15/20%
covered all 36 Qwen3 8B layers, each holding a sparse slice (1,522 / 2,490 /
3,606 MiB against 4,794 MiB full) and the requester held no model file.
Three greedy replies matched the full model at 18.7–20.6 s to first text and
3.9–4.0 tokens/s; a simultaneous chat waited at position 1 and then answered;
a killed donor left capacity in 45 s. A follow-up live development rollout
covered cross-host/public-relay asking through ordinary volunteer and
maintainer stages with ordinary-donor labels and `projectServers` false on the
volunteer route. A GPU follow-up on one Linux host with one Vulkan donor and
two CPU donors passed the same P6 checks (3/3 greedy matches, waiting line,
capacity expiry in 45.1 s, GPU maximum 35 °C). A warm-stage follow-up kept
the Skippy stage workers loaded between replies and passed the same checks
with 3/3 greedy matches, a waiting line, and both simultaneous replies
correct; time to first text dropped from about 38 s to about 11 s after the
first reply. Not measured in these runs: cross-host GPU chains, Windows/macOS
donors, long context, MoE models or the speed targets.

Each step is usable in tests without the next.

## Next projects

macOS donors; keeping chain links and leases warm across replies; enabling
the other catalog chat models; a measured speed estimate; a headless CLI for
local and operator workflows ([plan](headless-cli.md)).

## Left to the builder

Decided during building: field names are in [SPEC](../../SPEC.md) §6 and the
tracker API; waiting requester retries every 5 s with a 15 s ticket expiry
and a 5-minute cap; the tracker loads the same `chainplan.Models()` list and
fill order as the daemon; the app polls `/api/shared/capacity` every 5 s
(daemon cache 15 s) and reads donor help from `/api/status`.
