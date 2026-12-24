# Even pass spacing on donor chains

Status: proposed, 24 Dec 2026. Only the recording of pass times is built.
Covers the timing gap listed in [skippy-chain](skippy-chain.md) and required
by [06 #54](../../06-decisions.md).

## Intent

The relay cannot read a chain's messages, and their sizes do not show how many
tokens a pass covered. It can still see when each pass happens and how many
there are. That says roughly how long the reply is and, because predictable
text needs fewer passes, something about its kind. The goal is to leave the
relay one coarse number per reply: a length bucket.

## What the relay sees today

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

**A. Beat at the first donor.** Donor 0 starts a pass only on a fixed beat. A
pass that misses its slot waits for the next. Donor 0 sends the requester one
message per slot, empty if no tokens are ready. After the reply ends, filler
messages continue on every link to the next length bucket.

**B. Steady stream on every link.** Each link sends one full-size message per
short beat, with filler when nothing is waiting. This is what whole-model
replies do.

**C. Beat for the requester's messages only.** Tokens reach the requester on a
beat, as whole-model replies do. The links between donors stay as they are.

| | A. Beat at donor 0 | B. Steady stream | C. Requester only |
|---|---|---|---|
| Hides pass start times | Yes, except missed slots | Yes | No |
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
Together they do not hide everything B does: a slow pass that misses its slot
is still visible.

The limit is 10% more time per token for all steps together. If the full set
costs more, each step's cost and what it hides are reported and the choice is
made then.

The beat is the main trade-off. Too short, and passes miss slots, each costing
a whole extra beat. Too long, and every pass waits.

- The beat is one of a few fixed values, for example 250, 350, 500, 700 and
  1,000 ms.
- Donor 0 picks it from passes with made-up tokens while the chain is being
  set up, so it depends on the donors and links and never on the prompt.
- Length buckets are powers of two in slots, as for whole-model replies. The
  requester has the full text before the filler starts, so the wait is not
  the user's, but the donors stay busy for up to twice the reply's length.

## Order of work

1. Record how pass times vary on a real chain: median, 90th and 95th
   percentile, and one token against three. The requester now keeps these for
   each reply, on its own PC; runs across real donors are still needed. This
   sets the beats and the true cost. If the 95th percentile is far above the median, A costs more than it
   appears to here and B should be compared again.
2. Make every pass the same width.
3. Send the requester one message per slot, with a field for how many tokens
   are real.
4. Start passes on the beat at donor 0.
5. Add filler and length buckets.

Each step works without the next. The number of passes is only bucketed after
step 5.

## Acceptance

- Pass time does not differ between passes with and without guesses.
- Over at least 100 replies, pass start times on the first link sit on the
  beat, apart from counted misses.
- The number of messages on every link is a bucket size.
- With one beat, a short prompt and a long one, and plain and repetitive text,
  give the same spacing.
- Replies are the same as without spacing.
- The added time per token is measured after each step, and is at most 10% in
  all.

## Open questions

- **Whether donors should stay busy for filler.** Without it the number of
  passes stays visible.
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
