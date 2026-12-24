# Architecture

## Shape: one daemon, thin GUI, no central server

```
┌─────────────────────────────────────────────┐
│ GUI (search, chat, sliders, meters)          │
├─────────────────────────────────────────────┤
│ Governor/Watchdog (separate process, caps)   │
│ Daemon                                       │
│  Compiler/Planner ── decides per request     │
│  Tile Store ── verified files + index        │
│  Transfer Engine ── LAN / peers / HTTPS      │
│  Inference Engine ─ local + network (routed  │
│                     model or pipeline stages)│
│  Reciprocity ─────── credits, reputation     │
│  Policy ──────────── license, trust, safety  │
│  Executor(s) ─────── sandboxed runtime procs │
└─────────────────────────────────────────────┘
        │                │                │
   Indexes (views)   Peers (swarm)   Transparency log
```

Two user-facing modes enforce the boundary. **Local inference** is the
private default: verified HTTPS/mirror downloads, local execution at
the user's chosen rate/settings, and no donation, tracker announce,
listener, port mapping or swarm traffic unless the user turns on
"Share my downloads" (06 #47). **Shared mode** is explicit
opt-in and unlocks shared inference without a local model, peer
transfer, seeding/caching and warm routes under caps. Switching back to
Local inference stops all Shared work, leases, listeners and mappings.

GUI is a window; in Shared mode the daemon does background seeding/
donation within caps when the window closes (tray icon, pause always
visible). Governor is a separate process above the daemon/executors
(see 03).

## Subsystems

1. **Manifest + tile store.** Signed manifest → byte ranges of
   content-addressed upstream files (tiles: layers/experts/quants/
   tokenizer/draft). The tiles of a file are written directly into one
   sparse file in place; there is **no second copy** in a CAS. SQLite
   (metadata/hash index only) tracks files, tile ranges, pinning, LRU
   eviction and dedup by whole-file SHA-256. The manifest schema is the
   protocol; get it right first. Concrete schema, packing rules and
   acceptance checks: [SPEC.md](SPEC.md).
   **Tile format (decided, 06 #2):** tiles are verified byte ranges of
   the upstream files (GGUF in v1), so the assembled file is upstream
   byte-for-byte and executors load it directly. Data-only formats
   only; nothing unsigned or client-converted reaches an executor.
   The shared catalogue is curated and signed; users request/vote on
   additions instead of uploading weights (06 #35,
   [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md)).
2. **Compiler/planner.** Inputs: mode (Local inference or Shared mode),
   manifest, hardware profile, cache state, network conditions,
   quality/trust/speed preferences, Shared mode donation envelope.
   Output: execution plan DAG; re-plans as tiles arrive and nodes drop.
   Cost model predicts tok/s, time-to-first-token, quality loss, privacy
   tier before running, and shows them to the user. Placement by
   measured RTT/bandwidth, same-region preference, persistent pre-warmed
   connections (warm routes), activation compression, microbatching and
   filling pipeline bubbles with queued requests. Expert tiles prefetched
   per session, never per token over WAN. Speculation is
   load-bearing for Shared mode speed and accepts only tokens the model
   picks itself (06 #53).
3. **Transfer engine.** Own tile protocol over iroh QUIC (SPEC §7–8):
   LAN peers first, direct internet peers second, HTTPS range requests
   to the upstream host or project mirror always running alongside as
   the fallback, so a download is never slower than plain HTTPS.
   Peers found via indexes' HTTPS trackers, LAN discovery and peer
   exchange. Compiler drives tile priorities (draft first, needed
   experts before rare tiles), tempering rarest-first. Bulk tiles never
   go through relays. Local inference downloads via verified HTTPS/
   mirror only and shares nothing unless "Share my downloads" is on
   (06 #47); Shared mode enables peer transfer,
   seeding and port mapping within caps.
4. **Inference engine — two executors, not one** (stack verification
   17 Dec 2026). Local inference runs the whole model in a sandboxed
   `llama-server` subprocess at whatever rate/settings the user chooses;
   it is never donation. Shared mode runs requester-coordinated
   pipelines of **slices**: contiguous layer ranges of the catalog GGUF
   run on ggml (06 #50; the earlier ONNX subgraph path remains built), each
   stage/expert slice sized to fit inside a donor's chosen share of its
   own CPU/GPU time and RAM/VRAM (0 to 100%, 06 #60). A volunteer donor never loads
   a whole model, even one it has downloaded for Local use (06 #45).
   Maintainer nodes — project-run, CPU-only, capped at 25% CPU — fill
   missing slices while the swarm is small and may run a small model
   whole as a last-resort fallback; requesters only accept a whole-model
   route carrying a verified maintainer role certificate.
   DeepSeek-class MoE is the long-term pipeline target; start with
   smaller models to prove the pipeline. Message schemas, state machines,
   warm-route placement and spike plan:
   [09-shared-inference-routing.md](09-shared-inference-routing.md).
   llama.cpp has no subset-layer stage API and its RPC is
   unauthenticated — never expose it (maintainer whole-model fallback goes
   through the daemon's own messages, never `llama-server`'s HTTP port).
   Modes: Local inference; Shared mode pipeline stage
   execution over encrypted QUIC in small preemptible units; maintainer
   fallback; draft+cascade;
   batch work units with quorum. Requester daemon coordinates its own pipeline; the
   tracker may plan routes and slice assignments (06 #52). Batch
   projects use federated coordinators. Donors hold conversation state;
   on churn a replacement rebuilds it from the requester's stage inputs
   (06 #51).
5. **Reciprocity.** Local ledger of signed receipts (seeding, stages
   run, spot-check results) → queue/download priority. Pairwise/local
   first; portable signed receipts later. Credits non-transferable,
   decaying, capped per identity/device, slow accrual for new nodes.
6. **Policy.** License-aware seeding, trust-tier labels (Local inference
   / household or private relay / Shared mode with donor-readable warning
   / private network mode on attested hardware — see SPEC §9–10), curated
   signed catalogue with no arbitrary user uploads (06 #35), content
   category opt-ins for donors, rate limits, data-only weight formats
   (safetensors/GGUF/ONNX external data; never pickle or code).
7. **Identity.** Anonymous leaf by default; device keypair for donors;
   passkey/publisher identity for publishing and priority. Publisher
   manifests signed (OMS/Sigstore-style) + transparency log.

## Network roles (same binary, different caps)

Local inference user (default: private, no contribution); Shared mode
requester and opt-in contributor roles (seeder, home-LAN cache, compute
donor); operator roles are index operator, transparency-log witness,
premium server and boost node (revenue-funded peer serving the free
Shared mode, 06 #31). A seeder/cache stores only files the user
downloaded or explicitly chose to cache; there is no unsolicited
background model download or caching (06 #28). ("Ultrapeer" is a
candidate internal name for well-connected seeder/relay nodes.)
Indexes/log are federated public-good infrastructure, not a company
server. Premium servers are well-provisioned nodes speaking the same
protocol; entitlement is a signed capability token from a small
billing service outside the protocol.

## Request flow

**Local inference:** pick model → verify manifest signature/log →
download via verified HTTPS/mirror (or use local files) → validate →
run locally; nothing leaves the machine and nothing is donated.

**Shared mode:** Shared mode's own chat → search curated signed
catalogue → verify manifest signature/log → compiler plan → recruit a
stage/expert slice pipeline across donors, with maintainer nodes filling
missing slices or serving a small model as a fallback (requester needs no
local model; progressive local download optional) → stream tokens with
trust label →
receipts update reciprocity → opt-in seed/cache/donate within caps.

## Open decisions

Remaining open technical and product items are tracked in
[06-decisions.md](06-decisions.md) ("Still open") and
[SPEC.md](SPEC.md) §12. The main architecture choices are settled:
stack (02), transfer protocol and work unit (S1 / 06 #23–27), daemon ↔
sidecar IPC over stdin/stdout JSON lines (S3), in-place verified file
storage (06 #2), local pairwise credit ledger (06 #7), and
requester-coordinated pipelines with federated coordination only for
batch/indexes (subsystem 4).
