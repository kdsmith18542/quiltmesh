# Quiltmesh

[![CI](https://img.shields.io/github/actions/workflow/status/kdsmith18542/quiltmesh/repo-checks.yml?branch=main&label=CI)](https://github.com/kdsmith18542/quiltmesh/actions/workflows/repo-checks.yml?query=branch%3Amain)
[![App UI](https://github.com/kdsmith18542/quiltmesh/actions/workflows/app.yml/badge.svg?branch=main)](https://github.com/kdsmith18542/quiltmesh/actions/workflows/app.yml)
[![Daemon](https://github.com/kdsmith18542/quiltmesh/actions/workflows/daemon.yml/badge.svg?branch=main)](https://github.com/kdsmith18542/quiltmesh/actions/workflows/daemon.yml)
[![CodeQL](https://github.com/kdsmith18542/quiltmesh/actions/workflows/github-code-scanning/codeql/badge.svg?branch=main)](https://github.com/kdsmith18542/quiltmesh/actions/workflows/github-code-scanning/codeql)
[![Release](https://img.shields.io/github/v/release/kdsmith18542/quiltmesh?include_prereleases)](https://github.com/kdsmith18542/quiltmesh/releases)
[![License: AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)

Quiltmesh is a desktop app and peer-to-peer network for running open AI
models on ordinary home PCs and laptops. It is open source and free to use.

- **Find and download models** from a built-in catalogue. Downloads come
  from other users, BitTorrent-style, with an HTTPS mirror as fallback.
  Every piece is checked against the catalogue's checksums.
- **Local mode** runs a downloaded model privately on your own machine at
  full speed. Nothing is shared or donated while Local mode is on.
- **Shared mode** is opt-in. It has its own chat that runs on the network
  without a full download. Donors run small **slices** of a model, never
  a whole model, within a share of their CPU, GPU, RAM and VRAM that they
  choose on a slider from 0 to 100%. Upload and download have sliders too.
  Capped, CPU-only maintainer nodes fill gaps while
  the network is small.
- **Reciprocity credits** reward reliable donors with priority in Shared mode.
  Ad-boost and premium servers are planned to fund the project while keeping
  access free.

Local mode is the default. Shared mode is an explicit opt-in that turns on
donation, seeding and peer traffic.

## How it works

| Part | Role |
|---|---|
| **Desktop app** (`app/`) | Tauri v2 + React/TypeScript UI: catalogue, downloads, Local and Shared chat, donation caps, activity and meters. |
| **Daemon** (`daemon/cmd/qm-daemon`) | Go service behind the app: catalogue, verified downloads, local `llama-server` supervision, Shared mode requester and donor, loopback API. |
| **Governor** (`daemon/cmd/qm-governor`) | Separate watchdog that owns the donation caps. It leases work to the daemon, meters CPU/GPU duty and memory, and kills donor work that exceeds a cap. The app can only lower caps; raising them needs a native OS approval. |
| **Transfer sidecar** (`sidecar/`) | iroh-based peer transfer: verified pieces, seeding, LAN and tracker discovery. |
| **Stage runtime** | Pinned [Skippy fork](https://github.com/kdsmith18542/Skippy-QM) for donor stage chains on Linux and Windows (CPU and Vulkan; CUDA stage bundles are built for Linux but the daemon selects Vulkan for GPU stages today). |
| **Network services** | Tracker, relays, mirror, catalogue, update and model-request services (`daemon/cmd/qm-*`, `infra/`). |

Donation is enforced by the operating system as well as by the governor:
cgroup v2 + Landlock/seccomp on Linux, Job Objects + AppContainer on
Windows, and Seatbelt + a process-tree watchdog on macOS. Local mode runs
in a separate, uncapped executor.

Shared mode traffic goes end to end encrypted through relays. A fresh key
is used for each conversation. Donors see the work they compute, and the
app labels this in every Shared conversation. Spot checks replay work on a
second donor to catch wrong results. See
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md).

## Status

Pre-release. Working today:

- Built-in catalogue, verified peer + HTTPS downloads, resume and seeding.
- Local chat and local embeddings (`POST /api/models/{id}/embeddings`).
- Governor caps with OS enforcement on Linux, Windows and macOS.
- Shared mode chat and embeddings over relays, with signed receipts,
  spot checks and denylist (the blind-token priority issuer is built but
  not yet deployed).
- Shared mode donor stage chains on Linux and Windows with automatic slice assignment,
  a waiting line, warm stage workers and a live development rollout
  ([P6](spikes/results/P6.md),
  [design](docs/design/shared-mode-assignment.md)); Shared mode has been
  public since alpha.12, with 8,192-token context and Inkling 2 Mini support
  in current builds.
- Every completed Shared mode answer has an abuse report control backed by
  the private maintainer queue.
- Cross-host relay privacy tests P4 and P5 pass
  ([spikes/results/P4.md](spikes/results/P4.md),
  [spikes/results/P5.md](spikes/results/P5.md)).

Still open:

- Longer Shared contexts (above 8,192 tokens) and MoE models have run in the lab
  ([P7](spikes/results/P7-chain-guessing.md#three-gpus-through-the-relay),
  [moe-pipeline](docs/design/moe-pipeline.md)), not yet through the whole app.
  Cross-host GPU chains have run through the daemon's Shared chat path on two
  remote GPUs with a test tracker and the public relay, including automatic
  slices and draft guessing; wider real-home donor/network tests remain.
- macOS donor stage chains.
- Publishing the signed catalogue (its app-side fetch/verify code is built;
  production keys and public artifacts are pending), signed installers and
  production signing-key custody.
- Public transparency log deployment.
- A second independent iroh relay.
- Cross-OS and IPv6 privacy capture tests.

The roadmap and its pass/fail gates are in
[05-roadmap-kill-gates.md](05-roadmap-kill-gates.md). Every accepted
design decision is recorded in [06-decisions.md](06-decisions.md).

## Building

Requirements: Go (version in `daemon/go.mod`), Node.js, and Rust for the
Tauri shell.

```bash
(cd daemon && go build -o ../bin/ ./cmd/qm-daemon ./cmd/qm-governor)
(cd app && npm install && npm run dev)
```

Full instructions: [app/README.md](app/README.md) (desktop app),
[daemon/README.md](daemon/README.md) (daemon, governor, CLIs and API), and
[docs/development.md](docs/development.md) (layout, checks, CI and releases).

## Public services

`https://mirror.quiltmesh.com`, `https://tracker.quiltmesh.com`,
`https://tracker2.quiltmesh.com`, `https://requests.quiltmesh.com`,
`https://catalog.quiltmesh.com`, `https://relay1.quiltmesh.com` and
`https://relay2.quiltmesh.com`; the app checks for updates at
`https://quiltmesh.com/updates.json`. A project seed node serves the built-in
preview models.

## Documentation

- [00-vision.md](00-vision.md): vision and non-goals
- [01-architecture.md](01-architecture.md): daemon, compiler, tile store, transfer, inference, roles
- [02-stack-decision.md](02-stack-decision.md): software stack and rationale
- [03-security-and-governor.md](03-security-and-governor.md): threat model, donation caps, governor
- [05-roadmap-kill-gates.md](05-roadmap-kill-gates.md): phases and pass/fail gates
- [06-decisions.md](06-decisions.md): accepted decisions and open items
- [07-phase0-spikes.md](07-phase0-spikes.md): Phase 0 spikes and test plan
- [08-privacy-and-data-protection.md](08-privacy-and-data-protection.md): privacy requirements and acceptance tests
- [09-shared-inference-routing.md](09-shared-inference-routing.md): Shared mode protocol, routes, slicing, receipts
- [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md): catalogue, model requests and moderation
- [11-resource-governor-design.md](11-resource-governor-design.md): caps, duty-window scheduler, per-OS enforcement
- [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md): identity, receipts, reciprocity credits
- [13-relay-operator-runbook.md](13-relay-operator-runbook.md): running an iroh relay
- [SPEC.md](SPEC.md): protocol specification (draft)
- [docs/design/](docs/design/): feature designs (Shared mode chains, embeddings, output streaming, headless CLI and network status)
- [spikes/results/](spikes/results/): measurement and test reports
- [docs/development.md](docs/development.md): layout, CI workflows, release process and limitations
- [CHANGELOG.md](CHANGELOG.md): release history
- [SECURITY.md](SECURITY.md): vulnerability reporting and scope

## Background research

The design draws on reviews of relay-mesh compressed inference, BitTorrent
tile swarms and token-free open-weights networks. Findings it depends on:

- Speculative decoding helps only when enough guesses are accepted. Shared
  mode relies on it for speed and keeps only tokens the model picks itself.
- Over a WAN, recomputing beats migrating KV cache.
- 4-bit weights with 8/4-bit KV cache is the quality sweet spot.
- Signed receipts don't prove correct computation; spot checks do.
- Activations can leak prompts, so donors are treated as able to read
  the work they compute.
- A listing count is not a measure of seed health.

Torrent mirroring of models and relay-based inference each exist
elsewhere. Quiltmesh combines discovery, tile swarm, a budget compiler,
tiered inference, reciprocity and a hard-capped governor in one app for
home users.

## Charter

The core stays free. No tracking ads. Local inference is never
paywalled. Paid features never intentionally degrade the free Shared
mode. Changes to how the project is funded are announced with their
reasons.

## Security

Please report vulnerabilities privately. The [security policy](SECURITY.md)
explains how.

## License

GNU Affero General Public License v3.0 or later (AGPL-3.0-or-later); see
[LICENSE](LICENSE). Third-party code vendored under `spikes/` keeps its
own license headers.
