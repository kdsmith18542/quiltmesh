# Shared output: steady stream with filler

Date: 20 Dec 2026. Status: implemented; P5 passes 7/7 (run 9, `spikes/results/P5.md`).
Builds on: [shared output cadence and padding](shared-output-cadence-padding.md)
(implemented; P5 passes 6/6, `spikes/results/P5.md`).

Since 06 #45, whole-model Shared routes run only on certified maintainer
nodes; volunteer donors serve model slices. This design covers that
maintainer whole-model path.

## Intent

In Shared whole-model inference an observer on the network path (the relay,
or anyone watching the donor's or requester's connection) can no longer
read content, frame sizes or frame spacing, but can still read **when the
reply starts and how long it lasts**. Today the donor generates the whole
reply, then sends it: the silent gap between the requester's input and the
first output frame equals prompt processing plus the whole generation,
which reveals roughly "long prompt" or "long reply", and over many
conversations builds a profile.

The goal is to shrink that signal to one coarse number per conversation: a
**duration bucket**. Fine-grained timing and volume are a known attack on
streamed AI replies (token-length and packet-timing side channels have
recovered reply text and conversation topics); the design must never move
in that direction.

## Goals

1. The first output frame leaves the donor a fixed, content-independent
   time after the input arrives, before any token is generated.
2. Output frames leave on one fixed beat (default 50 ms) from the first to
   the last, whether or not real tokens are ready. Frames with nothing
   ready are filler.
3. Every output frame of a conversation has the same wire size (the
   existing worst-case floor: full-width ids, top-k on every slot when
   top-k is sent).
4. The number of output frames is a bucket: after generation ends, filler
   continues until the frame count reaches the next bucket (powers of two).
   An observer learns only which bucket the stream duration fell in.
5. Real tokens are sent in the first frame slot available after they are
   generated, so the requester receives them progressively (groundwork for
   end-user streaming later).
6. Cancellation, receipts, top-k and the requester's fail-closed checks
   keep working: receipts and top-k cover real tokens only; a gen_cancel
   between frames still stops the donor; a cancelled donor still sends
   `gen_error` `cancelled`.

## Non-goals

- Streaming tokens to the end user through the requester's API or UI. The
  requester still returns the whole reply; it simply receives it
  progressively. (A later change.)
- Stage/pipeline mode output, prompt token padding, the input frame's
  timing (the requester sends it when the user submits).
- Hiding that a conversation happened, or its start time.

## Anti-goals (failure even if it "works")

- Any frame sent off the beat, or a beat that waits for the executor.
- Frame size, frame count or spacing that depends on content beyond the
  duration bucket and the session's fixed parameters (batch, cadence,
  top-k on/off).
- Per-token packets (plain streaming).
- A reply that is lost because the stream outlasts the wire lease.

## How it works

### Sender clock (donor)

On receiving `gen_input`, the donor starts two things:

- the **executor**, which generates tokens and hands each one (id plus its
  top-k entry, if any) to a queue as soon as it exists;
- the **sender**, which owns its own clock: frame *i* leaves at
  `t_input + i × cadence` (frame 0 immediately). Each frame takes up to
  `B` real tokens from the queue (`B` = the session's batch size), fills
  the remaining slots with token 0, and is sealed to the worst-case floor
  for `B` slots.

When the executor finishes, the sender keeps the beat. The frame that
carries the last real token is not special on the wire; the stream ends
with a `done` frame once the frame count reaches the next bucket
`F ∈ {1, 2, 4, …}` with `F ≥` frames needed. `out_len` on the done frame
is the total number of real tokens.

If tokens arrive faster than `B` per beat, they wait in the queue and the
stream simply lasts longer (still bucketed). `B` and cadence are fixed
before generation starts, from configuration only.

### Frame format

`gen_output` gains one encrypted field, `real` (count of real tokens in
this frame, `0 ≤ real ≤ B`). Every frame carries exactly `B` token slots;
the first `real` are real, the rest 0. `step_range` covers the real steps
only and may be empty (`from == to`) on a filler frame. Top-k entries are
only for real steps. `out_len` stays on the done frame only.

The requester fails closed (protocol error, no output) on: slots ≠ `B`
(B from the first frame, constant after), non-zero filler slots, a real
step gap or overlap, top-k outside the frame's real steps, a frame count on
the done frame that is not a power of two, `out_len` ≠ total real tokens,
`out_len` above the granted `max_tokens`, or more frames than its limit.

### Limits

- **Frame cap.** The stream is at most `Fmax` frames, counted from
  `gen_input`, where `Fmax` is the smaller of 1024 (51.2 s at 50 ms) and
  the largest power of two that fits the offer's `deadline_ms`. Both are
  fixed before generation and independent of content (deadline is the
  requester's choice); never derived from lease time left, which would
  vary with prompt size. If generation is still running at the last
  frame, the donor stops the executor and ends the stream with what it
  has (`done` on frame `Fmax`); the receipt covers the real tokens sent.
  The requester's frame limit is the same `Fmax`.
- **Wire lease.** The 60 s non-renewable lease (from accept) must cover
  the input exchange, a full 51.2 s stream and the receipt. The builder
  raises `sharedProtocolLeaseMs` so that at least 20 s remain for input
  and receipt (e.g. 90 s), checking it against the protocol's
  `expires_ms` limits.
- **Requester deadline.** The requester's overall timeout must cover its
  `deadline_ms`-capped stream plus the receipt; its default deadline rises
  accordingly.
- `B` must keep up with fast donors: `B / cadence` should exceed the
  fastest expected generation rate (8 tokens per 50 ms = 160 tokens/s).
  Default `B` stays the configured batch, minimum 8.

### Executor

The Shared token executor must hand out token ids as they are generated.
Today it streams text, then re-tokenizes the full reply at the end
(`infer.chatSharedTokens` → `/tokenize`), so ids only exist at the end.
The Shared path always asks llama-server for logprobs, so every streamed
token carries its id; those ids become the output and the end-of-reply
re-tokenization goes away. A streamed token without an id fails the
request (never guessed). Spot-check replay compares the same ids.

A streaming executor interface (one callback per token) is added; the
existing whole-output executor interfaces stay for tests and simple
executors and feed the queue all at once at the end. That keeps the wire
property (the sender's beat does not depend on it) but gives no
progressive delivery.

**Top-k is fixed up front.** Whether top-k is sent, and its width `k`
(`sharedLogprobsTopK`, 8), are fixed from configuration before frame 0;
the size floor uses them from the first frame. If the executor cannot map
a step's top-k, that step is sent without a top-k entry (frames keep the
same floored size); spot-check data may then be partial.

### Sender timing rules

- Frame *i*'s scheduled time is `t_input + i × cadence`, absolute. A frame
  that cannot leave on time (slow relay POST) leaves as soon as it can and
  later frames keep the absolute schedule, so network delay never shifts
  the stream; it never depends on content.
- The cancel check between frames uses a short timeout (well under one
  beat) so it cannot push frames off the schedule.

### Errors after the stream has started

Admission already happens before `gen_accept`. Any executor error after
frame 0 (governor preemption, foreground pause, lease renewal lost,
llama-server failure, or admission inside the executor) ends the stream at
once with `gen_error` as today, and no receipt. This reveals when the
donor's own situation changed, not anything about the requester's content.

### Done frame

The done frame is the last of the `F` frames, may be filler (`real` 0,
empty step range), and is floored to the same size as the others
including its `done` and `out_len` fields.

### Rollout

No backward compatibility, as in the earlier design: the protocol is
pre-release and every peer upgrades together. Old requesters reject filler
frames; replays on old donors would mismatch the new output ids.

### Cancel and receipts

Unchanged in principle: after each frame but the last, the donor checks
the relay once without waiting and stops on `gen_cancel`; frames are never
cut off mid-send; a cancelled donor sends `gen_error` `cancelled`. Receipt
units, steps and digests cover real tokens only.

## Approaches considered

1. **Steady stream with filler, duration bucketed (chosen).** Hides prompt
   time and output length behind one duration bucket; gives progressive
   delivery. Costs: a protocol field, a concurrent sender, more frames on
   slow donors, and up to 2× added latency at the end of the stream
   (rounding up to the bucket).
2. **Generate, then wait for a time bucket.** Small change, same duration
   bucketing, but no progressive delivery and the full wait sits before
   the first frame.
3. **Plain streaming.** Fastest, but exposes prompt time and per-frame
   generation rate: worse privacy than today. Rejected.

## Decided by the user

- Approach 1.

## My calls (correct me)

- Duration buckets are powers of two in frames (≤ 2× rounding). Finer
  steps would cut latency but reveal more.
- First frame leaves immediately on input (it is filler unless the model
  is extremely fast).
- End-user streaming is a separate change.
- Frame cap 1024 or the offer deadline, whichever is smaller; wire lease
  raised to cover it; longer generations are cut at the cap.
- Late frames keep the absolute schedule; the cancel check gets a short
  timeout.
- Top-k on/off and `k` fixed from config before the first frame.
- Executor errors mid-stream end it with `gen_error` at once, no receipt.
- Shared path always requests logprobs to get token ids; a missing id
  fails the request.

## Left to the builder

- How the sender and executor share the queue and how the executor is
  stopped at the frame cap.
- Confirming llama-server's stream gives a token id for every generated
  token with logprobs on, including the raw-text (`reasoning_format: none`)
  path.
- Updating P5: the first output frame's delay from input must be the same
  across prompt sizes; the frame count must be a power of two; spacing
  stays 50 ms; sizes stay uniform. Then re-run across hosts.
- Updating 08 and 09 to describe the new residual leak (duration bucket).
