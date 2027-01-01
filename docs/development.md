# Development

## Layout

| Path | Contents |
|---|---|
| `app/` | Tauri v2 + React/TypeScript desktop app, Rust shell in `app/src-tauri/`, and its tests |
| `daemon/` | Go daemon, governor, stage executor, CLI commands under `cmd/qm-*`, internal packages and `daemon/docs/` |
| `sidecar/` | Rust `qm-transfer` iroh peer transfer sidecar (toolchain pinned in `sidecar/rust-toolchain.toml`) |
| `infra/` | Release fetch/sign scripts, mirror, embedding/ONNX helpers, CI helpers and server assets |
| `spikes/` | Phase 0 transfer, sandbox, lockdown, tiler and ONNX spikes; reports in `spikes/results/` |
| `docs/design/` | Feature design notes (Shared mode, embeddings, output streaming, headless CLI, etc.) |
| `*.md` at root | Vision, architecture, security, roadmap, privacy, routing, catalogue, governor, credits and relay runbook |
| `SPEC.md` | Protocol specification (draft) |
| `.github/workflows/` | CI workflows (below) |
| `app/README.md`, `daemon/README.md`, `sidecar/README.md` | Component build and usage notes |

## Building and testing

Requirements: Go (version in `daemon/go.mod`), Node.js (version in
`app/.nvmrc`), and Rust (with the toolchain in `sidecar/rust-toolchain.toml`).

```sh
# Daemon, governor and CLIs
(cd daemon && go vet ./... && go test ./...)

# Desktop app
(cd app && npm ci && npm run build && npm test)
(cargo test --locked --manifest-path app/src-tauri/Cargo.toml --lib)

# Transfer sidecar
(cd sidecar && cargo test --locked --release && cargo build --locked --release)
```

Release builds also fetch pinned llama.cpp and Skippy binaries with
`infra/release/fetch-llama.sh` and `infra/release/fetch-skippy.sh`. The
build scripts and each component README cover platform-specific sandbox and
GPU setup.

## Continuous integration

CI uses `.github/dependabot.yml` for weekly dependency updates, including
GitHub Actions. Workflows pin Actions to full commit SHAs with version
comments; keep that style when adding a workflow.

| Workflow | Triggers | What it checks |
|---|---|---|
| `repo-checks.yml` | Push to `main`, PRs, manual | Workflow YAML syntax and full-SHA Action pins, app version consistency across the six build files, `CHANGELOG.md` entry for the app version, required docs links, and `bash -n` on tracked shell scripts |
| `app.yml` | Push to `main` and PRs touching `app/**`, weekly, manual | Frontend build and Vitest suite; Windows Tauri Rust bridge tests; unsigned desktop bundles for Windows, Linux and macOS (macOS Intel on PRs, Apple silicon on weekly/manual runs) |
| `daemon.yml` | Push to `main` and PRs touching `daemon/**`, weekly, manual | `go vet`, Go tests, privacy P2/P3/P6/P7/P8/P10 and Shared requester acceptance tests, Linux build plus Windows/macOS cross-builds, `govulncheck`; Windows/macOS supervisor and sandbox tests including a real ONNX stage; Windows Shared end-to-end tests; weekly/manual full Windows suite with pinned Skippy and Qwen3 0.6B |
| `ggml-types.yml` | Push to `main` touching GGUF/CI script, weekly, manual | Compares the GGUF validator's ggml type table with llama.cpp `gguf-py` constants |
| `go-spikes.yml` | Push to `main` and PRs touching S2/S5/S6/mirror, weekly, manual | `go vet`, tests/builds and `govulncheck` for S2 HTTPS, S5 sandbox smoke, S6 lockdown and mirror |
| `p2p-gate.yml` | Push to `main` and PRs touching `sidecar/**` or `daemon/**`, manual | Builds the sidecar and runs the five-seeder gate lab |
| `relay-monitor.yml` | Every 10 minutes, manual | Probes both public relays (TLS and canary frame); opens/comments on failure and closes the alert issue on recovery |
| `release-bundle.yml` | Called by `release.yml` | Reusable per-OS installer build: daemon/governor/sidecar, pinned llama-server and Skippy, frontend, Tauri bundle and artifact upload |
| `release.yml` | Tag push `v*`, manual | Runs `release-bundle.yml` for Windows, Linux and macOS; on a tag push creates a draft pre-release with checksums and adds the macOS installer when ready; manual runs build only |
| `s3-sidecar.yml` | Push to `main` and PRs touching S1/S3, weekly, manual | Builds and self-tests S3 on Linux, macOS and Windows; runs `govulncheck`/`cargo audit`; weekly/manual double-build reproducibility check |
| `s5-macos.yml` | Push to `main` touching S5/hardware, manual | Seatbelt sandbox escape, CPU/memory caps and real-program tests on macOS |
| `s5-macos-remote.yml` | Push to `main` touching the workflow, manual | Two-machine macOS/Linux sandboxed peer transfer over a public relay, exchanging tickets as run artifacts |
| `s5-windows.yml` | Push to `main` touching S5, manual | Job Object/AppContainer escape, CPU/memory caps, named-pipe API and sidecar tests on Windows |
| `s5-windows-remote.yml` | Push to `main` touching the workflow or S5 CI scripts, manual | Two-machine Windows/Linux sandboxed peer transfer over a public relay, exchanging tickets as run artifacts |
| `s8-tiler.yml` | Push to `main` and PRs touching S8, weekly | `go vet`, tests, a 2-minute fuzz run and `govulncheck` on Linux and Windows |
| `sidecar.yml` | Push to `main` and PRs touching `sidecar/**`, manual | Sidecar privacy canary, release tests and release build |
| `tokenizer-assets.yml` | PRs touching catalogue/chainplan/GGUF/tokenizer/manifest, weekly, manual | Checks every catalogue model tokenizer/chat template and Shared model memory shape against model headers |

CI runs on GitHub-hosted runners and cannot validate code signing, real
native approval dialogs, or every GPU/driver combination. Some workflows are
path-filtered and some run only weekly or manually, so branch protection should
list the required checks explicitly.

## Release process

The app version is plain `X.Y.Z` (no suffix) and must match in six files:
`app/package.json`, `app/package-lock.json`, `app/src-tauri/Cargo.toml`,
`app/src-tauri/Cargo.lock`, `app/src-tauri/tauri.conf.json` and
`app/src/lib/version.ts`. The release tags are `v0.1.0-alpha.N` for app
version `0.1.N`.

1. Update the version in those six files, `CHANGELOG.md` and
   `infra/release/alpha-notes.md`.
2. Merge to `main` and wait for the relevant CI workflows to pass.
3. Push the release tag (for example `v0.1.0-alpha.15`). `release.yml` builds
   Windows and Linux installers, starts the long macOS installer build, and
   creates a draft pre-release with the installers and `SHA256SUMS`. The macOS
   installer and its checksum are added to the draft when that job finishes.
   Review and publish the draft manually.
4. After publishing, sign the installers for the in-app updater on the machine
   holding the update key:
   `QUILTMESH_UPDATE_KEY=<key file> infra/release/sign-update.sh <tag> updates.json`,
   then publish `updates.json` on the website.

A manual `release.yml` run builds the bundles only and does not create a
release. Installers are currently unsigned.

### Known release limitations and recommendation

- `release.yml` triggers on any `v*` tag. It does not check that the tag
  matches the app version, that `CHANGELOG.md`/`alpha-notes.md` are current,
  or that CI passed for the tagged commit. It builds installers from the tag
  rather than promoting CI-tested artifacts.
- The release is split across Windows/Linux and macOS jobs because hosted macOS
  runners can be slow or unavailable; the draft can sit waiting for macOS.
- Recommendation: move to a manual `workflow_dispatch` release with `version`
  and `publish` inputs, have a CI workflow build and smoke-test/checksum the
  installers for `main`, and have release.yml download and verify those
  artifacts for the same commit before tagging. That is a larger workflow
  rewrite and was deliberately left as a follow-up to avoid breaking the
  current release path.
