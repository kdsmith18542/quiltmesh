# Headless CLI (`qm`)

Date: 23 Dec 2026. Status: phases 1 to 4 built (28 Dec 2026); see the
[daemon README](../../daemon/README.md#terminal-commands-qm) for the command
surface and operator config. Builds on:
[README](../../README.md),
[governor design](../../11-resource-governor-design.md),
[Shared mode assignment](shared-mode-assignment.md),
[skippy chain](skippy-chain.md), and
[`qm-sign`](../../daemon/docs/qm-sign.md).

## Intent

Make every important Quiltmesh operation usable from a terminal on a
headless Linux host: Local and Shared inference, model management,
embeddings, donating, and the operator checks needed to run project and
boost nodes.

`qm` is a thin client for the existing daemon/governor loopback API and
existing operator tools. It is not a second inference engine, scheduler or
control plane. The desktop app and `qm` use the same daemon, the same
governor limits and the same security checks.

## Non-goals

- No second daemon, network listener or public control plane. The CLI runs
  on the same host as `qm-daemon` and talks to its loopback API. Remote
  hosts are administered through their normal service/SSH setup.
- No way to bypass the governor or the native approval rule. Enabling
  Shared mode or raising caps still needs an explicit local gesture; the CLI
  is a local native client, not an escalation path.
- No prompt or answer persistence, chat history files, or logging of
  tokens, prompts, replies or hidden states.
- Not a replacement for `qm-sign`, `qm-plan`, `qm-tile`, the stage tools or
  the embedded requests console. Operator commands call or validate their
  existing outputs instead of reimplementing them.
- Headless chain donation works on Linux and Windows, matching the daemon.
  The client itself can work wherever the daemon runs.

## Principles

- **Local discovery.** Find the daemon through
  `QUILTMESH_STATE_DIR`, `--state-dir` or the default config location's
  `daemon.json` (0600). Read the bearer token from that file; never accept a
  token in argv, environment visible to other users, or logs.
- **Explicit consent.** Local mode is the default. Lowering caps, disabling
  resources and leaving Shared mode work without native approval; enabling
  Shared work or raising caps requires the governor-owned native approval
  token and an interactive TTY confirmation showing the exact envelope.
  Non-interactive scripts must be refused rather than given a `--yes`
  bypass. Unattended project nodes use a pre-provisioned operator envelope
  at service start, not an unattended consumer approval.
- **No content on disk.** Chat is memory-only by default. `--export FILE`
  is an explicit user action with a plain warning; there is no automatic
  transcript or shell history entry containing prompts.
- **Stable automation surface.** Human output is plain text; `--json`
  emits documented, versioned objects. Streaming chat emits newline-delimited
  events on stdout and human progress on stderr. Exit codes are stable:
  `0` success, `1` operation failed, `2` usage/config error, `3` daemon
  unavailable, `4` approval required/denied, `5` no route/capacity.
- **No direct state edits.** Commands use the daemon API rather than writing
  `state.json`, governor state, leases or caches. If a needed API is
  missing, add a narrow authenticated endpoint with tests instead of
  coupling the CLI to internal storage.
- **Operator separation.** Consumer commands are safe by default. Operator
  commands live under `qm ops`, require an explicit 0600 operator config
  and separate admin credentials, default to read-only, and never put
  secrets in argv or output. On relay/tracker/seed-only hosts, operator
  checks must not start inference workloads.

## Command surface

Final command names are an implementation decision; this is the intended
surface.

| Area | Commands |
|---|---|
| Status | `qm status`, `qm capacity`, `qm doctor`, `qm version` |
| Models | `qm models list`, `qm models search`, `qm models show <id>` |
| Downloads | `qm download <id> [--draft=0]`, `qm downloads`, `qm pause <id>`, `qm resume <id>`, `qm cancel <id>`, `qm remove <id>` |
| Inference | `qm chat <model> [--local\|--shared] [--system TEXT] [--max-tokens N] [--temperature X] [--no-stream] [--json]`, `qm embed <model> [TEXT]` |
| Donating | `qm share status`, `qm share on`, `qm share off`, `qm settings show`, lower-only settings updates, `qm cache list`, `qm cache remove <id>` |
| Requests | `qm requests list`, `qm requests show <id>`, `qm requests submit`, `qm requests vote <id>`, `qm requests report <id>` |
| Operator | `qm ops node status`, `qm ops node health`, `qm ops capacity`, `qm ops trust verify`, `qm ops config validate` |

A few details that matter:

- `qm chat` takes the prompt from arguments or stdin (one-shot first), streams
  replies by default, and treats Ctrl-C as cancellation of the request. An
  interactive REPL can follow without introducing a saved history file.
  `--shared` requires the daemon to be in Shared mode and reports waiting
  position, project-server labels and no-route/capacity errors plainly.
  Local and Shared chat use the daemon's existing tokenizer, placeholder-swap
  and privacy paths; the CLI adds no second model path.
- `qm embed` reads text from arguments or stdin and prints the vector or a
  JSON object; it does not write vectors to disk unless redirected by the
  user.
- `qm share on` shows the resulting share, caps and warning, requires a TTY
  confirmation and sends the governor native-approval header. `qm share off`
  and lower-only updates work without approval. `qm donor` can be added as
  an alias or helper later if it makes headless donor setup clearer.
- Requests commands are metadata-only, use the daemon requests proxy and
  never send model weights or prompt/reply content.
- `qm ops` is for project/boost/premium node operators:
  - `qm ops node status` reads local daemon/governor status and reports
    service health, sandbox layers, share state and capacity in one place.
  - `qm ops node health` checks configured public services and local units.
  - `qm ops capacity` prints the tracker's aggregate capacity snapshot.
  - `qm ops trust verify` checks operator roots, role certificates,
    revocations, relay config and update/transparency keys installed on the
    node, using the existing `qm-sign` formats.
  - `qm ops config validate` validates local service/config files without
    changing them.
  - A multi-node fleet inventory is deferred until single-node operator
    commands are stable; it must not put host credentials or private server
    config in the public repo.

## API reuse and implementation

Start with an inventory mapping every command to an existing daemon or
tracker endpoint and a mock-daemon contract test. Most user commands already
have endpoints in [daemon README](../../daemon/README.md); missing pieces
should be small daemon additions, not CLI-only state.

Suggested shape:

- Build `daemon/cmd/qm` from the existing Go module, with a small client
  package and command tests against an HTTP test server.
- Reuse the daemon's API structs where they are already public and stable;
  keep CLI JSON output explicitly versioned rather than leaking internal
  structs.
- Add no new dependencies unless needed for terminal detection or argument
  parsing; standard-library flags or a small existing pattern is preferred.
- Package `qm` as a separate Linux x86_64 artifact alongside the daemon
  release so a headless donor/requester does not need the Tauri installer.
  Document `go install`/source builds for development.

## Phases

1. **Contract and read-only:** freeze command names, output schemas and exit
   codes; add `status`, `capacity`, `doctor`, `models`, `downloads`,
   `settings show`, `cache list`. Verify token discovery, redaction and
   daemon-unavailable errors.
   Built in `daemon/cmd/qm`; it is not in any release yet. See the
   [daemon README](../../daemon/README.md#terminal-commands-qm).
2. **Inference and requests:** `chat` Local and Shared streaming with
   waiting/queue events, `embed`, requests read/submit/vote/report. Add
   cancellation, streaming and no-persistence tests.
3. **Headless donor/share:** `share status/on/off`, cache/slice commands,
   interactive native-approval flow and refusal for non-TTY elevation.
   Exercise a headless donor through a real tracker/relay test fixture.
4. **Operator commands:** `qm ops` node status/health/capacity/trust/config
   validation, reading existing config with 0600 permissions and default
   read-only behavior. Add a runbook section and test against fixture
   configs without running inference on relay/seed hosts.

Each phase is independently useful and testable.

## Acceptance checks

- Fresh state: `qm status` reports Local mode; no Shared mode, seeding,
  tracker or sidecar traffic is enabled by a read-only command.
- Chat/embed: Local and Shared output matches the daemon API; Ctrl-C cancels;
  prompts/replies do not appear in files, logs or environment; `--json`
  streaming is valid line-delimited JSON.
- Approval: lower/disable commands work; `share on`/raise cap outside a TTY
  fails with exit `4` and changes nothing; interactive confirmation works
  through the governor native token; no flag or environment variable can
  bypass it.
- Discovery: missing/bad `daemon.json`, wrong permissions, unreachable
  daemon and malformed responses fail closed with clear errors and exit `3`
  or `2` as appropriate; tokens never print.
- Requests: submissions are metadata-only and rate-limit errors are shown
  plainly; no content upload.
- Operator: commands read only aggregate capacity and configured public
  health endpoints; no donor IDs or secrets are printed; `trust verify`
  rejects missing, expired, revoked or mismatched fixtures; no inference
  probe runs on a relay/tracker/seed-only host.

## Open decisions

- Final binary name (`qm` recommended) and whether the Linux installer
  bundles it or publishes it as a separate artifact.
- Exact interactive TTY confirmation wording and whether an unattended
  operator mode should ever allow consumer-style elevation (recommended:
  no; pre-provisioned operator envelope only).
- Which request-board writes ship in phase 2 versus follow-up.
- Multi-node fleet inventory/config format; defer until single-node `qm ops`
  is settled.
