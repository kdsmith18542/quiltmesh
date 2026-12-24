# T1 evaluation: Skippy as the slice runtime

Status: desk review, 22 Dec 2026, from Skippy's public repository and
documentation (release v0.80.18); kept as the original evaluation. Skippy was
adopted and built on 23 Dec 2026 ([skippy-chain](skippy-chain.md),
[P6](../../spikes/results/P6.md)). Context: [rnd-tracks](rnd-tracks.md) T1,
06 #50–#51.

## What Skippy is

Skippy (Apache-2.0, Rust) is the inference engine behind Mesh LLM, split
into its own repository in November 2026. It runs a model as an ordered
chain of **stage workers**, each owning a contiguous layer range of a
GGUF, on a patched llama.cpp exposed through an experimental C ABI.

- **Runtime:** Rust wrapper (`skippy-runtime`) over `skippy-ffi` and
  llama.cpp pinned at one upstream commit with 289 patches (stage graph
  ABI, staged execution, KV pools, rollback for speculative verify,
  expert placement for a block range, tracing).
- **Stages:** opened from a single GGUF, a multipart GGUF or "layer
  packages" (manifests plus GGUF fragments, so a worker fetches only its
  layers). DeepSeek-V3.2 runs this way without the 407 GB set being
  merged anywhere.
- **Wire:** a binary stage protocol between neighbouring workers.
  Activations pass stage to stage; the final stage returns the predicted
  token back along the chain. Protocol generations are not backwards
  compatible and mixed generations fail closed. FP8 activation codecs
  exist; qualified families use f32.
- **State:** `ResidentKv` keeps each stage's KV on the worker; "exact
  state mobility" exports and imports KV pages between workers.
- **Speculation:** n-gram and adaptive n-gram on every qualified family;
  native MTP plus n-gram in a pipelined verify window (several
  candidate windows in flight, stale windows discarded after a
  mismatch, target model authoritative for every token); split DFlash
  drafting.
- **Platforms:** releases for Linux, macOS and Windows on CPU, CUDA,
  Vulkan, ROCm and Metal (Linux Vulkan bundle 100 MB, Windows Vulkan
  45 MB, CUDA bundles 0.8–1.8 GB).
- **Qualified families** (with recorded stage plans) include Qwen3,
  Llama, Gemma 4 (26B A4B and E4B), DeepSeek2, DeepSeek-V3.2 via layer
  packages, **GLM-4.7-Flash** (`splits=15,31`) and Hunyuan MoE.
- **Also present:** a topology planner (placement, KV and compute
  headroom), receipts and receipt audits, a scheduler that batches
  requests, prompt and radix caches, an OpenAI-compatible front door on
  stage 0.

## Against T1's needs

| T1 need | Skippy | Gap |
|---|---|---|
| Contiguous layer ranges from catalog GGUF | Yes, from GGUF or layer packages | Map our tiles to its stage loads, or adopt its package format for Shared slices |
| Donor-resident KV, rollback | `ResidentKv`; rollback patches for verify | — |
| Rebuild after churn | Exact KV page mobility | Rebuild from requester-held stage inputs (06 #51) still to add or emulate |
| Tree verification | Linear candidate windows (MTP + n-gram), pipelined | Branching trees not seen; windows may be enough |
| Several conversations per pass | Scheduler batches requests | — |
| f16/compact hidden states | FP8 codecs exist | Qualified paths are f32; measure f16/FP8 quality |
| Preemption, duty metering | Not a concept | Our governor, sandbox and GPU monitor wrap the worker process |
| GLM-4.7-Flash, DeepSeek | Qualified | — |
| CPU, Vulkan, CUDA, Metal on three OSes | Release bundles | Bundle size for CUDA |

## Fit with our privacy and security rules

- **Transport.** Workers connect directly to their neighbours, and the
  docs say the stage transport must sit behind "private, authenticated
  network boundaries". It carries no relay, encryption or authentication
  of its own. Our integration keeps every worker on loopback: the
  daemon terminates the stage transport locally and carries frames over
  the encrypted relay (08 §5), so no donor sees another's IP address.
- **Execution.** A worker is native code running data-only GGUF layers;
  it runs as a sandboxed subprocess like `llama-server`, under the
  governor's caps, leases and GPU monitor. The tracker still suggests
  only signed, allowlisted slices (06 #52).
- **Mesh LLM itself is not adopted**: its gossip, Nostr discovery and
  direct QUIC paths follow a different privacy model. Only the runtime
  and stage worker are in scope.

## Risks

- **Young and fast-moving.** Separate repository for one month, version
  0.80.x, frequent releases, protocol generations that break
  compatibility. Mitigation: pin one release and its protocol generation
  per Quiltmesh release, as `fetch-llama.sh` pins llama.cpp.
- **Heavy llama.cpp fork.** 289 patches on a pinned commit; new upstream
  architectures arrive only as Skippy rebases. Local mode keeps stock
  llama.cpp, so only Shared mode depends on it.
- **Two engines in one app.** Local mode on stock llama.cpp, Shared
  mode on Skippy's patched one: two native bundles to ship and test.
- **Trust in workers.** Skippy assumes cooperating workers; spot checks,
  fingerprints and receipts (T7) stay ours.

## Recommendation

Adopt Skippy's runtime and stage worker as the T1 candidate, pinned,
wrapped by our daemon, governor, sandbox and relay, instead of writing a
slice runtime. Confirm with the spike before changing the 3b code path.

## Spike T1-S1

Uses models already on hand (Qwen3 0.6B and 8B GGUF); GLM-4.7-Flash
(17 GiB) follows once the path works.

1. Run Skippy's Linux CPU and Vulkan bundles (61 MB and 100 MB) as a
   3-stage split on one machine over loopback; check output against
   llama-server on the same prompts.
2. Measure per-hop time, tokens/s, accepted tokens per pass with n-gram
   speculation, and `ResidentKv` memory per stage.
3. Put a loopback shim in front of each worker and carry stage frames
   over the relay; measure the added time per hop.
4. Run a worker under the stage sandbox and governor: memory cap, GPU
   duty metering, kill and restart, and a replacement worker resuming a
   conversation.
5. Record results in `spikes/results/` and decide 3b's executor.

Results for steps 1–4: [T1-S1](../../spikes/results/T1-S1.md). Splits
match llama-server and cost one round trip per token; over the relay they
still match, and a pipelined tunnel keeps latency at the relay's minimum
even when a message spans several frames. Across two continents a split
ran at 1.4–2.9 tok/s against a 3.2 tok/s floor before pipelining, and at
3.99 tok/s then 1.4–2.0 with it; the later slowdown is not explained.
Outputs differ only at near-ties. A Vulkan worker confined like the daemon
gives the same text, survives replacement mid-conversation and is killed by
the governor when it exceeds its VRAM share; CUDA runs confined once the
worker may name its own threads, and a worker can be limited to Unix
sockets and TCP. A CPU donor's share must set its thread count.
