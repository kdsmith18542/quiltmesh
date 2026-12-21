# Cross-host P5 measurement harness

`p5_crosshost.py` measures the 08 P5 (padding and fixed-cadence metadata)
properties across real hosts, with the same topology as
[P4](../p4/README.md): a requester daemon on the machine running the script,
a real donor daemon on a separate host, and a public relay between them.
Results: [spikes/results/P5.md](../../spikes/results/P5.md).

It reuses the P4 harness's helpers (`../p4/p4_crosshost.py`), so the
requirements are the same as P4's, apart from the relay host: P5 does not
log in to it.

## Run

```bash
(cd daemon && for c in qm-daemon qm-governor qm-sign; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/qm-p4-bin/$c ./cmd/$c; done)
python3 infra/p5/p5_crosshost.py \
  --donor-ssh <donor> \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --donor-llama <donor llama-server> --donor-model <donor model path> \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local Qwen3-0.6B-Q8_0.gguf> \
  --work /tmp/qm-p5-run
```

The script prints one JSON report with no addresses or host names and exits
non-zero if any check fails. The work dir keeps the per-burst sizes and
timings (`p5-bursts.json`, relative times only) and the raw packet header
lines (`donor-pkts.txt`, which do hold addresses: keep that file local).
`--analyse <work dir>` re-runs the analysis on a finished run without
touching any host. The donor's test state, units and captures are deleted at
the end (`--keep-donor` keeps them).

## What it does

1. Installs a one-session donor on the donor host as P4 does, and starts two
   captures there: headers only (`-s 96`) of all port-443 traffic, and the
   TLS ClientHello packets, whose server names tell relay connections from
   tracker connections when both share an address.
2. Runs four Shared conversations through the relay: prompts of 60, 140 and
   400 tokens with a 48-token output limit, and a 60-token prompt with an
   8-token limit. 60 and 140 tokens fall in the same 1024-byte wire bucket;
   400 falls in the 4096-byte bucket.
3. Groups each conversation's relay traffic into bursts (same direction,
   packets under 4 ms apart). Bursts under 1000 bytes are empty long-polls
   and their replies; larger ones carry a frame. Frames from the relay
   arrive in protocol order (offer, input, receipt); the donor's frames in
   between are its output.
4. Checks that the two same-bucket prompts give the same input size, the
   larger-bucket prompt a larger one, that output frames all have one size,
   that output frames leave on the 50 ms cadence of 09 §6, that each
   stream ends at a power-of-two frame count, and that the first output
   frame leaves under 0.3 s after the input for every conversation, within
   0.15 s of each other, so it does not track prompt or generation time.
