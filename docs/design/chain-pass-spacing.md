# Even pass spacing on donor chains

Status: built, 25 Dec 2026. Pass times are recorded, every pass has the same
width, passes start on a beat, the requester gets one message per beat, and
filler hides where a reply ends (steps 1 to 5 below). On donors without a
graphics card the steps together go over the cost limit.
Covers the timing gap listed in [skippy-chain](skippy-chain.md) and required
by [06 #54](../../06-decisions.md).

## Intent

The relay cannot read a chain's messages, and their sizes do not show how many
tokens a pass covered. It can still see when each pass happens and how many
there are. That says roughly how long the reply is and, because predictable
text needs fewer passes, something about its kind. The goal is to leave the
relay one coarse number per reply: a length bucket.

## What the relay sees without spacing

| Signal | On a chain | Hidden? |
|---|---|---|
| Size of a pass | One bucket, 32 KiB for Qwen3 8B, with or without guesses | Yes |
| Size of a message to the requester | 282 bytes for one, two or three tokens | Yes |
| When each pass starts | As soon as the previous one returns | No |
| When tokens reach the requester | As soon as a pass finishes; no cadence | No |
| Tokens per pass, by counting messages | One message per pass: donor 0 gathers a pass's tokens for a fixed 10 ms | Yes |
| How long a pass takes | Longer for three tokens; about 85 ms against 55 ms in a CPU test on one machine | No |
| Number of passes | One message per pass on every link | No |
| Prompt length | Bucketed message sizes, and the time to the first token | Partly |

Whole-model replies already use a
[steady stream](shared-output-steady-stream.md). Chains do not. Donors in the
chain see their own passes in any case, so this protects against the relay and
anyone watching a connection.

## Limits on any solution

- Passes run one after another: a pass cannot start before the last one
  returns. On three GPUs through the public relay a pass took about 470 ms
  ([P7](../../spikes/results/P7-chain-guessing.md)).
- Donors are ordinary home connections. A 32 KiB message takes about 26 ms on
  a 10 Mbit/s upload.
- The beat must not depend on the text. It is fixed before the prompt is sent.

## Options

**A. Beat at the first donor.** Donor 0 starts a pass one beat after the last
one, or, if it is late, at the next sixteenth of a beat. Donor 0 sends the requester one
message per slot, empty if no tokens are ready. After the reply ends, filler
messages continue on every link to the next length bucket.

**B. Steady stream on every link.** Each link sends one full-size message per
short beat, with filler when nothing is waiting. This is what whole-model
replies do.

**C. Beat for the requester's messages only.** Tokens reach the requester on a
beat, as whole-model replies do. The links between donors stay as they are.

| | A. Beat at donor 0 | B. Steady stream | C. Requester only |
|---|---|---|---|
| Hides pass start times | Yes, except how late a slow pass is, to a sixteenth of a beat | Yes | No |
| Hides time per pass | Mostly: later donors still pass messages on when ready | Yes | No |
| Hides number of passes | To a length bucket | To a length bucket | No |
| Added delay per pass | The gap between a typical pass and the beat | About half a beat on each link: 150 ms for three links at 100 ms, 75 ms at 50 ms | None between donors |
| Upload per donor during a reply | About 0.5 Mbit/s, as now | 2.6 Mbit/s at 100 ms, 5.2 Mbit/s at 50 ms | As now |
| Changes | Daemon only | Daemon only | Daemon only |

Against a 470 ms pass, B adds about 32% at a 100 ms beat and 16% at 50 ms, at
5 to 10 times the traffic for donors and the relay. C leaves the main signal
in place: the relay carries the links too.

**Fixed-width passes** go with any of these. Every pass computes and sends
three tokens, with filler where there are fewer guesses, and the filler is
undone like a wrong guess. The time a pass takes then no longer shows how many
tokens were guessed. Messages are already padded for three tokens, so this
adds compute but no traffic. It needs a change in the Skippy fork. It does not
hide when passes happen or how many there are.

## Recommendation

**Fixed-width passes first, then option A.** Fixed width is the smaller change
and removes the signal tied most closely to the text. Option A then removes
the fine timing for little extra traffic, which matters on home connections.
Together they do not hide everything B does: a slow pass is still visible.

The limit is 10% more time per token for all steps together. If the full set
costs more, each step's cost and what it hides are reported and the choice is
made then.

The beat is the main trade-off. Too short, and most passes are late and show
roughly how long they took. Too long, and every pass waits.

- A late pass does not wait for a whole beat. Doing so doubles the time of a
  pass that is late by a moment, and took more than 80% more time per token in a
  test.
- The beat is one of a fixed list of values, each 2% above the one before. The
  relay learns how fast the route is, which it sees anyway.
- Donor 0 picks the median of 12 or more passes with made-up tokens, run when
  its stage has loaded. It depends on the donors and links and never on the
  prompt. The beat is kept while the stage stays loaded and its neighbours in
  the chain are the same, so only the first reply waits for this: about 12
  passes, or 2 to 5 seconds. A model that ends every made-up text at once gets
  a beat of 500 ms.
- Passes take longer as a conversation grows. They are then a few steps late,
  and the beat stays as it is.
- The requester's messages follow the same beat from the first token to the
  last. Each holds up to three tokens and says how many are real. A message
  without tokens does not count as progress, so a stalled reply still ends.
- Length buckets are powers of two, at least 32 and at most the longest reply
  the request allows. Every link carries that many passes and the requester
  gets that many messages.

## Order of work

1. Record how pass times vary on a real chain: median, 90th and 95th
   percentile, and one token against three. The requester now keeps these for
   each reply, on its own PC; with a beat they show when tokens arrived, not
   how long passes took. In four replies of 64 tokens between two hosts
   through the public relay, without guesses, the median was 357 to 365 ms,
   the 95th percentile 363 to 403 ms and the longest pass 392 to 423 ms. Runs
   across home connections are still needed. This
   sets the beats and the true cost. If the 95th percentile is far above the median, A costs more than it
   appears to here and B should be compared again.
2. Make every pass the same width. Built, see below. Models that do not guess
   already did.
3. Send the requester one message per slot, with a field for how many tokens
   are real. Built.
4. Start passes on the beat at donor 0. Built. With 3, this added 8.0% per
   token on GLM-4.7-Flash, in 33-token replies alternating with and without
   the beat, between a home PC and a server through the public relay (187 to
   202 ms). Part of it is a wait of up to one beat at the end of a reply, which
   counts for less in longer ones. The replies were the same.
5. Add filler and length buckets. Built, see below.

Each step works without the next. The number of passes is only bucketed after
step 5.

## Same-width passes

Where the first stage has fewer than two guesses, Skippy's `--verify-fill` adds
the current token again until the pass checks three. The last stage picks its
own token at every position, so filler is dropped like any wrong guess.

Milliseconds per token for Qwen3 8B in two stages through the public relay, in
40-token replies:

| Stages on | Text | Guesses as they come | Same width | No guessing |
|---|---|---|---|---|
| Two CPUs | prose | 226 to 252 | 250 to 280 | 350 |
| Two CPUs | lists | 139 | 140 | 341 to 350 |
| GPU and CPU, two home-type connections | prose | 165 to 185 | 162 to 188 | not measured |
| GPU and CPU, two home-type connections | lists | 91 to 92 | 94 | not measured |
| One GPU, both stages | prose | 162 to 181 | 155 to 175 | 254 |
| One GPU, both stages | lists | 91 to 97 | 91 | not measured |

On CPUs prose takes about 11% longer, which with the beat is more than the 10%
limit. Same-width passes are on for every donor all the same. The other way to
hide this signal, no guessing, costs far more, and a chain without filler
would stand out.

The text was the same as without filler in all but one run. That run, with both
stages on one GPU, gave two replies that were wrong from the first token, which
comes from the prompt and not from a guess. About 1,800 later replies on three
GPUs were right, more than half of them with same-width passes. The cause is
not known.

## Filler

After the last pass, donor 0 keeps sending passes that hold nothing. They
leave on the beat and are as large as real ones. Each later donor passes one on
after as long as one of its own recent passes took. No donor computes anything
for them, and Skippy does not see them.

- Skippy's first stage ends a reply with a message that the next stage answers.
  Donor 0's daemon answers it at once and sends it after the filler, so the
  relay does not see it early.
- The message with the last tokens says that the reply is complete. The app
  shows it as finished then, and the requester's daemon completes the filler,
  the closing and the receipts afterwards.
- The requester's next request ends the filler early and waits up to 5 seconds
  for the donors, which it may need again.
- Filler stops 30 seconds before the request's time runs out.

In five replies of 5 to 70 tokens on a three-stage chain on one PC, each link
carried 32 or 128 passes besides the prompt and the closing, all the same size.
Replies of 5, 20 and 31 tokens gave the same counts on a loaded chain. The
median time between messages differed by at most 1 ms before and after the end of
a reply. When the requester cut the filler of two more, the chain closed within
0.1 s. All seven replies were the same as from a single Skippy.

Between two machines through the public relay, with Qwen3 8B in three stages on
CPUs, replies of 5, 20 and 40 tokens also gave the same counts on every link,
and the text of a single Skippy. Passes with guesses were slower than the beat
there, so filler copies the last eight passes of each stage: the median time
between messages on a link was then 431 to 435 ms in filler, against 435 to 436
ms in the 20- and 40-token replies. With the last 32 it was 401 ms in the
20-token reply. A 5-token reply has two passes and is too short to compare.

What it does not hide:

- Filler repeats how the end of the reply was timed, while a real reply's
  timing can drift.
- A quick next message cuts the filler short. The relay then sees an upper
  bound on that reply's length that is tighter than the bucket.
- A cancelled or failed reply ends when it ends.
- A reply limited by the request's longest length can end below a power of two.

The donors stay reserved during the filler, for up to about the reply's own
length, or 32 passes for a short one. They compute nothing, but cannot serve
another chain.

All sides need the same version: an older donor ends the chain when filler
arrives, and an older requester refuses the message that marks the end.

## Acceptance

- Pass time does not differ between passes with and without guesses.
- Over at least 100 replies, pass start times on the first link sit on the
  beat, or on a sixteenth of it for passes counted as late.
- The number of messages on every link is a bucket size.
- With one beat, a short prompt and a long one, and plain and repetitive text,
  give the same spacing.
- Replies are the same as without spacing.
- The added time per token is measured after each step, and is at most 10% in
  all.

## Open questions

- **How long donors should stay reserved for filler.** Smaller buckets free
  them sooner and say more about the length.
- **Prompt processing.** Prompt length still shows in the first messages and
  in the time to the first token. It needs its own change.

## Later: two relays per route

Spacing limits what timing says. It does not change who sees it: every link of
a chain uses one relay, which sees the requester's address and the whole
chain's traffic. A route could use two relays:

- the first carries only the requester's session with donor 0;
- the second carries the links between donors.

The first then sees the requester's address but not the links between donors,
and the second the reverse. The first still sees when tokens reach the
requester, so this adds to spacing and does not replace it.

How much this helps depends on who runs the relays:

- **One operator, separate hosts, keys and logins:** a break-in at one relay
  exposes only its half. The operator, or anyone who can compel or impersonate
  the operator, can still combine both.
- **Two independent operators:** no single operator has both halves.

In both cases neither operator should run a donor in the route. A role
certificate proves a relay is a listed one; it does not limit what that relay
sees. The route also needs a rule for choosing the pair, and labels that say
who runs each.
