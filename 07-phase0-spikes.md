# Phase 0 Spike Specs

Draft 0.2, 18 Dec 2026. Covers every "Pre-Phase 0" spike in 05 plus
the Phase 0 prototype test plan. Each spike answers one question with
measurements, has a pass line, a named fallback, and a timebox. No
spike result is "it seemed fine": each ends in a short report with
numbers, and the decision it settles is recorded in 06.

## How every spike runs

- **Report:** `spikes/results/S<n>.md` — question, setup (exact
  versions, hardware, network), raw numbers, pass/fail against the
  line below, decision taken, anything surprising.
- **Code:** throwaway, in `spikes/S<n>-<name>/`. Spike code is never
  promoted into the product as-is; the product is written fresh using
  what the spike learned.
- **Timebox:** if a spike hits its timebox without an answer, that
  counts as fail and the fallback is adopted unless the project owner
  extends it once, in writing in 06.
- **Pinned versions:** record exact versions of iroh, llama.cpp,
  Go, Tauri, OS builds. Re-run a spike if a pinned dependency jumps a
  major version before Phase 0 ships.

## Shared test setup

**Test model (pick at S1 start, record in 06):** one popular model
family whose GGUF repo is clearly Apache-2.0 or MIT for the exact files
used, with a 0.5–1.5B size (fast iteration) and a 7–8B size (realistic
download, ~4–5 GB at 4-bit). Check the license on the exact repo and
file, not just the family.

**Machines:**
- M1 mid-range Windows 11 gaming PC (NVIDIA GPU, 16–32 GB RAM).
- M2 budget Windows 11 laptop (integrated GPU, 8–16 GB RAM, on Wi-Fi).
- M3 MacBook (Apple Silicon, current macOS).
- M4 Linux box (for the network lab and seeding).

**Network lab (on M4, Linux network namespaces + `tc netem` + nftables):**

| Profile | Down / up | RTT | NAT | Extra |
|---|---|---|---|---|
| N1 cable | 300 / 20 Mbit/s | 20 ms | port-restricted cone | — |
| N2 DSL | 25 / 3 Mbit/s | 40 ms | port-restricted cone | — |
| N3 CGNAT mobile | 50 / 10 Mbit/s | 60 ms | symmetric | — |
| N4 UDP blocked | 100 / 10 Mbit/s | 30 ms | any | all UDP dropped except DNS |
| N5 hostile ISP | 100 / 10 Mbit/s | 30 ms | any | UDP dropped, BitTorrent ports/signatures dropped, TCP 443 only |
| N6 lossy Wi-Fi | 100 / 20 Mbit/s | 25 ms ±15 | port-restricted | 1% loss |

**GPU runs on the dev machine (GTX 1080, 8 GB, Pascal)** — after a
crash on 18 Dec 2026 that followed a flash-attention-off CUDA benchmark
on an older llama.cpp build:
- use the current **Vulkan** build of llama.cpp, not the old CUDA build;
- always set flash attention explicitly (`-fa on`); defaults differ
  between builds (older `llama-bench` turns it off);
- cap memory: `--fit on` and `-c 4096` or less unless a test needs more;
  the full Qwen3 context (~40k tokens) needs ~6 GB of KV cache on top
  of the 4.7 GB 8B model and doesn't fit in 8 GB;
- use Qwen3-0.6B wherever any model will do;
- builds at `-j8` at most; log CPU temperature on long builds.

**Real-world check:** at least 5 volunteer home connections (different
ISPs, at least one CGNAT/mobile), running a headless test peer, for
S1 and the Phase 0 gate. Volunteers get a plain-words consent note on
what runs and what is measured; no prompts or personal data collected.

## S1 — Tile transfer over iroh

**Question:** Can iroh move tiles between home machines fast and
reliably, and should we use iroh-blobs or our own messages (SPEC §8)
on raw iroh streams?

**Setup:** test model (7–8B GGUF) tiled per SPEC §2. One seeder +
one downloader, then 5 seeders + 1 downloader, across N1–N6 and the
volunteer connections. Two builds: (a) iroh-blobs, (b) minimal custom
`have`/`get`/`data` protocol with BLAKE3 verified streaming.

**Measure:**
- Direct-path % (hole-punched, not relayed) per NAT pair.
- Time to first verified byte; sustained throughput vs link capacity.
- CPU and RAM on both sides while transferring (must fit the cap
  budget in 03 when seeding).
- Behaviour when a seeder vanishes mid-tile; resume correctness.
- Corrupt-data test: a peer sends bad chunks — detected within one
  chunk group, peer dropped, no bad byte written.
- Relay use: confirm bulk bytes never go via relay (SPEC §7).

**Pass:**
- Direct path ≥80% across volunteer pairs (excluding N4/N5, which must
  fall back cleanly to HTTPS).
- Single direct peer reaches ≥80% of the slower side's link capacity
  on N1/N2.
- 5 seeders, HTTPS off: downloader reaches ≥80% of the seeders'
  allowed supply (06 #22)
  (this is the Phase 0 gate in advance).
- Seeding at default caps stays within 03's CPU/RAM/bandwidth limits.
- 100% of injected corrupt chunks caught.

**Choose (a) vs (b):** pick iroh-blobs if it passes and lets us
enforce SPEC §8's rules (tile-level `have`, per-peer limits from the
governor, refusing relayed bulk transfer); otherwise (b).

**Fallback:** go-libp2p + quic-go with our own messages (runner-up
in 02).
**Timebox:** 8 working days.

## S2 — HTTPS fallback against the upstream host

**Question:** Can clients reliably fetch tile-sized byte ranges from
Hugging Face (and a project mirror), and what limits apply?

**Setup:** from N1–N3 and two volunteer connections, fetch every tile
of the test model via HTTP range requests on the pinned-commit
`resolve` URL; repeat with 4 and 16 parallel ranges; repeat via a test
mirror on zero-egress-fee object storage.

**Measure:**
- Redirect chain: which hosts serve the bytes (feeds the source
  allowlist, SPEC §5 step 6); does a range request survive redirects?
- Throughput vs a plain single-stream download of the whole file.
- Rate limiting: HTTP 429s or slowdowns at 4/16 parallel ranges;
  anonymous vs logged-in differences (we can't require login).
- Whether the published file SHA-256 (LFS) is available via API for
  SPEC §3's whole-file check.
- Hugging Face terms of use and rate-limit policy as they apply to an
  app making these requests on users' behalf (read and summarise; flag
  anything needing contact with Hugging Face).
- Mirror cost model: storage + operations cost for 10 popular models.

**Pass:**
- Range fetches match whole-file download speed within 10%.
- No rate limiting at the parallelism we'd ship (pick 4 or 8).
- Allowlist of hosts is finite and stable over a week of re-tests.
- Terms permit it, or a path to permission is identified.

**Fallback:** if range requests are limited, fetch whole files from
upstream and tile locally (still verified by BLAKE3 + SHA-256); if
terms forbid it, the project mirror becomes the HTTPS source for
listed models (costs go into 04's break-even).
**Timebox:** 4 working days.

## S3 — Go daemon ↔ iroh sidecar

**Question:** Does a Go daemon supervising a Rust iroh sidecar over
local IPC work cleanly, with the sidecar writing verified tiles straight
into the store?

**Setup:** minimal Go daemon + S1's winning transfer build as sidecar.
IPC over a Unix socket (macOS/Linux) and named pipe (Windows).
Commands: start/stop transfer, set rate limits, report progress;
sidecar writes verified chunks into the sparse model file in place.

**Measure:**
- Overhead vs S1's direct numbers (should be near zero: bulk data
  doesn't cross IPC).
- Crash handling: kill sidecar mid-transfer — daemon restarts it, no
  corrupt bytes, resume works. Kill daemon — sidecar stops.
- Build/ship complexity: one CI pipeline producing signed Go + Rust
  binaries for Windows x64, macOS arm64, Linux x64.
- Lines of glue code and number of IPC message types.

**Pass:** throughput within 5% of S1; crash tests clean; CI builds all
three platforms reproducibly.

**Fallback:** all-Rust daemon (06 #3) — then re-check Go-only
dependencies (sigstore-go, go-tuf, ML-DSA) for Rust equivalents
before committing.
**Timebox:** 5 working days.

## S4 — Signed install on Windows and macOS

**Question:** Can we ship a Tauri v2 app with Go and Rust sidecars that
installs cleanly for ordinary people, without scary warnings?

**Setup:** Tauri v2 shell + S3 binaries as sidecars. Windows: sign with
the chosen code-signing route (06 #5), install via MSI/EXE and winget
manifest. macOS: Developer ID + notarization, DMG.

**Measure:**
- SmartScreen / Gatekeeper prompts on fresh Windows and macOS
  installs (screenshots of exactly what a user sees).
- Whether sidecars are signed and launch without extra prompts.
- Signed updater: ship v0.0.1 → v0.0.2 update end to end, verifying
  Ed25519 signature; confirm tampered update is rejected.
- Autostart, tray icon, single instance behave on both.
- Real cost and eligibility of the Windows signing route.

**Pass:** macOS installs with no warning beyond the normal "downloaded
from the internet" prompt; Windows shows at most one SmartScreen
prompt that a non-technical tester gets past unaided; tampered update
rejected; sidecars run.

**Fallback:** if SmartScreen reputation is the blocker, Microsoft
Store listing for Windows distribution; if Tauri sidecar signing
breaks, bundle sidecars as separately signed binaries launched by the
daemon.
**Timebox:** 5 working days (signing certificate lead time excluded —
start ordering it on day 1 of Phase 0 prep).

## S5 — Sandboxed daemon

**Question:** Can the governor start the daemon inside OS limits and a
sandbox (03) and still have networking, the tile store and GPU work?

**Setup:**
- Windows: Job Object (CPU rate + memory limit, breakaway off) +
  AppContainer with only network-client and tile-store access.
- Linux: cgroup v2 (cpu.max, memory.max) via user delegation where
  available + Landlock + seccomp.
- macOS: App Sandbox entitlements (network client, tile store
  container), background QoS.

**Measure:**
- Does iroh (UDP, hole punching, LAN discovery) work inside each
  sandbox?
- Can the sandboxed daemon start the executor (`llama-server`) with GPU
  access on M1/M2/M3, in its own tighter sandbox?
- Escape checks from inside the daemon: spawn a process outside the
  job/cgroup; create a scheduled task / launch agent / systemd user
  unit; read `~/Documents`; open a listening port reachable from the
  LAN. Each must fail.
- Cap checks: CPU-burn and memory-balloon inside the daemon stay within
  limits (Windows/Linux); macOS watchdog response time.

**Pass:** networking and GPU inference work; every escape check fails;
caps hold on Windows/Linux; macOS watchdog kills within 250 ms of
detection.

**Fallback:** if AppContainer blocks iroh or GPU, use a restricted
token + Job Object without AppContainer and document the weaker
boundary honestly in 03; if Linux cgroup delegation is missing, degrade
per 03 and show it in the GUI.
**Timebox:** 8 working days (hardest spike; most likely to reshape 03).

## S6 — `llama-server` locked to the daemon

**Question:** Can `llama-server` be reachable only by the daemon, never
by a web page?

**Setup:** current `llama-server` build. Try, in order: Unix socket /
named pipe listening (if supported); otherwise loopback on a random
port with `--api-key`-style per-session secret, daemon as the only
client. Daemon's own local API with Host/Origin checks.

**Measure:**
- DNS-rebinding attack page (served from a test domain) tries to reach
  `llama-server` and the daemon API from Chrome, Edge, Firefox, Safari.
- Another local unprivileged process tries to connect without the
  secret.
- Latency overhead of daemon proxying vs direct.

**Pass:** all attack attempts fail; proxy overhead <2 ms per token.

**Fallback:** run `llama-server` in a separate network namespace
(Linux) / AppContainer with no inbound loopback from other apps
(Windows) and talk over stdin/stdout via a thin wrapper.
**Timebox:** 3 working days.

## S7 — Transparency log (Rekor)

**Question:** Can public Sigstore Rekor anchor our manifests and
releases, or do we need our own log?

**Setup:** create a test manifest DSSE envelope (Ed25519 + ML-DSA-65
signatures); submit via sigstore-go to Rekor (current version); fetch
and verify the inclusion proof offline.

**Measure:**
- Does Rekor accept the entry type with two signatures, or only the
  Ed25519 one (ML-DSA then verified locally only — acceptable)?
- Inclusion-proof size and offline verification time.
- Rate limits and terms for a project submitting thousands of
  manifests and every release.
- Whether log monitors/witnesses exist that we can point users at.

**Pass:** entries accepted and verifiable offline; volume within
published limits.

**Fallback:** run a small own log (Trillian/Tessera-style) with 2+
independent witnesses — adds infra cost to 04 and 06 #12.
**Timebox:** 3 working days.

## S8 — Tiler and GGUF validator

**Question:** Do real GGUF files tile cleanly per SPEC §2.1, is tiling
deterministic, and can a strict validator reject malicious headers?

**Setup:** take 10 popular GGUF files (dense and MoE, several
quantizers, single and split files). Write the tiler and the GGUF
validator (SPEC §5 step 10) in Go.

**Measure:**
- Are `blk.<i>.*` tensors contiguous in practice? How many tiles per
  file, size distribution (too many tiny tiles hurts transfer).
- Two machines (Windows, Linux) tile the same file → byte-identical
  manifest payload and digest.
- Validator: run on all 10 real files (must accept), then fuzz for
  24 h of CPU with a coverage-guided fuzzer (Go native fuzzing) plus
  hand-made hostile headers (huge counts, overlapping tensors, offsets
  past EOF, unknown types). Any crash or accepted-bad file is a fail.
- Feed the hostile set to `llama-server` *after* the validator — none
  must reach it; separately, feed them directly inside the S5 sandbox
  to confirm the sandbox holds if they did.

**Pass:** all real files tile and validate; manifests identical across
machines; no fuzzer crash; zero hostile files accepted.

**Fallback:** if layers aren't contiguous in common files, switch tile
cutting to fixed-size ranges aligned to tensor boundaries (compiler
loses per-layer prefetch but transfer still works).
**Timebox:** 6 working days.

## Status (18 Dec 2026)

Results live in [spikes/results](spikes/results/). The spike texts above
are the original specs; where a result changed a choice, 06 records it.

| Spike | Status |
|---|---|
| S1 transfer | partial pass: own protocol (06 #23), BBRv3 (#24), 1 MiB pieces (#25); N6 loss+jitter still needs reorder-free/real-Wi-Fi retest; symmetric/double NAT, volunteers, Windows/macOS, fixed-port mapping and product-path relay monitoring open |
| S2 HTTPS fallback | pass on one connection; week-long host check, N1–N3 and volunteer connections, Hugging Face egress question, public mirror hostname/TLS open |
| S3 daemon ↔ sidecar | pass on Linux, macOS, Windows; IPC = stdin/stdout, not a socket; resume-durability rule (SPEC §7) is implemented in the product downloader (model-file sync before `.have` journal append for HTTPS/shared/external sidecar tiles, and completed-tile journal resume) |
| S4 signed install | not started (order code-signing certificates first) |
| S5 sandboxed daemon | pass on Linux: escapes blocked, caps hold, iroh/LAN/GPU work; MPTCP bypass of Landlock found and fixed with seccomp; UDP/listen-address gaps recorded. Windows: escapes blocked, caps hold (memory-limit watchdog needed), sandboxed seeding to another machine works, API must use a named pipe, GPU untested. macOS: escapes blocked, watchdog holds CPU share and kills at the memory limit in ≤18 ms, seeding to another machine works (about half speed under the sandbox on CI); idle and battery checks fail closed (governor reports idle time and power), lease needed |
| S6 llama-server lock-down | pass on Linux; same-user boundary closed on Linux by S5; Windows path, other browsers, lifecycle handling open |
| S7 Rekor | pass on the Ed25519-in-log path: Rekor accepts a DSSE entry with a PEM PKIX Ed25519 verifier and returns a ~2.5 KB inclusion proof; hybrid Ed25519+ML-DSA-65 is submitted with the Ed25519 signature only (ML-DSA stays local, 06 #12). Local RFC 6962 fallback (`transparency.LocalLog`) still verifies. Volume/limits and monitor survey open ([results](spikes/results/S7.md)) |
| S8 tiler + validator | pass with carry-overs: 24h fuzz, wider real-file sample (MoE/split), per-model expert group-size tuning (grouping implemented in tiler 0.3.0), hostile files in S5 sandbox |

## Order and calendar

Dependencies: S1 → S3 → S4; S8 and S2 need nothing; S5 needs S3's
binaries; S6 and S7 are independent.

| Week | Work |
|---|---|
| 1 | S8 tiler + validator; S2 HTTPS fallback; order code-signing cert |
| 2–3 | S1 iroh transfer (lab + volunteers); S7 Rekor in parallel |
| 3–4 | S3 daemon ↔ sidecar; S6 llama-server lock-down |
| 4–5 | S5 sandboxed daemon |
| 5–6 | S4 signed install; buffer for one re-run |

About 6 weeks for one person, part-time spikes stretching it. After
all reports are in: update 02, 03, SPEC and 06 with the results, then
start the Phase 0 prototype.

## Phase 0 prototype test plan

Built on the spike winners. Scope: search the project index, one-click
download (peers + HTTPS in parallel), run in a simple chat window,
opt in to share while idle under the default caps. No compiler, no
relay, no accounts.

**Gate tests (05 Phase 0):**
- *Never slower than plain download:* 7–8B test model on N1–N6 and all
  volunteer connections, 3 runs each; completion ≤1.1× a direct HTTPS
  download measured on the same connection in the same hour.
- *Peers help:* 5 seeders at default caps, HTTPS disabled — ≥80% of
  what they're allowed to send (06 #22).
- *Hostile network:* N5 completes via HTTPS within the first gate.
- *First token:* 7–8B 4-bit first token ≤5 s after download on M1
  with an SSD (or the file still in the OS cache).
- *Local inference default:* fresh install makes no tracker announce,
  opens no donor listener/port mapping and donates nothing until
  Shared mode is explicitly enabled (06 #33).
- *Usability:* 5 non-technical participants (not developers, mixed
  ages), fresh Windows laptop, task: "Install this app and ask a model
  to write a short birthday message." Observer doesn't help. Pass:
  ≥4 of 5 finish unaided within 15 minutes. Record every point of
  confusion; fix the top three before re-testing even if it passed.

**Kill/reshape:** if the "never slower" gate fails because peers
rarely beat HTTPS, the product still works as a fast, safe local-model
app with optional sharing — reshape the pitch rather than kill; if
the usability gate fails twice after fixes, stop and redesign the
onboarding before any Phase 1 work.
