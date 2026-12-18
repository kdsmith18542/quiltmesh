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

## Known MVP limits

- Built-in preview catalogue is **not signed/transparency-logged yet**
  (S7/S4 pending) and is labelled as preview data in the UI.
- P2P tile transfer sidecar is not wired yet; HTTPS fallback is implemented
  first. `peerShare` is therefore 0.
- No governor process/sandbox yet (S5 pending).
- Preview manifests are the tile-relevant payload; full DSSE envelope
  verification arrives with the provenance work.
- Single-model llama-server process; switching models restarts the executor.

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
