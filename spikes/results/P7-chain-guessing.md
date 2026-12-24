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

- Later runs with more prompts did find changed replies; see
  [below](#replies-that-guessing-changes).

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

## Three GPUs through the relay

24 Dec 2026 (UTC). Qwen3 8B split at layers 12 and 24 over three consumer RTX
30-series GPUs (Vulkan), two in Europe and one in the eastern US, joined by
encrypted, padded links through the public relay. Round trips to the relay
were about 110, 90 to 170 and 10 to 20 ms. Prose prompt, 32 tokens,
temperature 0. The first run of each setup warms the GPUs up and is left out.

| Setup | Upload per donor | Runs | Tokens/s | First token, s |
|---|---|---|---|---|
| 32-bit, 64 KiB, no guessing | 10 Mbit/s | 2 | 1.22, 1.32 | 8.5, 5.3 |
| bf16, 32 KiB, guessing | 10 Mbit/s | 2 | 1.85, 1.90 | 3.5, 3.3 |
| 32-bit, 64 KiB, no guessing | not limited | 1 | 2.05 | 3.7 |
| bf16, 32 KiB, guessing | not limited | 3 | 2.09, 2.11, 2.18 | 3.4, 3.3, 3.4 |
| the same, with a request on each link every 100 ms | not limited | 3 | 2.12, 2.13, 2.17 | 2.6, 2.4, 2.6 |

- All replies were the same.
- bf16 in 32 KiB messages is about 1.5 times as fast on a 10 Mbit/s upload and
  about the same when the upload is not limited.
- Keeping the links busy brings the first token about 0.8 s sooner and leaves
  the speed after it unchanged.
- The GPUs drop to idle clocks between tokens. What that costs was not
  measured.

The bench is `infra/p7/chain_speed.py`.

## Replies that guessing changes

24 Dec 2026. The whole model on one consumer GPU (CUDA) in a llama.cpp test
program, without stages, links or activation rounding. 200 prompts, 64-token
replies, each compared with plain decoding of the same prompt and seed.
Guesses come from the conversation's own text. A guess is kept only when it
equals the token the model picks there.

| How guesses are checked | 0.6B, temperature 0 | 0.6B, temperature 0.7 | 8B, temperature 0 |
|---|---|---|---|
| Plain decoding, run again | 0 of 200 | 0 of 200 | 0 of 200 |
| One token per pass, wrong guesses undone | 0 of 200 | 0 of 200 | 0 of 200 |
| Up to 2 guesses in one pass, as chains do | 104 of 200 | 154 of 200 | 53 of 200 |
| Up to 4 guesses in one pass | 104 of 200 | 154 of 200 | 55 of 200 |
| Up to 6 guesses in one pass | 108 of 200 | 154 of 200 | 64 of 200 |

- Computing several tokens in one pass rounds differently from computing them
  one at a time. That changes most scores slightly, and the reply changes
  where two tokens were almost tied.
- One token per pass gave the same scores to the last bit.
- Whether the changed replies are worse was not measured.
- The earlier runs above saw no change, but covered few replies. A chain of
  real stages has not been measured on this many prompts.
