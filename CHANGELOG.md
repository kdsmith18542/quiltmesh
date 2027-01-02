# Changelog

Quiltmesh releases are alpha pre-releases tagged `v0.1.0-alpha.N`; the app
reports its own version as `0.1.N`. Only the latest release gets fixes.
Installers are not signed yet.

## 0.1.16

Tag `v0.1.0-alpha.16` (2027-01-01).

### New

- **Faster first word in Shared mode.** The app connects to the helping PCs
  while you type, sending only the chat's random name before you press Send.
  The helping PCs need this version too. See
  [docs/design/connect-while-typing.md](docs/design/connect-while-typing.md).

### Documentation and project

- Added a [development guide](docs/development.md).

## 0.1.15

Tag `v0.1.0-alpha.15` (2026-12-31).

### New

- **Keep a spare copy.** A switch under **Share & donate**, shown while
  sharing in Shared mode, keeps downloaded models you help run shared after
  you delete them. It uses more disk.
- Added `qm-eval`, a maintainer tool for the `qm-eval-0` quality suite
  (MMLU, GSM8K, IFEval and perplexity). See
  [daemon/docs/qm-eval.md](daemon/docs/qm-eval.md).

### Documentation and project

- Added README badges and a [security policy](SECURITY.md).
- Website updates describe Shared embeddings and list the services as
  running.

## 0.1.14

Tag `v0.1.0-alpha.14` (2026-12-30).

### New

- **Inkling 2 Mini in Shared mode.** The helper holding Inkling 2 Mini's
  looped core runs all three passes and keeps their state. Shared mode lists
  seven models: Qwen3 8B, Qwen4 35B A3B, GLM-4.7-Flash, Muse Glimmer 1.5 30B,
  Qwen3.5 9B, Kimi Linear 48B A3B and Inkling 2 Mini.

### Fixed

- Helpers whose first stage exports recurrent state (Qwen3.5 9B, Kimi Linear
  48B A3B and Inkling 2 Mini) start up correctly.
- On Windows 11 build 26200 and older Windows 10 builds, Quiltmesh passes the
  narrow WebView2 GPU-sandbox workaround so the app window no longer stays
  black; the renderer sandbox stays on.

## 0.1.13

Tag `v0.1.0-alpha.13` (2026-12-30).

### New

- **Three more models in Shared mode:** Muse Glimmer 1.5 30B, Qwen3.5 9B and
  Kimi Linear 48B A3B join Qwen3 8B, Qwen4 35B A3B and GLM-4.7-Flash.
- Shared chats can use up to 8,192 tokens of context (up from 4,096), with
  up to 1,024 tokens per reply.
- **Several chats at once per helper.** A helper with room can serve another
  person instead of showing busy after one chat.
- Split models prepare graphics programs at stage start and keep a program
  cache between stages.
- Windows graphics-card donors use the card inside the confined stage
  sandbox, and clean Windows installs include the Visual C++ runtime.
- Inkling 2 Mini is in the catalogue for Local chat; Shared mode does not
  serve it in this release.

## 0.1.12

Tag `v0.1.0-alpha.12` (2026-12-29).

### New

- **Shared mode in public builds.** Release builds include the Vulkan stage
  runtime and turn on Shared inference; Shared mode stays off until the user
  turns it on.
- **Your PC can help.** On Windows and Linux, users aged 18 or over can set a
  share from 0 to 100% and hold a piece of a model for others within it.
- **Internet limits** from 0 to 100% of the measured connection.
- **Longer Local chats:** up to 32,768 tokens on a graphics card with 6 GB or
  more, and up to 8,192 tokens on the processor.

### Fixed

- Many download repairs, starting with damaged files, and fixes for graphics
  memory use on Windows.

## 0.1.11

Tag `v0.1.0-alpha.11` (2026-12-26).

### New

- Local chats follow the sampling settings recommended in the model
  catalogue, and thinking replies leave room for the answer.
- Long chats say when older messages were left out.
- Graphics memory is freed between chats; Local models unload after 10 idle
  minutes and embeddings run on the CPU.
- Draft guessing on a chain's first donor is on by default where the share
  has room (1.3 to 2.2 times faster decode on two GPU donors with the same
  greedy replies); `-chain-draft=false` turns it off.

### Fixed

- AppImage updates from alpha.9 and alpha.10 reopen the new version properly.
- Linux packages include the OpenMP library needed on minimal Ubuntu installs.

## 0.1.10

Tag `v0.1.0-alpha.10` (2026-12-25).

### New

- **Two new models.** Qwen3.5 9B suits ordinary PCs; Muse Glimmer 1.5 30B is
  for large graphics cards and is slow without one. Both think before
  answering.
- Steadier downloads: when a download stalls, Quiltmesh compares sources and
  a new connection and moves to a clearly faster one.

### Removed

- Mistral Small 4 and gpt-oss 120B are no longer offered; already-downloaded
  copies remain usable.

## 0.1.9

Tag `v0.1.0-alpha.9` (2026-12-25).

### New

- Sharing reaches outside the home network: a project server introduces two
  computers so they can connect directly; model files never pass through the
  server. Some connections still will not work.
- The Share page reports when only the home network can reach the PC, and is
  shorter with details under "More".

## 0.1.8

Tag `v0.1.0-alpha.8` (2026-12-25).

### New

- **In-app updates on Windows and Linux.** Quiltmesh accepts only signed
  update files and installs only when the user presses Update.
- **Choose when to share:** "When idle" or "Always". Limits still apply, and
  sharing still pauses on battery and metered connections.
- Clearer sharing messages say why sharing is waiting.

### Fixed

- Closing the app on Linux with an NVIDIA card no longer shows a system error,
  and the window uses less memory there.

## 0.1.7

Tag `v0.1.0-alpha.7` (2026-12-25).

### New

- In-app updater introduced on Windows and Linux; alpha.7 itself is installed
  by hand and can update to later versions.
- Clearer sharing messages.

## 0.1.6

Tag `v0.1.0-alpha.6` (2026-12-25).

### New

- **Memory page** (off by default): short facts kept as plain files for Local
  chats only, with a model-assisted way to suggest memories.
- Shared embeddings survive a short connection drop and use a second project
  server when the first is down.
- Local replies can be up to four times longer, with a "Thinking…" indicator
  for models that think first.

### Fixed

- The app reconnects after its background service restarts without showing an
  error first.

## 0.1.5

Tag `v0.1.0-alpha.5` (2026-12-24).

### New

- **Shared embeddings trial:** with Shared mode on, turn text into embeddings
  on a project server without downloading the model. The server can read the
  text, so it is not for private content.
- Shared mode connections check who is answering before sending text; Shared
  chat is not offered for models nobody can serve yet.

### Fixed

- The app restarts its background service after a stop or crash and reconnects,
  and starts cleanly after a crash or power cut.
- The window no longer freezes during startup or while an approval dialog is
  open.
- The AppImage keeps its bundled libraries away from system programs so
  `systemd-run` and the service limits keep working.

## 0.1.4

Tag `v0.1.0-alpha.4` (2026-12-23).

- Internal test fix for announcer state pointer safety; no user-facing changes
  listed in the release notes.

## 0.1.3

Tag `v0.1.0-alpha.3` (2026-12-21).

- Shared-mode strategy documented; same feature set as 0.1.2.

## 0.1.2

Tag `v0.1.0-alpha.2` (2026-12-21).

### New

- **Graphics card support.** Local chat uses NVIDIA, AMD or Intel cards through
  Vulkan on Windows and Linux, and Apple GPUs through Metal on macOS. Models
  that do not fit run partly on the card and partly on the processor, with
  automatic CPU fallback.
- Windows detects the graphics card correctly.
- Share & donate shows which models are being shared and when the PC was last
  listed, or why nothing is shared yet.
- Daemon log file at `logs/daemon.log` in the settings folder; it records no
  chat content.

## 0.1.1

Tag `v0.1.0-alpha.1` (2026-12-21).

### New

- First public alpha: built-in model catalogue, verified mirror and peer
  downloads, Local chat, draft-first progressive downloads and downloads that
  continue after restart.
- CPU-only Local inference; Shared mode is experimental and off by default.
- Unsigned installers for Windows (setup/MSI), macOS (Apple Silicon DMG) and
  Linux (AppImage/deb).
