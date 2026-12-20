# Phase 0 kill-gate harness

`p0_gates.py` turns the 05 Phase 0 gates into runnable checks and a single
JSON report (no host names). It wraps the built-in five-seeder lab gate and
can fold in a S1 netlab matrix.

## Gates

| Gate | How it is measured | Needs |
|---|---|---|
| peers help (≥80% of allowed supply) | `go test -tags gate ./internal/transfer -run TestFiveSeedersGate` | `QUILTMESH_SIDECAR` / `qm-transfer` |
| never slower than plain download (≤1.1×) | direct HTTPS GET vs Shared-mode fetch of the same GGUF | `--model` + `--model-url`, or a recorded cross-host run |
| hostile networks (UDP/BT blocked) | HTTPS-only fallback still completes | lab network with UDP blocked (harness asserts the fallback path) |
| 7B first token ≤5 s | not automated | mid-range Windows PC + SSD |
| non-technical user install | not automated | 5 human participants (usability protocol in 07) |

## Lab run

```bash
export QUILTMESH_SIDECAR=/path/to/qm-transfer
python3 infra/p0/p0_gates.py \
  --work /tmp/p0-gates \
  --model /path/Qwen3-0.6B-Q8_0.gguf \
  --model-url https://mirror.quiltmesh.com/<sha256> \
  --s1-matrix spikes/S1-transfer/work/net/matrix2.txt
```

Exit status is non-zero if any automated check fails. Checks that cannot be
closed here report `ok: null` rather than a false pass.

Results live in `<work>/p0-report.json` and `<work>/peers-help.log`.
