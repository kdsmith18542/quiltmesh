# Embedding eval and Shared embed harnesses

- `eval_embed.py` — cosine(Ours, Reference) for single-token and
  multi-token mean/cls/last/max pooling against llama.cpp. Results:
  [spikes/results/E1.md](../../spikes/results/E1.md).
- `embed_crosshost.py` — cross-host P-style capture for Shared embeddings
  (requester IP unlinkability, no content on the donor). Results:
  [spikes/results/EP1.md](../../spikes/results/EP1.md).
- `embed_spot_crosshost.py` — two-host alternate-donor re-embed spot check
  (cosine ≥ 0.999). Results: [spikes/results/EP2.md](../../spikes/results/EP2.md).

## Run (eval)

```bash
export LD_LIBRARY_PATH=spikes/S6-lockdown/work/bin-cpu
(cd daemon && go build -o /tmp/qm-onnx-llama-ref ./cmd/qm-onnx-llama-ref)
python3 infra/embed/eval_embed.py \
  --model spikes/S2-https/work/qwen06.gguf \
  --sentences --ours /tmp/qm-onnx-llama-ref --llama-dump /tmp/s9-layer-dump
```

## Run (cross-host)

Same requirements as [P4](../p4/README.md)/[P5](../p5/README.md): a donor
host reachable over SSH, the public relay and tracker, and local
`qm-daemon`/`qm-governor` builds. The donor must have the embedding GGUF at
the `--donor-model` path; the donor config is `mode: "embedding"` bound to
the signed `class=embedding` manifest.

```bash
(cd daemon && for c in qm-daemon qm-governor qm-sign; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/qm-p4-bin/$c ./cmd/$c; done)
python3 infra/embed/embed_crosshost.py \
  --donor-ssh <donor> --relay-ssh <relay-host> \
  --relay-log-units '<relay unit> <TLS proxy unit>' \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --donor-llama <donor llama-server> --donor-model <donor model path> \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local embedding GGUF> \
  --work /tmp/qm-embed-p-run
```

The script prints one JSON report with no addresses or host names and exits
non-zero if any check fails. Packet-header dumps in the work dir do hold
addresses: keep those local.

## Run (two-host spot check)

Both donor hosts need the embedding GGUF at `--donor-model` and a
`llama-server` at `--donor-llama`. Each host
runs one `mode: "embedding"` donor session; the requester's embed spot
runtime re-embeds on the other donor and records the cosine.

```bash
python3 infra/embed/embed_spot_crosshost.py \
  --donor-ssh <donor-a> --donor-ssh <donor-b> \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --donor-llama <donor llama-server> --donor-model <donor model path> \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local embedding GGUF> \
  --work /tmp/qm-embed-spot-run
```
