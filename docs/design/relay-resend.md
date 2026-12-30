# Resending over the relay

Status: built.

## Intent

A home connection sometimes drops or stalls for a few seconds. A Shared mode
reply should carry on afterwards instead of being lost.

## Problem

Each frame crosses the relay in two requests: the sender posts it and the
receiver fetches it with a long poll. Either request can fail, or hang until a
time limit ends it.

- After a failed post the sender cannot tell whether the relay stored the
  frame. Posting it again could deliver it twice, which the receiver treats as
  a replay, so any failure ended the session.
- The relay removed a frame when it handed it over. If that answer was lost,
  so was the frame.
- All requests share one HTTP/2 connection, so a dead connection stops
  everything until a time limit ends it.

A test with half of a model on a home cable connection saw one 32 KB upload
hang for 60 seconds and end the reply.

## Goals

- Either request can be repeated with the frame still delivered exactly once
  and in the same order.
- One lost request is repeated within a few seconds, inside the 10 seconds a
  requester waits for a silent reply.
- Old and new clients and relays work together, without resending when one of
  them is old.
- The relay keeps a small, fixed amount of state for each session.

## Non-goals

- Outages longer than 10 seconds, or a relay restart.
- Moving a running reply to another relay or donor.

## Approaches

| Approach | Trade-off | Outcome |
|---|---|---|
| Numbered requests in lanes | A header, and one held frame per lane on the relay | **Chosen** |
| Receiver drops repeats, asks for missing frames | No relay change, but each protocol above needs its own repair messages, and a lost frame costs a round trip between the peers | Rejected |
| One long-lived WebSocket | Fewer requests, but still needs numbering to resume after a break | Larger change, same problem |

## Shape

A client splits its requests into lanes. A lane has one request open at a time,
and its number goes up only when a request has been answered. Posting and
fetching have separate lanes. Every request carries

    X-QM-Frame: <instance>.<lane>.<number>

where the instance is a random value made when the client opens its side of the
session, the lane is 0 to 15 and the number starts at 1.

| Request | Number compared with the lane's last | Relay |
|---|---|---|
| Post | higher | stores the frame |
| Post | same or lower | answers as if stored, stores nothing |
| Fetch | higher | drops the held frame, then hands out and holds the next one |
| Fetch | same | hands out the held frame again |
| Fetch | lower | answers that there is nothing |

A late copy of a request, still in some buffer after the client gave up on it,
is therefore harmless. A fetch the client cancelled leaves its frame held, and
the next fetch on that lane receives it.

The relay repeats the header in its answer. A client resends only after it has
seen that once, so with an older relay a failure still ends the session. An
older client sends no header and gets the old behaviour.

The client repeats a request after a network error, a 502 or a 504 from a proxy,
or when its time runs out:

- 3 seconds for the first try, doubled for each further try, plus the time the
  frame needs at 64 KB/s;
- 10 seconds in all.

A donor's report that its stage failed is tried for 30 seconds, because the
outage that broke a link usually cuts off the control session too. Without the
report the requester would wait out its whole limit.

An empty fetch is held for 2 seconds, so two held waits and the first try's
3 seconds still leave room for a repeat inside those 10 seconds.

A connection that has been silent for 2 seconds is checked, and closed if no
answer comes within 2 more, so that a repeat uses a new one.

## Bounds

- 16 lanes for each direction, and 4 instances for each side of a session. The
  oldest instance is forgotten first.
- Held frames count toward the same byte limits as waiting ones, and go when the
  session does.
- The claim check comes before any of this, so only the side's owner can receive
  a held frame.

## Privacy and security

- A repeat is the same sealed frame. Nothing is encrypted again, so no nonce is
  used twice, and the receiver's replay check is unchanged.
- The relay learns that a client had to repeat a request, which it could already
  see from the connection. The numbers count requests it already handles.
- The relay keeps an encrypted frame until the next fetch on that lane, which is
  normally sent at once.
- A relay that delivers a frame twice or drops one still only ends the session.

## Rollout

Relays first, then the app. Neither order breaks a running version.
