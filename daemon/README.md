# Quiltmesh daemon (Phase 0 MVP)

Go daemon behind the Tauri UI.

## What works in this MVP

- Loads two real, validated preview manifests (Qwen3 0.6B Q8_0 and Qwen3 8B
  Q4_K_M) embedded from the documented pinned Hugging Face URLs.
- Downloads files **only from `huggingface.co` / `*.hf.co`**, following
  allowlisted HTTPS redirects (HEAD resolve, then up to 4 parallel range
  workers).
- Verifies every tile with BLAKE3 before writing it into the sparse model
  file, syncs the file before journalling a completed tile (`<file>.have`),
  resumes from the journal, and finally verifies the whole-file SHA-256.
- Strict GGUF validation from the S8 rules is run before an executor starts
  (`internal/gguf`).
- Manages a local `llama-server` on a private Unix socket inside a 0700
  directory with a per-session API key passed in the environment
  (`LLAMA_API_KEY`), never argv. **CPU-only (`-ngl 0`) is the default** in
  the MVP for safe development on the 8 GB GTX 1080; pass `-gpu` to allow
  GPU offload, with context capped at 4096.
- Streams OpenAI-compatible chat completions from llama-server over SSE to
  the UI. Prompts are never logged.
- Persistent local library state and donation settings (`state.json` for the
  MVP; SQLite metadata index is the planned replacement). Donation API can
  only lower caps and cannot enable the future CPU/GPU/cache toggles yet.
- **P2P transfer sidecar (`sidecar/`, `qm-transfer`):** verified piece
  fetching and seeding over iroh QUIC (ALPN `quiltmesh/0`, BBRv3, direct IP
  paths only), JSON-lines IPC, LAN mDNS discovery
  (`_quiltmesh._tcp.local.`) and tracker announces.
- **Peer+HTTPS parallel scheduler:** when peers are discovered (tracker,
  else LAN), the sidecar fetches missing tiles concurrently with the HTTPS
  range workers. HTTPS workers skip tiles already completed by peers; when
  HTTPS finishes remaining tiles the peer job is cancelled, so a slow or
  missing peer never delays a download. Pause cancels both; resume uses the
  completed-tile journal.
- **Opt-in seeding:** with **Share models I downloaded** enabled, the daemon
  starts seeding only local library files already chosen by the user. The
  upload cap is `uploadCapPct` × `-uplink-mbit` (conservative default
  20 Mbit/s assumption -> 2 Mbit/s at 10%; real uplink measurement is
  pending). Pausing/removing a model stops its seeder; no other files are
  served.
- **Tracker:** `qm-tracker` implements `POST /v0/announce` per SPEC §6 plus
  `GET /v0/peers?man=...` for lookups; run it with
  `go run ./cmd/qm-tracker -addr 127.0.0.1:8787` and pass
  `-tracker http://127.0.0.1:8787` to daemons. Announcements are not signed
  yet.
- **Verified in local two-node test:** tracker + Node A seeding local Qwen3
  0.6B (opted in) -> Node B downloaded with peers+HTTPS in parallel in 11.4s
  with 73% of bytes from the peer and matching SHA-256. LAN mDNS discovery
  was verified directly between two `qm-transfer` processes.
- **Local five-seeder gate lab:** five seeders on one machine, each capped
  by the default 10% setting (20 Mbit/s assumed uplink -> 2 Mbit/s each),
  HTTPS disabled: a 16 MiB model downloaded in 13.6s at 9.88 Mbit/s, 98.8%
  of the seeders' 10 Mbit/s allowed supply, with matching SHA-256. Pieces
  were reduced to 256 KiB so all five seeders stayed busy instead of one
  sitting out on a low-piece-count file. This is a loopback lab gate, not
  the five-volunteer-connection Phase 0 gate. Run with
  `go test -tags gate -v ./internal/transfer -run TestFiveSeedersGate`
  (needs a built `qm-transfer`).

## Known MVP limits

- Built-in preview catalogue is **not signed/transparency-logged yet**
  (S7/S4 pending) and is labelled as preview data in the UI.
- Sidecar fetches missing tiles in parallel with HTTPS (some duplicate
  fetching can occur at the tile level); piece-level scheduling and
  measurement of real uplink capacity are follow-ups.
- No governor process/sandbox yet (S5 pending); rate limiting is the
  sidecar's upload token bucket and settings validation.
- If the sidecar crashes or exits unexpectedly, the daemon clears its stale
  seed handles and re-seeds opted-in local models after a capped backoff
  (1s doubling to 32s; reset on a successful seed). Pending peer fetches
  fail over to HTTPS.
- Preview catalogue manifests are still labelled preview data: the DSSE
  hybrid signature and signed tiler-list verification layer is implemented
  in `internal/provenance` with tests, but wiring signed catalog loading,
  index trust lists and the Rekor inclusion proof (S7, needs maintainer
  approval for public entries) is still pending.
- Single-model llama-server process; switching models restarts the executor.
- Relay mode is disabled in the MVP sidecar: direct IP paths only (LAN or
  port-forwarded home connections); relay/hole-punching integration is
  pending.

## Run

```bash
cd daemon
go test -p 8 ./...
go build -p 8 -o qm-daemon ./cmd/qm-daemon
./qm-daemon -state-dir /tmp/quiltmesh-state -addr 127.0.0.1:8791
```

The daemon writes `<state-dir>/daemon.json` with `{url, token, pid}` (0600).
All API routes require `Authorization: Bearer <token>`, an exact loopback
`Host`, and (when present) the Tauri/dev-app origins.

Point the executor at a llama-server binary:

```bash
QUILTMESH_LLAMA_SERVER=/path/to/llama-server ./qm-daemon ...
```

For CPU development use the CPU build from S6
(`spikes/S6-lockdown/work/bin-cpu/llama-server`) or another CPU-only build.
Do not point the MVP at a GPU build with large context on the 8 GB dev card.

## API (v0.1)

- `GET /api/status`
- `GET /api/catalog` — model views with size/fit/download state/job
- `GET /api/models/{id}`
- `POST /api/models/{id}/download` — start/resume verified download
- `POST /api/models/{id}/pause`
- `POST /api/models/{id}/cancel`
- `DELETE /api/models/{id}` — remove local model files
- `GET /api/downloads` — jobs + local library
- `GET /api/settings` / `PUT /api/settings` — donation settings (lower only)
- `POST /api/models/{id}/chat` — SSE stream: `{"delta":"..."}` then
  `[DONE]`, or `{"error":"..."}`
