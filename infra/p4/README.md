# Cross-host P4 acceptance harness

`p4_crosshost.py` runs the 08 P4 (Shared unlinkability transport) acceptance
test across real hosts: a requester daemon on the machine running the script,
a real donor daemon on a separate host, and a public relay between them.
Results: [spikes/results/P4.md](../../spikes/results/P4.md).

## Requirements

- **Requester (local):** Python 3 (stdlib only), `openssl`, `ssh`/`scp`,
  linux/amd64 `qm-daemon` and `qm-governor` builds, and a local
  `llama-server` plus the Qwen3 0.6B Q8_0 GGUF. The local copy is used only to
  tokenize the canary and decode the reply.
- **Donor host:** SSH with passwordless `sudo`, `tcpdump`, systemd, a
  no-login `quiltmesh` user, `llama-server` (pinned b13465) and the same
  GGUF, passed as `--donor-llama` and `--donor-model`.
- **Relay host:** SSH with `sudo` (journal sweep) and the tracker reachable
  from it for the fail-closed step (`--relay-host-tracker`).

## Run

Whole-model Shared routes are maintainer-only (06 #45), so the harness
runs the donor as a maintainer: it creates a throwaway lab root with
`qm-sign` (hence the third binary), gives the donor a fresh node key and a
boost role certificate, runs it on the maintainer profile (25% CPU, GPU
off), and pins the lab root on the local requester. The lab root never
leaves the work directory and is not a production key.

```bash
(cd daemon && for c in qm-daemon qm-governor qm-sign; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/qm-p4-bin/$c ./cmd/$c; done)
python3 infra/p4/p4_crosshost.py \
  --donor-ssh <donor> --relay-ssh <relay-host> \
  --relay-log-units '<relay unit> <TLS proxy unit>' \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --relay-host-tracker <tracker address as seen from the relay host> \
  --donor-llama <donor llama-server> --donor-model <donor GGUF path> \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local Qwen3-0.6B-Q8_0.gguf>
```

The script prints one JSON report with no addresses or host names and exits
non-zero if any check fails. It deletes the donor's test state, units and
capture when it finishes (`--keep-donor` keeps them for debugging).

The donor runs with the product defaults (250 ms CPU burst, 2 s governor
lease) and a 256-token reply budget, and the prompt has no `/no_think`.
`--workarounds` restores the first run's settings (10 s burst, 60 s lease,
`/no_think`, 64 tokens), which were needed before the executor fixes listed
in the results' Findings.

## What it does

1. Installs the daemon and governor on the donor under `systemd-run` units
   as the `quiltmesh` user, with an operator envelope and a one-session
   donor config for a fresh relay ticket, and starts a header-only
   (`-s 96`) packet capture.
2. Waits for the donor's signed route on the tracker, starts the local
   requester, enables Shared mode through the native-approval API, and runs
   two Shared chats carrying a random canary.
3. Restarts the requester with `SSL_CERT_FILE`/`SSL_CERT_DIR` pointing at a
   throwaway CA, so the relay's TLS cannot verify, and the tracker reached
   through an SSH tunnel to the relay host. The request must fail closed.
4. Checks that the capture has no packet from the requester's address
   except the operator's SSH session; searches donor state, temp dirs,
   journals and the capture for the canary text, its token sequence, the
   reply and the requester's node id; and searches the relay and TLS-front
   journals for the same strings and the requester's address.
