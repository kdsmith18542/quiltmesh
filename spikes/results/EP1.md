# EP1 — Shared embeddings cross-host P-style capture

Date: 20 Dec 2026. Spec: [08 P4](../../08-privacy-and-data-protection.md),
[09 §5.3.1](../../09-shared-inference-routing.md). Harness:
[infra/embed/embed_crosshost.py](../../infra/embed/embed_crosshost.py).

**Result: pass (6/6 checks).** A Shared embedding request carrying a unique
canary text completed through the public relay (dim 768, 0.77 s) while the
donor never saw the requester's IP and no canary text, token sequence or
vector landed on the donor or in relay logs.

| Check | Result |
|---|---|
| `donor_route_announced_via_relay` | pass |
| `shared_embed_completed` | pass — 768-dim vector, 0.77 s |
| `donor_never_sees_requester_ip` | pass — 0 non-SSH packets from the requester |
| `donor_traffic_via_relay_host` | pass — 95 packets to the relay host :443 |
| `no_content_on_donor` | pass — 0 files / journal lines with canary or node id |
| `no_content_or_requester_ip_in_relay_logs` | pass |

Capture (header-only, donor host): 187 packets, 45 SSH management from the
requester operator session, 0 other requester packets, 95 to the relay.

## Topology

Same roles as [P4](P4.md)/[P5](P5.md): requester daemon on a workstation,
relay and production tracker on the project server, and a real embed donor
(`qm-daemon` + `qm-governor` + `llama-server --embedding` serving
`nomic-embed-text-v1.5 Q4_K_M`) on a separate host. The donor config is
`mode: "embedding"` bound to the signed `class=embedding` manifest
(pooling mean, output_dim 768, max_seq_len 512).

## What the donor actually ran

One admitted forward: detokenize the input tokens, llama-server
`/embeddings`, signed mean pooling, L2 normalize (the signed manifest bit),
sealed `output_dim` frame back over the relay. Executor errors stay
content-free metadata.

## Fixes this run forced

1. **llama-server needs `--embedding`** or `/embeddings` returns 501. The
   infer manager now starts the executor with `--embedding` on the embed
   path (and restarts a cached slot if the flag would change).
2. **llama.cpp embeddings response shapes vary** (top-level array rows,
   `embedding`/`embeddings` object, OpenAI `data[].embedding`). The parser
   accepts all three; see `infer.parseEmbedResponse`.

## Honest limits

1. Canary text and its token ids were never seen on the donor, but the donor
   necessarily computes the embedding and could read the input it tokenizes
   back out of its own memory — same limit as Shared chat (08 P4).
2. Vector values were not searched for in the donor capture (they are not
   on the wire in plaintext; the frame is sealed). Journal/file sweeps cover
   canary text, token ids and the requester node id only.
3. One donor, one embed session, one canary. Alternate-donor re-embed spot
   checks (`audit.EmbedSpotRuntime`, cosine ≥ 0.999) cover donor consistency
   in-process and over the relay; a second independent embed donor host is
   still open.
4. Residual leakage (frame counts, durations) is the same P5 family as chat;
   this run did not re-measure padding buckets for the single-sealed-vector
   embed frame.

## How to run

```bash
(cd daemon && for c in qm-daemon qm-governor; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/qm-p4-bin/$c ./cmd/$c; done)
# donor host needs the embedding GGUF at the --donor-model path
python3 infra/embed/embed_crosshost.py \
  --donor-ssh <donor> --relay-ssh <relay-host> \
  --relay-log-units '<relay unit> <TLS proxy unit>' \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local embedding GGUF> \
  --work /tmp/qm-embed-p-run
```

The script prints one JSON report with no addresses or host names and exits
non-zero if any check fails.
