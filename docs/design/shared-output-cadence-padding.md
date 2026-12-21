# Shared whole-model output: fixed cadence and size padding

Date: 20 Dec 2026. Status: implemented (P5 passes across hosts, see `spikes/results/P5.md`). During the cross-host run, padding-only frames turned out to seal smaller than real ones, so the donor also pads every output frame to the size of a worst-case frame for its batch, and (after the final review) widens the batch so one output takes at most 128 frames.

Since 06 #45, whole-model Shared routes run only on certified maintainer
nodes; volunteer donors serve model slices. This design covers that
maintainer whole-model path.

## Why

SPEC §10.2 says Shared-mode output sizes are padded to buckets and tokens
are sent in small batches on a fixed cadence. The relay sees the
requester's IP, so whatever sizes and timing reveal can be tied to them.
Cross-host P5 (`spikes/results/P5.md`) found the production donor does
neither: it sends every `gen_output` batch back to back (about 16 ms apart,
the relay round trip) once generation ends, and the number of frames
reveals the output length in 8-token steps.

## Goals

- Output frames leave the donor on a fixed cadence (default 50 ms,
  `sharedflow.DefaultBatchCadence`).
- The output token count on the wire is padded to the output bucket
  (`sharedflow.OutputTokenBuckets`), so the frame count reveals only the
  bucket.
- The requester gets exactly the real output; receipts, spot checks and
  top-k cover only real tokens.
- Cross-host P5 passes with these changes.

## Non-goals

- Streaming tokens as they are generated (approach B below).
- Hiding total generation time: the silent gap before the first output
  frame remains, a residual timing leak documented in 08 §5 and P5.md.
- Pipeline stage outputs (`stage_output`): tensor frames already use wire
  buckets; cadence for stages is separate work.
- Prompt token padding: the input frame's wire bucket already hides the
  prompt length to 1 KB / 4 KB granularity on the wire (P5 measured it).

## Approaches

- **A. Pace and pad after generation (chosen by the user).** Generate as
  today, then send batches on a fixed cadence, followed by placeholder
  frames up to the output bucket; the last frame carries the real length.
  Contained to the donor send loop, the requester receive loop and one
  protocol field. Adds latency: (frames − 1) × 50 ms, e.g. 150 ms for 48
  tokens at the default batch of 16 (64-token bucket, 4 frames), or 350 ms
  at the batch of 8 used in P5 (8 frames).
- **B. Stream on a fixed tick during generation.** A frame every tick from
  input onwards, filler when nothing is ready. Hides per-token speed, but
  total duration still reveals length, needs a live-token executor rewrite,
  sends far more frames, and gives no user benefit while the chat API
  returns whole replies. Not chosen.

## Design

**Protocol (`sharedproto`, encrypted inside frames):** `gen_output` gains
`out_len` (CBOR `out_len`, uint). It is required on the frame with
`done: true` and forbidden on others. It is the number of real output
tokens; the total tokens across frames must equal
`PadOutputTokens(out_len)`. Placeholder tokens are id 0 and come only after
all real tokens. Top-k entries may cover only steps `< out_len`. Spec 09
§5.2 documents the field.

**Donor (`sharednode.ServeWholeDonor`):** after execution, pad the output
with `sharedflow.PadTokenPayload`, split into batches of `MaxBatchTokens`,
and send batch *i* at `start + i × cadence` (`sharedflow.CadenceTimes`),
the first immediately. Waits honour `ctx`. `WholeDonor` gains
`Cadence time.Duration` (0 means `DefaultBatchCadence`). The receipt and
its digests stay over the real tokens only.

**Requester (`sharednode.RequestWhole`):** keeps accepting contiguous step
ranges; on the done frame requires `out_len`, checks `out_len ≥ 1`, total
== `PadOutputTokens(out_len)`, and every token from `out_len` on is 0;
otherwise fails with a content-free protocol error. It returns only the
first `out_len` tokens; the receipt uses those.

**Compatibility:** no fallback. Donor and requester ship together and the
protocol is pre-release; a requester without `out_len` support would treat
padding as output, and an old donor's done frame without `out_len` is
rejected. (Builder's call, flagged for the user.)

**Tests:** donor sends padded frames at the cadence (fake clock or short
cadence); requester strips padding and rejects missing/oversized `out_len`,
non-zero padding, wrong totals and top-k past `out_len`; receipt covers
real tokens; existing loopback relay tests still pass with a short cadence.

**P5 harness:** the cadence check expects 50 ± 10 ms; add a check that the
output frame count equals bucket ÷ batch size (8 for 48 tokens, 1 for 8),
then re-run across hosts and update `spikes/results/P5.md` and 08 status.

## Left to the builder

Helper placement, exact error text, and test layout.
