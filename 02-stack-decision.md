# Stack Decision

Draft 0.4, 18 Dec 2026. Source links for the specific figures below
(CVE, IMC '26, iroh direct-connect rate, Go 1.27 mldsa, ort release) are
held in the project research notes and must be checked into the
repository before a public release.

## Headline

**Go core daemon + Tauri GUI + iroh network sidecar + process-isolated
native executors.** Go was selected for provenance crypto and process
supervision: stdlib Ed25519 + ML-DSA and production Sigstore/TUF/OMS
clients. BitTorrent is dropped (06 #6), so Go stays on provenance
crypto and supervision, with an all-Rust daemon as the fallback if the
sidecar boundary hurts (06 #3). Rust covers the GUI shell (Tauri) and
the iroh network sidecar; F# is for compiler prototyping/spec
modelling, not the shipped daemon v1. .NET/F# is weakest on provenance
crypto and torrent stability (MonoTorrent complete BTv2 but alpha line,
single maintainer; no BCL Ed25519; ML-DSA absent on macOS BCL).
Toolchain cost to own: Go (daemon), Rust (Tauri shell + iroh sidecar),
TypeScript (GUI frontend), plus native C/C++ runtimes in executors.

**Status:** stack choices below are verified against the S1–S3, S6 and
S8 spike results (18 Dec 2026); remaining unverified items are listed
at the end.

## Layer choices

- **Daemon/governor/compiler: Go.** Single static binary, GoEdgeInfer
  gravity. Native code only in subprocesses (cgo containment).
- **Tile distribution: own tile protocol over iroh QUIC** (06 #6),
  replacing anacrolix/torrent. Reason: some ISPs block or throttle
  BitTorrent traffic regardless of content. Tiles are verified byte
  ranges of upstream files (BLAKE3 per tile + upstream file SHA-256);
  HTTPS range requests to the upstream host or project mirror run
  alongside peers as the always-works fallback. Peer discovery via
  indexes' HTTPS trackers + LAN discovery + peer exchange. Removes the
  MPL-2.0 dependency and the canonical-metainfo spike. S1 chose our
  own small protocol on raw iroh streams with bao-tree verified
  streaming over iroh-blobs (06 #23).
- **Peer transport/NAT: iroh (Rust) sidecar for all peer traffic** —
  tiles from v1, inference activations from Phase 3 (speed-critical
  decision, 17 Dec 2026). iroh's relays fall back to HTTPS on port 443
  when UDP is blocked; we use that for connection setup and small
  messages only, never bulk tiles. Raw QUIC throughput
  is a wash (quic-go marginally ahead of Quinn in some benchmarks);
  real-world speed is decided by direct-path success, connect latency,
  and relay fallback quality. Iroh reports ~88–90% direct connections
  with instant relay connect then QUIC-multipath migration to the
  punched path (vendor-reported figure); libp2p DCUtR measured 70%±7.1% conditional hole-punch
  success (IMC '26, 4.4M attempts) and ~50% end-to-end in IPFS.
  Go daemon keeps control/policy; iroh sidecar moves tiles (writing
  verified bytes straight into the tile store) and, later, activation
  streams; supervised by governor, IPC = JSON lines over the
  sidecar's stdin/stdout (S3: one code path on every OS, nothing other
  programs can connect to, sidecar exits when the daemon dies).
  Self-host relays (regional) — never depend on n0 defaults.
  Runner-up: go-libp2p + own quic-go bulk relay (one language, slower
  expected direct-path rate, more relay infrastructure to build).
  S1 result: home router hole-punched in 152 ms, 477 Mbit/s over the
  real internet, 83–93% of seeder supply in the lab. Still to measure:
  direct-path % behind symmetric/double NAT (mobile carriers) and
  activation RTT (Phase 3).
- **Local inference & whole-model execution: sandboxed `llama-server`
  subprocess** (Ollama precedent: Go daemon supervises native runner).
  CPU/CUDA/Metal/Vulkan/ROCm, n_gpu_layers, KV control. Used for Local
  inference at the user's chosen settings and, in Shared mode, for
  whole-model routing only when the model fits the donor's cap/envelope
  or an operator boost node. No subset-layer stage API; never expose
  ggml RPC publicly (unauthenticated, CVE-2026-137567).
  S6 requirements (03 / SPEC §7.1): `llama-server` listens only on a
  Unix socket in a 0700 directory (Windows: named pipe/Unix socket where
  supported, otherwise loopback with a random port); a per-session API
  key is passed in the environment, never argv; the daemon is the only
  client and exposes only the routes the app needs. The GUI talks to the
  daemon over IPC where possible; any daemon TCP listener requires an
  exact `Host`, refuses foreign `Origin` and CORS preflight, and checks
  a 0600 bearer token. Never run `llama-server` on TCP without a key.
- **Shared mode whole-model routing (Phase 3a)** reuses the sandboxed
  `llama-server` executor; the remote request reaches it only through
  the daemon's own messages. Ordinary donors run only in Shared mode
  and only while the model plus KV/activation headroom fits their
  memory/duty caps; operator boost/premium nodes are outside the
  volunteer 10% envelope.
- **Shared mode pipeline stages (Phase 3b, including DeepSeek-class
  MoE): ONNX Runtime raw sessions**, one signed subgraph per stage,
  explicit hidden-state + past_key_values tensors, external-data
  weights hashed/signed per tile, stage/expert slices sized to fit
  donor memory caps. Requesters need no local model; warm routes are
  requester-coordinated over iroh. Go onnxruntime_go in executor (cgo,
  exact ORT version coupling; EP silent CPU fallback must fail closed)
  or Rust ort (still 2.0.0-rc.15 Oct 2026). Two executors, not one:
  llama.cpp cannot do stages without forking or insecure RPC — reject
  both.
- **GUI: Tauri v2** (Rust shell, Go daemon as externalBin sidecar).
  Tray + autostart + single-instance + mandatory Ed25519-signed
  updater + sidecars first-party; ~3–10 MB. Caveats: JS/TS frontend,
  webview variance, sidecar signing/notarization bug (pre-sign, test
  early). Runner-up Avalonia (C#/F#, true Linux, tray) but Velopack
  updater feed checksum-only — wrap with own Ed25519/TUF verify.
  MAUI disqualified (no official Linux). Electron disfavored.
  **UI direction:** custom thin Tauri frontend built from permissive
  component libraries and standard primitives (React + TypeScript in
  `app/`), not a fork of an existing chat app; reuse only isolated
  permissive components after license review. The product shell owns
  onboarding, model library, download/activity, chat, governor and
  sponsor slot, with plain-language UX and full local assets/CSP.
- **Crypto/provenance: Go stdlib crypto/ed25519 + crypto/mldsa**
  (Go 1.27), sigstore-go, go-tuf, OMS-Go
  (securesign/model-transparency-go, interop-tested).
  Hybrid Ed25519+ML-DSA-65 manifest signatures, require both.
  OMS v1.0 registry has no ML-DSA key types: run OMS for interop +
  own DSSE hybrid manifest as enforced gate. Rekor v2; PQ Rekor
  not until ~mid-2027.
- **Sandbox/hard cap:** governor process + OS limits + duty-cycle
  watchdog. Linux cgroups v2 cpu.max/memory.max + Landlock/seccomp
  (cpu/io delegation not default in user sessions — probe + degrade).
  Windows Job Objects hard CPU rate + memory limits. macOS: App
  Sandbox + background QoS + watchdog — **no unprivileged hard
  CPU/memory cap exists**; bound is watchdog reaction time.
  **Consumer GPU: no fleet-wide hard cap** (MIG datacenter-only,
  MPS Linux/conflicting on GeForce, Vulkan priority is a hint,
  Metal none). GPU bound = small preemptible chunks + measured duty
  bucket + governor kill. Caps are sliding-window duty ceilings with
  bounded bursts, not instantaneous limits (06 #34); inference work is
  chunked/preempted/queued and must fit the memory cap. Local
  inference is not donation and runs at the user's chosen rate. Cap
  honesty per OS is a product requirement.
- **Storage: single in-place upstream files + SQLite metadata index**
  (06 #2, SPEC §2). Tiles are byte ranges written into one sparse file
  per upstream model file; no second CAS copy. SQLite (WAL) is the
  metadata/hash index only: tile ranges, file SHA-256, pinning and
  eviction state/GC; daemon sole writer, `modernc.org/sqlite` pure-Go.
  Dedup is per whole file (same upstream SHA-256). The governor keeps
  its own tiny cap/envelope state and does not touch the tile index — it
  is the security boundary, so keep it minimal.
- **Ads/premium:** signed static ad manifests (no SDK/tracking);
  signed capability tokens; premium servers same-protocol nodes.
  Billing/ad tooling not verified yet — design inference only.

## Unverified — needs spike/on-device test

Checked by spikes so far (18 Dec 2026): iroh tile transfer throughput
and UDP-blocked behaviour (S1), HTTPS range fallback speed and terms
(S2), Go↔Rust sidecar (S3), llama-server lock-down on Linux (S6),
tiler/validator (S8). Still unverified: S4 signed install,
S7 Rekor acceptance; iroh direct-path % behind symmetric NAT;
Hugging Face's anonymous egress allowance; Windows Job Object CpuRate
denominator; GPU in AppContainer; CUDA MPS on consumer GeForce; Metal
GPU duty-cycle APIs; DirectML ORT status; Velopack feed-signing absence
(absence in sources, not proof); sigstore-rust/.NET Sigstore audit
status; ONNX stage executor end-to-end; Shared mode duty/burst
scheduler and warm-route pipeline; full DeepSeek-class MoE pipeline
feasibility; Tauri sidecar signing/notarization. S1–S8 specs are in
05/07.
