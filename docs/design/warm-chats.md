# Keeping chats warm

Status: proposed (27 Dec 2026). Stages 1 and 2 are written in the Skippy fork
and measured on processors; neither is released. No donor keeps anything
between replies yet.

## Intent

In a Shared chat every reply computes the whole conversation again, so the wait
for the first word grows with the chat. Donors that just answered should only
have to compute what is new.

## Where the time goes

| Step of a follow-up | Now | Grows with the chat |
|---|---|---|
| Load the layers | Skipped: a stage stays loaded for five idle minutes | No |
| Leases, links, planning | Under 1.1 s in the GPU test | No |
| Compute the conversation | Every reply, on every donor | **Yes** |

So conversation state comes first, and links that stay open come last.

## What must stay true

- Conversation state is held in memory only, never written to disk or logs.
- It counts toward the donor's memory share.
- It is dropped and overwritten after a few idle minutes, and at once when Shared mode stops,
  the lease is revoked or the stage unloads.
- Nobody can find out what somebody else asked by timing their own request.
- Donors between the first and the last still receive no token IDs.

## Approach

Skippy can already reuse the start of a prompt in a chain, but later stages
recognise a prompt by its token IDs. Turning that on as it is would send the
conversation to every donor.

Instead the first stage sends a **label** for each token. A label is a keyed
hash of the token and all tokens before it. The key is random, made by the
requester for one chat, and only the first donor receives it.

- The same start of the same chat gives the same labels, so stages can reuse it.
- Another chat has another key, so its labels never match, whatever its text.
- A repeated word gets a different label each time, so labels do not show how
  often a word occurs.

A later stage does learn that a request continues an earlier one, and how much
of it is unchanged. A relay can guess the same from the smaller messages.

| Alternative | Why not |
|---|---|
| Send token IDs to every stage | Every donor could read the chat |
| Keep the session open and send only new tokens | Breaks when a chat is edited or trimmed; needs its own bookkeeping on every stage |
| Requester carries the state | It is far larger than the text and grows with the chat |

## Stages

1. **Labels** (Skippy). Later stages key their caches by labels and compute
   without them. A labelled prompt does not use the shortcuts that repeat a
   kept token, so every reply is computed. A prompt that carries neither IDs
   nor labels is never cached: two of one length would look the same.
2. **Forgetting** (Skippy). Kept state gets an idle limit, set with
   `--prefix-cache-idle-secs`. State unused for that long is dropped and
   overwritten, which happens at most a quarter of the limit, or 30 seconds,
   late. The engine zeroes free attention cells and, once no request is running,
   its working buffers. Skippy zeroes larger blocks of its own memory as it
   frees them. If the engine cannot do this for a model, nothing is kept.
3. **Proof on a real chain.** The same chat with and without reuse, on two
   stages: same replies at temperature 0, time to the first word, memory, and a
   second chat with the same text that must not get faster. Also a chat that was
   edited, one that was trimmed, and a donor that lost its state.
4. **Daemon.** The requester makes a key per chat, asks the same donors first
   and falls back to any others. A chain reuses state only when every donor in
   it runs a Skippy with labels.
5. **Links.** Keep links and leases open between replies, if step 4 still leaves
   a wait worth removing.

Each stage can ship without the next one. Until stage 4 the prompt cache stays
off for donors.

## Measured

Qwen3 0.6B on processors, chains on one machine, 4,096 tokens of memory per
stage, one request at a time. Every reply matched the same request without
reuse, and no token ID was found in what later stages received.

| Request | Prompt tokens | First word before | With reuse | Tokens reused |
|---|---|---|---|---|
| First message | 900 | 3.9 s | 3.8 s | 0 |
| Second message | 964 | 4.1 s | 0.7 s | 896 |
| Third message | 1,048 | 4.4 s | 1.1 s | 896 |
| Edited halfway | 1,048 | 4.5 s | 2.8 s | 512 |
| Start trimmed off | 848 | 3.5 s | 3.5 s | 0 |
| Same text in another chat | 1,048 | 4.5 s | 4.5 s | 0 |
| Two chats taking turns | 654 | 2.9 s | 1.0 s | 512 |
| Three stages | 654 | 2.9 s | 1.0 s | 512 |
| With guessing | 654 | 2.9 s | 1.0 s | 512 |
| After the second donor restarted | 654 | 2.9 s | 1.9 s | 0 on that donor |
| The reply after that | 708 | 3.0 s | 0.7 s | 640 |

- The message for each word is the same size with and without reuse.
- With five chats and room for about four, the newest was reused and the oldest
  computed again. Both replies were right.
- Trimming the start of a long chat loses all reuse, because every label
  depends on the text before it.

Not measured: graphics cards, long prompts, large models, and real links.

### What is left in memory

The same model on two stages, with a limit of 10 seconds. After two messages the
donors' memory was searched for samples of the chat's state and for its token
IDs, then searched again once the limit had passed.

| Found | Without a limit | With a limit, after it passed |
|---|---|---|
| Chat state, either donor | All samples | None |
| Token IDs, first donor | 10 of 10 samples | 0 of 10 |
| Token IDs, second donor | None | None |

- What still differed from before the chat was about 1 MiB per donor. Two
  different chats left the same kind of data there: addresses, layer names and
  counters.
- A finer search of the first donor, for every run of three token IDs, found 2
  of 906. Blocks under 256 bytes are not overwritten.
- The next message was computed in full, with the same reply, and the one after
  it reused state again. The limit did not slow a reused message.
- With an engine that cannot overwrite, both stages kept nothing.

Not covered yet:

- Working buffers inside graphics drivers and graphics backends.
- On a donor that is never idle, the working buffers hold the latest requests.
- Models that keep more than plain attention state, such as Qwen4. With a limit
  they get no reuse.
- Shared mode stopping or a lease being revoked, which stage 4 has to handle.

## Open questions

- Decision 06 #51 allows state in memory with an idle limit, but its amendment
  limits chains to one reply. Stage 4 needs that amendment lifted, and
  [08](../../08-privacy-and-data-protection.md) updated with it.
- How long to keep state. Five minutes would match the loaded stage.
- How much of a donor's memory share may go to it, and whose is dropped first.
- Models with recurrent layers, such as Qwen4, resume only at saved points, so
  they may gain less. Their state also needs its own overwriting first.
- How to trim a chat that outgrows its context. Trimming a little on every
  message would lose all reuse each time; trimming more, less often, would not.
