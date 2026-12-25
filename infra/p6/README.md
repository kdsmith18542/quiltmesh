# P6 Shared mode assignment lab harness

`p6_shared.py` runs the Shared mode assignment end-to-end lab on one Linux
machine, with no donor configuration files: two trackers, two TLS relays, a
local HTTPS range mirror of the Qwen3 8B file, three automatic chain donors
with different shares, one requester daemon with no model file, and a
full-model `llama-server` for reference replies. Results:
[spikes/results/P6.md](../../spikes/results/P6.md).

## Requirements

- Linux x86_64 with enough RAM and disk for three sparse model slices (the
  harness refuses a work filesystem with less than twice the model file free).
- The Qwen3 8B Q4_K_M GGUF (4.7 GB) already on disk; it is verified against
  the built-in manifest before use. The script does not download models.
- A Skippy fork install directory containing `skippy` and `runtime/`
  (`infra/release/fetch-skippy.sh cpu|vulkan OUT`).
- `llama-server` (for reference replies), `openssl`, Python 3 (stdlib only),
  and Go if binaries are built into the work directory.
- Network access on first use for the requester's signed tokenizer assets
  (about 11 MB from the manifest's Hugging Face source), unless cached.

## Run

```bash
# Build once if not letting the script build into work/bin:
(cd daemon && for c in qm-tracker qm-relay qm-daemon qm-governor; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/qm-p6-bin/$c ./cmd/$c
done)

nice -n 19 python3 infra/p6/p6_shared.py \
  --skippy /path/to/skippy-install \
  --model /path/to/Qwen3-8B-Q4_K_M.gguf \
  --llama /path/to/llama-server \
  --bin-dir /tmp/qm-p6-bin \
  --work /path/on/disk/qm-p6-run
```

Ask before running: the whole run uses the CPU heavily for several minutes.
The script lowers its own priority (`nice -n 19`). It prints one `PASS`/`FAIL`
line per check, writes `p6-report.json`, logs and state under `--work`, and
exits non-zero if any check fails. Processes are stopped at the end; the work
directory (including the slices) is kept for inspection.

With `--gpu`, only the first donor uses Vulkan; the other two remain CPU, so
pass both `--skippy` (CPU install) and `--skippy-gpu` (Vulkan install). The
script requires `nvidia-smi`, monitors GPU temperature, and stops the GPU
donor if it reaches 80 °C. CPU donors need the CPU bundle; a Vulkan bundle is
rejected by Skippy's planner for `runtime-selection cpu`.

## What it does

1. Generates a throwaway loopback TLS certificate and starts `qm-tracker`,
   `qm-relay`, and a local HTTPS range mirror of the full model file.
2. Runs `llama-server` on the full model with thinking disabled and records
   greedy replies for three short prompts, then stops it.
3. Computes three distinct donor share percentages whose RAM ceilings suit
   three overlapping layer runs covering Qwen3 8B's 36 layers. Each donor gets
   a private governor envelope, state directory, relay assignment flags and
   Skippy loopback ports; no donor config file is used.
4. Waits for all donors to download only their assigned tiles into sparse
   slice files, verify them, announce their layers, and be seen by the tracker.
   Checks layer coverage, `/v0/capacity`, each donor's `help` status with
   `seenAt`, and that no donor directory uses as much disk as the full file.
5. Starts a requester daemon with Shared mode on, share 0, no model file, and
   the planned-chain flag. Sends three greedy streaming chats and compares
   their replies with the full-model reference replies.
6. Starts a first streaming chat, waits until the route is being used, and
   starts a second chat. Checks that the second reports a place in line and
   then answers.
7. Stops the first of two relays and checks that all donors are listed on the
   second and answer correctly, then starts it again and checks that they
   return and answer.
8. Does the same with the first of two trackers, asking again right after its
   restart, when it knows no donors yet.
9. Abruptly kills a donor (preferring one holding a unique layer) and checks
   that tracker capacity reflects the loss within 60 seconds.
