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

GUI is a window; daemon does background seeding/donation within caps
when the window closes (tray icon, pause always visible). Governor is
a separate process above the daemon/executors (see 03).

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
2. **Compiler/planner.** Inputs: manifest, hardware profile, cache
   state, network conditions, quality/trust/speed preferences, donation
   envelope. Output: execution plan DAG; re-plans as tiles arrive and
   nodes drop. Cost model predicts tok/s, time-to-first-token, quality
   loss, privacy tier before running, and shows them to the user.
   Placement by measured RTT/bandwidth, same-region preference,
   persistent pre-warmed connections, activation compression,
   microbatching and filling pipeline bubbles with queued requests.
   Expert tiles prefetched per session, never per token over WAN.
   Speculation optional, never load-bearing.
3. **Transfer engine.** Own tile protocol over iroh QUIC (SPEC §7–8):
   LAN peers first, direct internet peers second, HTTPS range requests
   to the upstream host or project mirror always running alongside as
   the fallback, so a download is never slower than plain HTTPS.
   Peers found via indexes' HTTPS trackers, LAN discovery and peer
   exchange. Compiler drives tile priorities (draft first, needed
   experts before rare tiles), tempering rarest-first. Bulk tiles never
   go through relays. Seeding capped by governor.
4. **Inference engine — two executors, not one** (stack verification
   17 Dec 2026). Whole-model: sandboxed `llama-server` subprocess, for
   local/LAN use and, in Phase 3, for whole-model routing (a donor that
   holds the model serves a remote user's request; 06 #30). Network
   pipeline stages, for models no single donor can hold: ONNX Runtime
   raw sessions, one signed subgraph per stage, explicit hidden-state +
   KV tensors.
   llama.cpp has no subset-layer stage API and its RPC is
   unauthenticated — never expose it (whole-model routing goes through
   the daemon's own messages, never `llama-server`'s HTTP port). Modes:
   local; whole-model routing to one donor; pipeline stage execution
   over encrypted QUIC in small preemptible units; draft+cascade;
   batch work units with quorum. Requester daemon coordinates its own pipeline — no
   central scheduler. Batch projects use federated coordinators.
   Checkpoint/resume on churn; recompute beats KV migration on WAN.
5. **Reciprocity.** Local ledger of signed receipts (seeding, stages
   run, spot-check results) → queue/download priority. Pairwise/local
   first; portable signed receipts later. Credits non-transferable,
   decaying, capped per identity/device, slow accrual for new nodes.
6. **Policy.** License-aware seeding, trust-tier labels (local /
   household or private relay / network private mode on attested
   hardware / network community mode with warning — see SPEC §9–10), content
   category opt-ins for donors, rate limits, data-only weight formats
   (safetensors/GGUF/ONNX external data; never pickle or code).
7. **Identity.** Anonymous leaf by default; device keypair for donors;
   passkey/publisher identity for publishing and priority. Publisher
   manifests signed (OMS/Sigstore-style) + transparency log.

## Network roles (same binary, different caps)

Leaf consumer (the default), plus opt-in seeder, home-LAN cache and
compute-donor roles; operator roles are index operator, transparency-log
witness, premium server and boost node (revenue-funded peer serving
the free network, 06 #31). A seeder/cache stores only files the user
downloaded or explicitly chose to cache; there is no unsolicited
background model download or caching (06 #28). ("Ultrapeer" is a
candidate internal name for well-connected seeder/relay nodes.)
Indexes/log are federated public-good infrastructure, not a company
server. Premium servers are well-provisioned nodes speaking the same
protocol; entitlement is a signed capability token from a small
billing service outside the protocol.

## Request flow

Search index → verify manifest signature/log → compiler plan →
fetch draft/tiles (LAN → peers, with HTTPS fallback in parallel)
and/or route to a donor holding the whole model, or recruit relay
stages →
stream tokens with trust label → background tile acquisition warms
cache → receipts update reciprocity → seed/donate within envelope.

## Open decisions

Remaining open technical and product items are tracked in
[06-decisions.md](06-decisions.md) ("Still open") and
[SPEC.md](SPEC.md) §12. The main architecture choices are settled:
stack (02), transfer protocol and work unit (S1 / 06 #23–27), daemon ↔
sidecar IPC over stdin/stdout JSON lines (S3), in-place verified file
storage (06 #2), local pairwise credit ledger (06 #7), and
requester-coordinated pipelines with federated coordination only for
batch/indexes (subsystem 4).
