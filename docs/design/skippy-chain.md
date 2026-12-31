# Skippy donor chain

Status: released in public alpha.12 for Linux and Windows (CPU and Vulkan),
with Skippy `qm-v0.80.18-17` pinned; lab-tested on CPU, Vulkan/CUDA GPU and
warm-stage runs
([P6](../../spikes/results/P6.md), 23 Dec 2026) and exercised through the
live daemon path. Implements [06 #50](../../06-decisions.md) with the fork
of Skippy evaluated in [t1-skippy-evaluation](t1-skippy-evaluation.md).

## Intent

A Shared mode request for a model too large for one donor runs as a chain
of Skippy stages on donor machines, fast enough to be usable over the
relay. Speed is the reason for this shape.

## Goals

- Donors run contiguous layer ranges of a signed catalog GGUF, launched and
  confined by the daemon, within their donation share.
- Activations travel donor to donor over the relay; no peer learns an
  address.
- The requester chooses the donors, authenticates every link and receives a
  receipt from each.

## Non-goals (first version)

- Hedging and backup donors (06 #55).
- Expert-group (MoE) splits, or donors on macOS.
- Keeping the donor from reading the text. The first and last stages handle
  tokens, so the Shared mode warning is unchanged.
- Removing the ONNX stage path, which stays until this one reaches parity.

## Approaches

| Approach | Legs per token, 2 stages | Trade-off | Outcome |
|---|---|---|---|
| Donor chain | about 4 | New donor-to-donor links; uses Skippy's own stage protocol | **Chosen**, for speed |
| Through the requester, as ONNX stages do now | about 8 | Simpler trust and per-stage checking; needs a wrapper over Skippy's runtime | Slower |
| Requester runs the first stage | about 4 | The requester must hold model weights | Breaks 09 §1 |

## Shape

```
requester ──control── donor 0 ──link──▶ donor 1 ──link──▶ donor N-1
    │                   ▲                                    │
    │                   └────────── return link ─────────────┘
    └──control── donor 1 … donor N-1
```

- **Control sessions.** The requester holds one encrypted session with every
  donor, as today: offer, accept, cancel, errors and receipts. Prompt tokens
  go in, and output tokens come back, on the session with donor 0.
- **Data links.** Each link is its own relay session carried by
  `internal/stagelink`: `i → i+1`, and one from the last donor to donor 0
  for predicted tokens. N stages use N links.
- **Return link only.** A last stage that cannot use its return link does not
  send predicted tokens back through other stages, and the reply fails. With
  two stages the stage before the last one is donor 0, which receives the
  tokens anyway. The fork enforces this from release `qm-v0.80.18-7`.
- **Workers.** Each daemon starts one Skippy stage as a child under a second,
  narrower sandbox: a clean environment, the stream-only socket filter, the
  model file and runtime read-only, and no access to the daemon's state. It
  uses three fixed loopback ports, where its own daemon bridges to the links.
  Skippy's disk KV cache is off. Its prefix cache is on, in memory and with an
  idle limit, only for chains that [keep a chat warm](warm-chats.md).
- **Planning.** Stage configs come from Skippy's planner, run on each donor.
  The offer carries every split point and the chain ID, so all donors plan the
  same split, and a donor refuses a plan that differs from its offer. The
  planner gets the file's signed SHA-256 (`--source-sha256`), so it does not
  read the whole model for each plan. Plans use stored GGUF layer ranges:
  for a looped trunk such as Inkling 2 Mini (blocks 6–17 run three times),
  the helper holding the core runs all its passes and keeps their state; a
  cut inside the core is refused.
- **Model files.** A donor loads only its layers. With a layer range it
  downloads only what they need, as a [sparse file](slice-downloads.md);
  it never downloads or stores the whole model file.

## Link setup and authentication

1. The requester connects to each donor and checks that the donor's node key
   signed the handshake. It then sends `stage_offer`, naming the
   chain, the stage index and the layer range.
2. Each donor accepts with a fresh X25519 key per link, signed by its node
   key over the manifest, chain, stage index, link and direction.
3. The requester sends each donor its links: session ID, relay ticket, the
   neighbour's node ID, signed key and signature.
4. A donor opens a link only if the signature verifies for that node ID, and
   the peer's handshake key equals the signed one. A relay cannot
   substitute itself.
5. When every donor reports ready, the requester sends input to donor 0.

A donor accepts no connection from another donor outside a chain that one of
its own control sessions set up. A requester can name any neighbour, but the
worker still runs only the signed slice within the governor's caps.

## Limits and failures

- Every stage is admitted and metered by the governor as ONNX stages are.
  Revoking a lease, turning Shared mode off or a failed link stops the
  worker and closes all its links.
- Any stage failure ends the chain. Before any text arrives the requester
  retries once, excluding the failed donors; the new donors recompute the
  reply from the start. When the failure does not show which donor caused it,
  such as a reply that stalls, the retry excludes the whole chain if enough
  other donors are free, and otherwise only the donor that reported it. A donor
  that reported a lost link may be used once more, in a new session, if there is
  no route without it. After text has arrived the partial reply stays and the
  app offers "Try again". This replaces the per-stage rebuild of 06 #51 for
  chains.
- A link session lasts an hour; a longer conversation starts a new chain.
- A chain lease covers one reply, ten minutes at most. Opening the links and
  loading the layers has three minutes. A donor then has 30 seconds to report
  that it failed, after which the requester gives up on it.
- A donor does not learn that a neighbour stopped from the link alone; the
  requester cancels the chain.
- All donors in a chain use one relay.
- When a stage crashes after loading, the donor logs its exit status and the
  failed check or panic location. The rest of what it printed is left out,
  because it could hold part of a conversation.
- A donor that dies without reporting is found by the reply stalling: 10 s
  between tokens; before the first, 60 s plus about 0.15 s for each prompt
  token, within the lease. Skippy's own limits on a quiet neighbour are raised
  to ten minutes, because a slow donor can compute a long prompt for longer
  than their 30 s.
- Every message a stage sends to the next one is padded to one size: the
  bucket that holds a pass of up to three tokens. The size follows from the
  model's width, times its parallel residual streams if it has them
  (`hyper_connection.count`), which each donor reads from its own model
  header. Prompt messages are larger and fall into larger buckets. Tokens go to the
  requester in messages of one size, one per beat of the chain
  ([chain-pass-spacing](chain-pass-spacing.md)).

## Several chats on one donor

A donor whose share has the memory serves up to four chats of one model piece at
once. They use one loaded stage, in which each has a KV cache of its own, and
take turns: their words are not computed in one pass, because each chat would
then wait for the slowest link of all. While one chat's prompt is computed, the
others get their turns between slices of it, 32 tokens long on a processor and
16 on a graphics card.

- Each chat keeps its own session, relay session, links and receipts. The
  donor's chats share one governor lease, and losing it ends them all.
- A chat can join only with the same layers, neighbours' split, context and
  model. While a donor serves, it therefore announces the layers it has loaded,
  and how many chats it serves (`queue_position`).
- Skippy opens its links to the next stage without saying for which chat, but
  every message names its session. The daemon starts each reply in a random
  session, reads the session of each message, gives the link to the chain that it
  belongs to, and closes a link that turns to another chain's session. The first
  stage's links end with the reply.
- When a chat fails, nobody else joins that stage. It is stopped once the other
  chats are done. If a stage with room for several chats does not load, the
  donor halves the number.
- Where a chat lies in memory changes how sums round, which can tip a near tie, so
  a reply at temperature 0 can differ from the one the chat gets alone.
- Maintainer nodes serve one chat at a time.

## Several tokens per pass

- The first stage guesses up to two tokens from text already in the
  conversation (prompt lookup). No other donor sees more text.
- With `-chain-draft`, on by default, the first stage of a Qwen3 8B chain
  guesses with Qwen3 0.6B instead, which it holds whole. It does so only where
  the donor's share has room for that model beside its layers, and falls back
  to prompt lookup otherwise. The flag needs a Skippy that steps the draft back
  after a rejected guess (`60fb721f`): without that, the time between passes
  shows how many guesses were right. On two real GPU donors it cut decode time
  by 1.3 to 2.2 times with the same greedy replies; `-chain-draft=false` turns
  it off.
- The last stage samples its own token at every position and a guess is kept
  only where the two are equal, so no guess is accepted that the model did
  not pick itself (06 #53). A reply can still differ from one without
  guessing: several tokens in one pass round differently, which can tip a
  near tie. With up to two guesses per pass, 53 of 200 Qwen3 8B replies
  changed at temperature 0 in a one-GPU test
  ([results](../../spikes/results/P7-chain-guessing.md#replies-that-guessing-changes)).
- Guessing is off for Qwen4 35B-A3B. On GPUs, a pass that checks guesses took
  it longer than one that does not, and no prompt gained from guessing. Its
  messages are padded for one token.
- A model's own next-token blocks, which Qwen4 has, are switched off. The
  first stage does not use their guesses, and running them took about 60 ms a
  pass on Qwen4 without guessing.
- A pass checks at most three tokens, and fewer when three would need more
  than twice the padding bucket of one token. Every pass uses the larger
  bucket, so message sizes do not show guessing (06 #54). For Qwen3 8B the
  bucket is 32 KiB.
- Passes start on a beat ([chain-pass-spacing](chain-pass-spacing.md)). The
  relay still sees roughly how late a slow one is. Every pass checks as many
  tokens, with repeats of the current one where there are too few guesses, so
  its time does not show guessing. Filler rounds up how many passes there are to
  a power of two.
- An accepted guess is confirmed by a field in the next message rather than by
  a message of its own.

## Choosing tokens

A Shared chat uses the sampling its catalogue entry advises, with a new random
seed for every reply. A chain request carries temperature, top-p, top-k and the
seed. Min-p and a presence penalty have no field: the first stage turns min-p
off, and no chain model needs a presence penalty. A caller that sends its own
`sampling` keeps it, and an empty one always takes the most likely token.
Checked on real donors (27 Dec 2026, RTX 1080 Vulkan + CPU server): advised
sampling gave valid replies, one explicit seed gave the same text with draft
guessing on and off (decode 1.06 s against 2.19-2.32 s), and another seed
changed it.

## Activation format

Stages send activations as bf16, two bytes a value instead of four. The
rounding is small but not lossless: seven Qwen3 8B replies of 24 tokens at
temperature 0 were the same as with 32-bit activations, and two of three
at temperature 0.7 took another word after 15 or more. Skippy's 8-bit formats changed
three and five of the same seven and are not used
([results](../../spikes/results/P7-chain-guessing.md)).

## Token IDs between stages

Stages after the first compute from activations. The first stage sends zeros
in place of token IDs, unless sampling depends on earlier tokens (repetition
penalties, a grammar or a reasoning budget), which chain requests do not set.

The last stage has to compare guesses with its own choices. The first stage
sends it a random key for the reply over the return link, which no other donor
carries, and masks the guesses with a pad made from that key and the pass
number. Donors in between forward them unread.

The first and last stages still handle text, and a donor who holds the whole
model can partly invert activations.

## Checking results

Each donor signs a receipt for its stage, including digests of the
activations it received and sent. Matching digests between neighbours show
that a link delivered what was sent. They do not show that a donor computed
honestly: the requester can ask a donor for one sampled step's activations
and replay that stage on another donor. Outputs can differ at near-ties
across hardware, so a mismatch is judged with a tolerance.

Several-chat follow-up (30 Dec 2026): four Qwen3 8B chats at once on two
graphics cards matched all four solo replies, took 22.3 s against 77.1 s for
the sum of solo runs, queued up to three chats on one donor and kept graphics
memory unchanged. A long prompt beside three small chats kept their longest
pause at 0.31–0.51 s with 16-token graphics prompt slices; 32/64/128-token
slices paused them 5.8–6.2 s, matching the 256 KiB to 1 MiB padding-bucket
boundary for 8 KiB/token activations. Processor slices stay at 32 tokens.

## Built changes

| Area | Change |
|---|---|
| `sharedproto` | chain fields on stage offer and accept; link assignment and ready messages; digests in stage receipts |
| `sharedrequester` | plan and verify a chain, verify donor keys and ranges, hand out links, wait in line, retry once before text |
| `qm-daemon` donor | bridge worker ports to links; worker lifecycle; automatic tracker-assigned slices; a per-donor warm stage pool reuses a loaded Skippy worker across replies for the same stage geometry (5 min idle); up to four chats share one loaded stage when memory allows (taking turns, with 32-token CPU and 16-token GPU prompt slices); the worker's own listener ports stay allowed for its readiness probe |
| `governor/supervisor` | more than one bind port (the first stage serves an API and receives the return) |
| Skippy fork | requester-chosen ranges in the planner (`--split-at`, `--run-id`) and a known file digest (`--source-sha256`); warm prompt labels and idle forgetting; kept draft context under `prompt_cache_key`; release builds for Linux (CUDA, Vulkan, CPU), pinned by hash |
| Docs | amend 06 #51; SPEC §6 and §10, 09 and the assignment design for the new messages |

## Confirmed in the lab

[T1-S2](../../spikes/results/T1-S2-chain.md):

- Three stages return tokens when each is given a config and a topology.
- The first stage takes and returns token IDs (`return_token_ids`), a change
  carried in the fork.
- The return link opens a connection per request, so a link carries
  successive connections.

[P6](../../spikes/results/P6.md) (23 Dec 2026, CPU, one Linux machine):

- Three automatic donors with no configuration files covered all 36 layers of
  Qwen3 8B with shares of 10/15/20% and ranges 5–19, 18–36 and 0–30.
- Donor sparse slices allocated 1,522 / 2,490 / 3,606 MiB against a 4,794 MiB
  full file; the requester held no model file.
- Three greedy replies matched the full model, taking 18.7–20.6 s to first
  text and about 3.9–4.0 tokens/s. A second simultaneous chat waited in line
  at position 1 and then answered correctly.
- Killing a donor with unique layers removed its coverage from capacity in
  45 s.
- Not measured in P6: GPU/Vulkan chains, cross-host or NAT runs, the public
  relay, Windows/macOS donors, maintainer labels, long context, MoE models or
  the speed targets.

GPU follow-up (23 Dec 2026): the same P6 checks passed on a remote Linux host
with one Vulkan donor (RTX 3090, layers 5–19) and two CPU donors (layers
18–36 and 0–30): 3/3 greedy matches, waiting line, capacity expiry in 45.1 s
and GPU maximum 35.0 °C.

Warm-stage follow-up (23 Dec 2026): keeping the Skippy stage workers loaded
across replies passed the same P6 checks on a remote CPU-only Linux host
limited to one CPU core: 3/3 greedy matches, waiting line with both
simultaneous replies correct, and donor-loss capacity; time to first text
dropped from about 38 s on the first reply to about 11 s on warm replies.
The run caught a sandbox bug: Skippy's startup readiness probe connects to
its own listener port, so the worker sandbox must allow that port alongside
the bridge port.

Live development rollout (23 Dec 2026): a requester on a separate network
received a greedy Qwen3 8B reply through the public relay from two ordinary
volunteer stages (ordinary-donor labels, `projectServers` false), and
maintainer fallback stages also served replies with project-server labels.

Cross-host GPU test (27 Dec 2026): two consumer GPUs on different
hosts (RTX 3090 and RTX 5060 Ti) ran Qwen3 8B split into two automatic sparse
slices through the daemon's Shared chat path, a test tracker and the public
relay with Skippy `-13` (Vulkan). Both donors reached helping with coverage
36/36. With `-chain-draft` on and off, five greedy replies matched exactly;
draft guessing cut decode time 1.3–2.2 times, at 1.9–2.8 tokens per pass
against 1.0–1.1. Cold setup with the draft took 27 s; warm setup was under
1.1 s.

Windows donors (27 Dec 2026): three PCs with the installed app (Windows 10 and
11, development build) downloaded their slices and covered all 36 layers
of Qwen3 8B through the public tracker and relay. A Linux requester got a
correct reply in 95 s, 67 s of it loading, and the next one in 29 s with the
stages warm. The installed Windows app has also been the requester. On a
GTX 1050 Ti, a two-stage chain of Qwen3 0.6B passed with Vulkan.

## Decided during building

Message fields are in [SPEC](../../SPEC.md) §6 and §10 and
[09](../../09-shared-inference-routing.md) §5.3.2; stage loopback ports are a
base plus three; chain setup is bounded at three minutes; one failed chain is
retried before text arrives, while a failure after text keeps the partial
reply.

## Later

- The requester kit (06 #57) keeps token IDs off donors. It needs Skippy's
  first and last stages to work on hidden states instead of tokens.
- Hedging (06 #55) and longer guesses.
- 8-bit activations. They would halve link traffic again and need an
  evaluation of the replies they change.
- Keeping a chain's links and leases open between replies.
