# P7: several tokens per pass on a chain

23 Dec 2026. Three Skippy stages on one machine (CPU, 4 threads in all) with
30 ms added to each link in each direction. Guesses come from the
conversation's own text; a pass checks at most three tokens. Stage links are
the raw ones, without the daemon's encryption and padding or a relay.

| Model | Prompt | Temperature | Runs | Plain, tokens/s | Guessing, tokens/s |
|---|---|---|---|---|---|
| Qwen3 0.6B | code edit | 0 | 1 | 7.89 | 10.49 |
| Qwen3 8B | code edit | 0.7 | 1 | 3.72 | 4.29 |
| Qwen3 8B | prose | 0.7 | 4 | 3.81 (mean) | 3.79 (mean) |

- Every reply with guessing was identical to the plain one with the same seed.
- Guessing helps text that repeats itself and leaves prose unchanged.
- Qwen3 8B messages between stages were 16,918 bytes for one token and 49,694
  for three. Both fit the 65,536-byte padding bucket.
- No stage message after the first stage carried a readable token ID. Guesses
  were masked. Before the change every message carried them.

The bench is `infra/p7/chain_speed.py`.
