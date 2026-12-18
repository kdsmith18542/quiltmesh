# Quiltmesh Phase 0 UI prototype

This is the first product UI shell, built as a Tauri v2 + React + TypeScript
app under `app/`. It is intentionally a **mock-data prototype** for UX review
and the Phase 0 usability gate:

- No daemon connection yet; models, download progress and chat replies are
  simulated in-browser.
- No real model downloads, no `llama-server` execution, no Vulkan/CUDA work,
  and no peer/HTTPS traffic. Safe to run on the 8 GB GTX 1080 dev machine.
- The catalogue is sample data only; do not treat model sizes/speeds as
  production manifest values.

## Run (frontend only)

```bash
cd app
npm install
npm run dev        # http://127.0.0.1:1420
npm run build      # typecheck + production assets into dist/
npm test
```

## Tauri shell check

The minimal Tauri v2 shell is in `app/src-tauri/`. Use at most 8 parallel
compile jobs on the dev machine (`-j 8`):

```bash
npm run build
cargo check -j 8 --manifest-path app/src-tauri/Cargo.toml
```

Do not run `llama-server` or any model inference as part of UI work; see
`../07-phase0-spikes.md` for the 8 GB GPU safety rules when GPU work is
intentionally scheduled.

## What is in the prototype

- First-run welcome/consent flow: donation off by default, separate sharing
  choices, clear explanation.
- Discover: search, filters, model cards with plain-language fit indicators.
- Model detail: size, memory fit, license/trust, one-click "Get & run".
- Downloads: simulated peer + HTTPS progress, pause/cancel, local library.
- Chat: simulated streaming response, stop/copy, model trust pill.
- Share & donate: storage/seeding opt-ins, Phase 3 CPU/GPU preview, caps,
  pause control, plain-language consent.
- One static, labelled sponsor slot; no tracking or remote scripts.

## Next UI steps

1. Review this shell with 5 non-technical testers against the birthday-message
   task in `07-phase0-spikes.md`.
2. Replace mock state with calls to the Go daemon IPC (when Phase 0 daemon
   exists) behind a typed client module.
3. Add real model manifest fields, hardware profile, and live governor meters;
   never allow the web view to raise caps.
