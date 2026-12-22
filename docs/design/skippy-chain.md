# Skippy donor chain

Status: approved. Implements [06 #50](../../06-decisions.md) with the fork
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

- Speculative decoding, hedging and backup donors (06 #53, #55).
- Expert-group (MoE) splits, or platforms other than Linux.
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
- **Workers.** Each daemon starts one Skippy stage as a child under a second,
  narrower sandbox: a clean environment, the stream-only socket filter, the
  model file and runtime read-only, and no access to the daemon's state. It
  uses three fixed loopback ports, where its own daemon bridges to the links.
- **Planning.** Stage configs come from Skippy's planner, run on each donor.
  The offer carries every split point and the chain ID, so all donors plan the
  same split, and a donor refuses a plan that differs from its offer.
- **Model files.** A donor needs the whole model file and loads only its
  layers. Donating slices alone needs the planner to work from layer
  packages.

## Link setup and authentication

1. The requester sends `stage_offer` to each donor, naming the chain, the
   stage index and the layer range.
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
- Any stage failure ends the chain. The requester builds a new one and sends
  the conversation again from the start; the new donors recompute it. This
  replaces the per-stage rebuild of 06 #51 for chains.
- A link session lasts an hour; a longer conversation starts a new chain.
- A chain lease covers one reply, ten minutes at most. Opening the links and
  loading the layers has three minutes.
- A donor does not learn that a neighbour stopped from the link alone; the
  requester cancels the chain.
- All donors in a chain use one relay.
- A donor that dies without reporting is found by the reply stalling: 10 s
  between tokens, 60 s before the first.
- Links carry padded frames. Response cadence toward the requester follows
  08 §5 as today.

## Checking results

Each donor signs a receipt for its stage, including digests of the
activations it received and sent. Matching digests between neighbours show
that a link delivered what was sent. They do not show that a donor computed
honestly: the requester can ask a donor for one sampled step's activations
and replay that stage on another donor. Outputs can differ at near-ties
across hardware, so a mismatch is judged with a tolerance.

## Changes needed

| Area | Change |
|---|---|
| `sharedproto` | chain fields on stage offer and accept; link assignment and ready messages; digests in stage receipts |
| `sharedrequester` | build a chain, verify donor keys, hand out links |
| `qm-daemon` donor | bridge worker ports to links; worker lifecycle |
| `governor/supervisor` | more than one bind port (the first stage serves an API and receives the return) |
| Skippy fork | requester-chosen ranges in the planner (`--split-at`, `--run-id`); release builds for Linux (CUDA, Vulkan, CPU), pinned by hash and mirrored |
| Docs | amend 06 #51; SPEC §10 and 09 for the new messages |

## Confirmed with the fork

[T1-S2](../../spikes/results/T1-S2-chain.md):

- Three stages return tokens when each is given a config and a topology.
- The first stage takes and returns token IDs (`return_token_ids`), a change
  carried in the fork.
- The return link opens a connection per request, so a link carries
  successive connections.

Still to confirm: whether a stage can report activation digests; if not, the
daemon computes them from the bytes it forwards.

## Left to the builder

Message field names, port allocation, the timeout for chain setup and how
many failed chains to retry.

## Later

- The requester kit (06 #57) keeps token IDs off donors. It needs Skippy's
  first and last stages to work on hidden states instead of tokens.
- Speculative decoding (06 #53) and hedging (06 #55).
