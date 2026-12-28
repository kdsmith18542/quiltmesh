# Quiltmesh desktop app

Tauri v2 + React + TypeScript desktop UI wired to the local Go daemon in
`../daemon/`.

## Run the full local MVP

```bash
# 1. Build and start the daemon (state dir must match what the UI reads)
cd ../daemon
go build -p 8 -o /tmp/qm-daemon ./cmd/qm-daemon
QUILTMESH_STATE_DIR=/tmp/quiltmesh-state /tmp/qm-daemon -addr 127.0.0.1:8791

# 2. In another terminal: browser dev UI (Vite proxies /api to the daemon)
cd ../app
npm install
npm run dev        # http://127.0.0.1:1420
```

The dev proxy reads `<state-dir>/daemon.json` (0600) written by the daemon
and injects its bearer token server-side, so the browser never receives the
token. Tauri production builds use the `daemon_config` Rust command to read
the same file and call the loopback API directly with strict Host/Origin/token
checks. If no daemon config exists, the Tauri shell starts `qm-daemon`
automatically when it finds it via `QUILTMESH_DAEMON`, next to the app
binary, or on `PATH`, and stops that child on exit.

### Run the desktop shell locally

```bash
cd app
npm run build
cargo build -j 8 --manifest-path src-tauri/Cargo.toml
cp ../daemon/qm-daemon src-tauri/target/debug/qm-daemon   # or set QUILTMESH_DAEMON
src-tauri/target/debug/quiltmesh
```

(`qm-daemon` is built with `go build -p 8 -o qm-daemon ./cmd/qm-daemon` in
`../daemon`.) The desktop shell starts the daemon on a random loopback port,
passes `-tracker https://tracker.quiltmesh.com` and
`-tracker https://tracker2.quiltmesh.com` (only contacted after opt-in
Shared/seeding activity; never in Local mode), and reads its config from
`<state-dir>/daemon.json`. The daemon defaults its requests-board proxy to
`https://requests.quiltmesh.com` unless overridden.

## Build and checks

```bash
npm run build      # typecheck + production assets into dist/
npm test           # formatter/catalogue tests + mocked daemon UI tests
cargo check -j 8 --manifest-path src-tauri/Cargo.toml
```

The UI never starts inference itself. The daemon puts as many layers on the
graphics card as fit; start it with `-local-gpu off` to keep UI work on the CPU.
Context is capped at 4096.
GPU test settings are in `../07-phase0-spikes.md`.

## What is wired to the daemon

- Catalogue and device profile from `GET /api/catalog`, `/api/status`.
- Share & Donate shows the daemon's persisted monthly seeding usage and cap
  from `/api/status` (polled while the page is open).
- First-run onboarding starts in Local inference; Share & donate settings
  come from `GET/PUT /api/settings` and `GET /api/governor`. The daemon enforces
  lower-only UI updates: lowering caps, disabling resources and leaving Shared
  mode go directly through `/api/settings` or `/api/governor`; enabling Shared
  mode/seeding or raising caps invokes the Tauri command
  `approve_governor_envelope`, which reads the 0600 native token from the
  governor-owned state directory, shows an OS-native confirmation dialog and
  only after approval calls `PUT /api/governor/native`; the daemon forwards the
  approval header to the separate `qm-governor` watchdog, which owns the
  authoritative envelope/lease state. Cancellation or running the web UI
  without the native shell fails closed with nothing changed.
- Verified HTTPS tile downloads: start/pause/resume/cancel/delete and progress
  polling via `/api/models/{id}/download`, `/pause`, `/cancel`, `DELETE`.
- Peer-assisted downloads and opt-in seeding when the daemon is started with
  the `qm-transfer` sidecar and a tracker (or LAN mDNS peers); progress shows
  the peers/HTTPS split via `peerShare`.
- Streaming chat through `POST /api/models/{id}/chat` SSE from the local
  `llama-server` (`internal/infer`), with stop/copy and plain-language errors.
  Chat history lives in memory only: **New chat** aborts any in-flight stream,
  clears messages/draft state, and a jsdom canary test checks that prompts and
  replies never enter `localStorage`, `sessionStorage` or cookies across
  clear/restart. A local best-effort sensitive-content check flags
  health/financial/secret-like drafts using fixed category labels only (never
  storing, transmitting or repeating matched text and never blocking send).
  **Export** is an explicit per-conversation action after a plain
  confirmation warning that downloads a Markdown file; it leaves no app-side
  copy and keeps Web Storage untouched. In Shared mode, models whose daemon
  entry reports `sharedReady` open a Shared requester chat (no local model
  download needed) through `POST /api/models/{id}/shared-chat`, with the reply
  computed by a chain of donors joined through the relay and
  tokenized/detokenized locally by the daemon. Before sending, the local placeholder-swap helper
  (`src/lib/placeholder.ts`) replaces e-mail/phone/card/IBAN/introduced-name
  items with in-memory placeholders and restores them locally in the reply;
  the vault is cleared on New chat, unmount or leaving Shared mode and never
  touches Web Storage or logs.
- **Memory page:** off by default. Short facts about the user, kept as files by
  the daemon and used in Local chats only
  ([chat-memory](../docs/design/chat-memory.md)).
- **Embeddings:** on this device, or on a project server when the user picks
  Shared.
- **Model requests page:** searchable/filterable/sortable request list, advisory
  voting, private abuse/license reports and a metadata-only request form. It
  talks only to the daemon proxy under `/api/requests` (which forwards to a
  configured `qm-requests` service); submissions never upload model weights,
  render notes as plain text, and use an in-memory anonymous per-session bucket
  for rate limiting (not persisted to `localStorage`/IndexedDB/cookies and not
  linked to device keys, chat or model usage). Maintainer review and signed
  catalogue publication remain separate, and voting never guarantees acceptance.
- **Abuse reports:** completed Shared mode replies offer a Report abuse
  control (reason plus optional note) backed by the daemon
  `/api/shared/reports` proxy and the private maintainer report queue;
  prompts, replies and tokens are never included.
- Honest trust labels: built-in preview manifests are unsigned preview data;
  a daemon given `-signed-catalog` and `-trust-roots` verifies hybrid-signed
  manifests against a signed tiler list and labels them
  `Signed manifest · <tiler>`. Production transparency-log proofs are still
  pending deployment.
- Share & Donate explains when opt-in seeding is temporarily held (on battery,
  unknown power source, or waiting for user inactivity unless the user chose to
  share always), using the
  daemon's `idle` and `power` fields in `/api/status`.
- **Local inference** is the default mode (private, no donation, no P2P
  traffic). **Shared mode** is an explicit opt-in on Share & donate with a
  plain-language warning; leaving it stops sharing and clears contribution
  toggles. The Model requests page is wired to the metadata-only
  `qm-requests` backend through the daemon proxy. The embedded maintainer
  console is served by `qm-requests` at `/admin` with the admin token
  configured (project instance at `https://requests.quiltmesh.com`);
  Shared mode requester chat is wired to the daemon tokenizer and encrypted
  relay path, while hosted project-index deployment and advanced
  route/operator controls remain pending.

## Still pending

- Cross-OS governor sandbox validation and manual native-dialog tests are
  pending: the Tauri shell spawns `qm-governor`, which supervises `qm-daemon`
  on Linux (cgroup v2 CPU/memory/tasks limits + Landlock + seccomp, live
  envelope-linked limits and a separate uncapped Local-inference executor
  cgroup), Windows (Job Object CPU/memory + memory-limit watchdog +
  AppContainer with a named-pipe daemon API and a separate uncapped
  local-executor helper Job; the Rust shell bridges loopback TCP to the pipe
  for the webview and uses the pipe for native approval) and macOS (Seatbelt
  + QoS + watchdog with a watchdog-excluded local-executor helper over an
  inherited socketpair fd); Share & donate shows a warning whenever
  `/api/status` reports a degraded or unavailable sandbox layer. Reporting
  idle/power via `PUT /api/idle` / `PUT /api/power` from a sandboxed
  supervisor remains future work. The installers include the sidecar, which accepts
  `-relay-url` / `QUILTMESH_RELAYS` for relay setup and hole punching, never
  bulk; seeding uses `-p2p-port` with automatic UPnP/NAT-PMP/PCP router
  mapping, pauses on battery/idle-only/metered where detected, and stops at the
  user's monthly limit (50 GiB by default).
- No sponsor ad manifests/serving yet; the sidebar slot is a static labelled
  placeholder.
- Rekor transparency-log inclusion proofs, production signing-key custody
  (06 #13) and a hosted/index publishing flow are pending.

## In-app updates

The app asks `https://quiltmesh.com/updates.json` for the newest version only
after the user turns checking on, then at each start, or when the user presses
"Check now". It installs only when the user presses "Update". Linux AppImage and `.deb` and Windows installs can
update; macOS installs cannot yet. An empty `pubkey` in
`src-tauri/tauri.conf.json` turns the feature off.

Each release needs a higher version number, set in `package.json`,
`package-lock.json`, `src-tauri/Cargo.toml`, `src-tauri/Cargo.lock`,
`src-tauri/tauri.conf.json` and `src/lib/version.ts`.
The number is plain (`0.1.7` for `alpha.7`) because the Windows MSI format does
not take names like `0.1.0-alpha.7`.

The update key stays off CI:

1. Once: `npx tauri signer generate -w <key file>` with a password, then put
   the public key in `tauri.conf.json`. Back up both: without them, installed
   apps cannot be updated.
2. After publishing a release:
   `QUILTMESH_UPDATE_KEY=<key file> infra/release/sign-update.sh <tag> updates.json`
3. Put `updates.json` on the website. Until then no app is offered the release.
