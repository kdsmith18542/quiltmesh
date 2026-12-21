# EP2 — Two-host Shared-embed alternate-donor spot check

Date: 21 Dec 2026. Spec: [09 §5.3.1](../../09-shared-inference-routing.md),
[05 Phase 3](../../05-roadmap-kill-gates.md) spot-audit family. Harness:
[infra/embed/embed_spot_crosshost.py](../../infra/embed/embed_spot_crosshost.py).

**Result: pass (5/5 checks).** Two real embed donors on two different
hosts (`qm-daemon` + `qm-governor` + `llama-server --embedding` serving the
same signed `class=embedding` model) announced via the relay/tracker. The
requester completed one Shared embed (dim 768, 0.92 s) and the embed spot
runtime re-embedded the same input on the other donor: **cosine 1.0**
(≥ 0.999 gate).

| Check | Result |
|---|---|
| `two_donor_routes_announced` | pass |
| `shared_embed_completed` | pass — 768-dim vector, 0.92 s |
| `alternate_donor_spot_recorded` | pass |
| `alternate_donor_spot_passed` | pass — cosine 1.0 |
| `spot_used_other_donor` | pass — replay used the other donor |

Spot result (metadata only, never the vector): `newDonor: true`
(first lease from each donor is always sampled), `attempts: 1`,
`durationMs: 595`, `outcome: passed`.

## Garbage / wrong-model donors

The 05 gate "spot audits catch 100% of injected wrong-model or garbage
donors within 20 requests" is locked by unit tests in
`daemon/internal/audit/embedspot_test.go`:

- `TestEmbedSpotCatchesGarbageDonorWithinNewDonorWindow` — a brand-new
  donor's leases are all sampled (`NewDonorLeases` covers the first 20);
  a garbage vector fails the cosine gate on the first sampled lease.
- `TestEmbedSpotCatchesWrongModelDim` — a vector whose dim does not match
  the signed `output_dim` fails closed with `dim_mismatch`.

A cross-host garbage-injection run (patched donor binary) is still open;
the sampling policy and comparison path are the same code the two-host
run exercised.

## What this closes

EP1's "second independent embed donor host" limit: two hosts, one shared
embed, alternate-donor re-embed cosine 1.0. The donor-readable warning,
sealed `output_dim` frames, metadata-only receipts and requester IP
unlinkability were already evidenced in [EP1](EP1.md).

## How to run

```bash
python3 infra/embed/embed_spot_crosshost.py \
  --donor-ssh <donor-a> --donor-ssh <donor-b> \
  --relay-url https://relay1.quiltmesh.com --tracker-url https://tracker.quiltmesh.com \
  --bin-dir /tmp/qm-p4-bin --llama <local llama-server> --model <local embedding GGUF> \
  --work /tmp/qm-embed-spot-run
```

Both donor hosts need the embedding GGUF at `--donor-model` and a
`llama-server` at the donor path. The script prints one JSON report with
no addresses or host names and exits non-zero if any check fails.
