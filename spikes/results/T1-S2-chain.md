# T1-S2: three-stage Skippy chain

Checks for [the donor chain design](../../docs/design/skippy-chain.md),
run on 22 Dec 2026.

## Setup

| Property | Value |
|---|---|
| Skippy | v0.80.18 release bundle, Linux x86_64, checksum verified |
| GPU | NVIDIA GeForce GTX 1080 8 GB; all layers on GPU |
| Model | Llama 3.2 1B finetune GGUF, 16 layers, split 0–4, 5–10, 11–15 |
| Network | one network namespace with only loopback; analytics disabled |
| Decoding | three prompts, temperature 0, 48 tokens |

## Results

| Check | Result |
|---|---|
| Three stages return tokens with hand-directed addresses | pass |
| Same text as the unsplit server (CUDA) | pass, all three prompts |
| Same text with every link through a local forwarder (CUDA and Vulkan) | pass |
| `/v1/completions` accepts a token-ID array as `prompt` | **fail** |

A token array is joined into a string of digits and tokenized as text
(`CompletionPrompt::text_lossy`), and responses carry text, not token IDs.

## With token IDs added to the fork

A change to the fork makes `/v1/completions` use a token-ID array as given,
and `return_token_ids` adds `prompt_token_ids` and each choice's
`token_ids`, streaming included. IDs outside the vocabulary are refused.

On a debug build of the patched fork, through the chain with every link
forwarded (run on CPU, see below): the IDs of a prompt give the same output IDs as its
text, streamed and unstreamed, and the chain matches the unsplit server.

A local build of the fork, patched or not, differs from the v0.80.18
release bundle on two of the three prompts.

Correction: a plain `cargo build` of the fork links a CPU-only llama.cpp into
the binary. It accepts a runtime bundle but does not load it, so every run
on a debug build in this record used the CPU, and the difference above
compares two different llama.cpp builds.

## What a daemon has to provide

- Each stage takes `--config` and `--topology`. The last stage finds stage 0
  from the topology; `upstream`, `downstream` and the topology endpoints can
  all point at local forwarder ports.
- Stage 0 listens on two ports: the API and the return listener.
- Forward links (`0→1`, `1→2`) hold one connection across requests.
- The return link (`last→0`) opens a new connection for each request, so a
  link must carry successive connections.

## Speed

On CUDA the three prompts took 0.28–0.30 s unsplit and 0.65–0.95 s as a
chain on one GPU. The single Vulkan run took 2.5–3.5 s and has no unsplit
baseline.

## Through the daemon

Three daemons under `qm-governor`, each with a 50% share on the same GTX 1080,
a local relay, Qwen3 0.6B Q8_0 from the mirror split 0–8, 8–20 and 20–28, and
the fork's debug build, which ran on the CPU. Every Skippy process ran under
Landlock and seccomp inside the daemon's sandbox.

| Prompt | Tokens | Setup and first token | Total | Same IDs as unsplit |
|---|---|---|---|---|
| 1 | 32 | 5.3 s | 6.7 s | yes |
| 2 | 32 | 5.2 s | 6.7 s | yes |
| 3 | 32 | 5.3 s | 6.7 s | yes |

Each donor's receipt was accepted. The requester was a test program: the
tracker does not yet list chain donors, so routes were built by hand.

## Release bundle on the GPU

The same three-daemon run with the fork's `qm-v0.80.18-3` Vulkan bundle,
which loads its own native libraries, on the GTX 1080.

| Prompt | Tokens | Setup and first token | Total | Same IDs as unsplit |
|---|---|---|---|---|
| 1 | 32 | 6.8 s | 8.6 s | no, differs from the sixth token |
| 2 | 32 | 8.0 s | 9.7 s | yes |
| 3 | 32 | 6.9 s | 8.8 s | yes |

At the token where prompt 1 differs, the unsplit server's two best choices are
0.05 apart in log probability, and the chain picks the second. Unsplit output
was the same on GPU and CPU and repeated exactly.
