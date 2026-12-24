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

## Activation formats

Qwen3 8B, 30 ms on each link, 24 tokens at temperature 0, one run each. Each
donor's upload is limited, and a message counts as its padded size. Tokens/s:

| Format | Padded to | Guessing | Prose, 10 Mbit/s | Prose, 40 Mbit/s | Edit, 10 Mbit/s | Edit, 40 Mbit/s |
|---|---|---|---|---|---|---|
| 32-bit | 64 KiB | yes | 2.21 | 3.20 | 3.42 | 4.90 |
| bf16 | 32 KiB | yes | 2.71 | 3.58 | 4.24 | 5.74 |
| bf16 | 16 KiB | no | 2.75 | 3.28 | 2.79 | 3.28 |
| 8-bit blocks (`fp8-e4m3-block32`) | 16 KiB | yes | 3.26 | 3.69 | 5.31 | 5.90 |

Seven prompts with 24-token replies, against 32-bit activations at
temperature 0:

| Format | Replies unchanged |
|---|---|
| bf16 | 7 of 7 |
| 8-bit blocks (`fp8-e4m3-block32`) | 4 of 7 |
| 8-bit rows (`s8-row-f32`) | 2 of 7 |

- At temperature 0.7 with 32 tokens, two of three bf16 replies differed from
  the 32-bit ones, from tokens 15 and 26 on.
- With either format, replies with and without guessing were the same.
- Whether the changed replies are worse was not measured.

The bench is `infra/p7/chain_speed.py`.
