# Connecting while you type

Status: written, and timed with a real model over real links. Not released.

## Intent

A Shared reply waits for a chain to be set up before its first word: every
donor is offered its layers and linked to its neighbours. In a local test with
three donors and 100 ms relay round trips, that was about 0.9 s of the 1.5 s
before the first word. The set-up can happen while the message is typed.

## How it works

- When a Shared message is started, the app tells its daemon the chat's name
  (`POST /api/models/{id}/shared-prepare`). No text is sent.
- The daemon finds a route and sets the chain up as for a reply, then holds it.
- Send uses the held chain if the model, chat and reply settings are the same.
  The prompt goes out at once. Each chain still runs one reply, and receipts are
  unchanged.
- A held chain that no longer works is replaced without counting it against a
  donor.

## Measured

Qwen3 0.6B on processors, a 1,200-token prompt, one donor in Asia and one in
Poland with the requester in Asia, through a public project relay.

| Reply | First word, set up on send | First word, set up while typing |
|---|---|---|
| 1 | 19.5 s | 15.0 s |
| 2 | 19.0 s | 14.8 s |
| 3 | 19.4 s | 15.2 s |

- Connecting was about 2.2 s of the difference. The rest is most likely the
  wait for the previous reply's filler to end, which now happens while typing;
  these requests were sent back to back.
- Replies matched. A chain dropped unused counted as no failure, and another
  chat's kept state survived it: its next message took 9.8 s to the first word
  against 19.7 s in a new chat.
- `TestRealChainPreparedAhead` repeats this; see `shared_chain_real_test.go`.

## Limits

- One held chain at a time, for at most one minute.
- It takes a place on each donor while it waits. It never waits in line for one.
- It is set up only if every donor announces `:standby` in its capability class.
  Such a donor treats a `stage_cancel` with the reason `user_cancel` as no
  failure. Older donors would drop kept chats and pause before listing again.
- Starting a message also ends the filler of the previous reply, which Send
  would do anyway.

## What others learn

The tracker, the relay and the donors see a chain being set up when typing
starts, and see it dropped if nothing is sent. None of them gets any of the text
before Send.

## Not done

- Keeping links open after a reply. Time it with this in place first.
