#!/usr/bin/env python3
"""Embedding eval harness (Landing B, 05 post-v2 gate).

Measures cosine(Ours, Reference) for the same input using:
  - Ours:   `qm-onnx-llama-ref -dump-layers` NORM vector (post output_norm)
  - Llama:  `s9-eval-dump -match result_norm` or layer FINAL tap

Usage (after building both tools):
  python3 infra/embed/eval_embed.py \
    --model spikes/S2-https/work/qwen06.gguf \
    --tokens 9707,198,9,477 \
    --ours /tmp/qm-onnx-llama-ref --llama-dump /tmp/s9-eval-dump \
    --work /tmp/embed-eval

Writes <work>/e1-report.json and prints a summary table.

Note (S9, block 27 / FINAL): a "last-layer" divergence vs llama FINAL was
misdiagnosed from scale-dependent Q8_0 gemv error. llama.cpp quantizes
activations to Q8_0 before the weight dot; with that parity (default in
qm-onnx-llama-ref -q8-input) NORM~FINAL cos is 0.999997 and logprob max|d|
is ~0.05. Not a transformer bug; no untied output.weight (head is tied).
See spikes/S9-onnx-llama/README.md.
"""
from __future__ import annotations

import argparse
import json
import math
import os
import subprocess
import sys
from pathlib import Path


def log(msg: str) -> None:
    print(f"[embed-eval] {msg}", flush=True)


def load_vec_file(path: Path, key_prefix: str | None = None) -> list[float]:
    """Parse a 'NAME v0 v1 ...' line dump."""
    text = path.read_text()
    for line in text.splitlines():
        parts = line.split()
        if not parts:
            continue
        name = parts[0]
        if key_prefix is None or name == key_prefix or name.startswith(key_prefix):
            vals = []
            for x in parts[1:]:
                try:
                    vals.append(float(x))
                except ValueError:
                    pass
            if vals:
                return vals
    raise SystemExit(f"no vector matching {key_prefix!r} in {path}")


def cos(a: list[float], b: list[float]) -> float:
    n = min(len(a), len(b))
    a, b = a[:n], b[:n]
    dot = sum(x * y for x, y in zip(a, b))
    na = math.sqrt(sum(x * x for x in a))
    nb = math.sqrt(sum(x * x for x in b))
    if na == 0 or nb == 0:
        return 0.0
    return dot / (na * nb)


def run(cmd: list[str], **kw) -> subprocess.CompletedProcess:
    log("run: " + " ".join(cmd))
    if "stdout" in kw or "stderr" in kw:
        kw.setdefault("stderr", subprocess.PIPE)
        kw.pop("capture_output", None)
        return subprocess.run(cmd, text=True, **kw)
    return subprocess.run(cmd, text=True, capture_output=True, **kw)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--model", required=True)
    ap.add_argument("--tokens", default="9707,198,9,477,271", help="comma-separated token ids")
    ap.add_argument("--ours", default="/tmp/qm-onnx-llama-ref")
    ap.add_argument("--llama-dump", default="/tmp/s9-layer-dump", help="s9-layer-dump (prints FINAL)")
    ap.add_argument("--work", default="/tmp/embed-eval")
    ap.add_argument("--gate", type=float, default=0.999, help="min cosine (05 gate)")
    args = ap.parse_args()

    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)
    tokens = [int(t) for t in args.tokens.split(",") if t.strip()]

    rows = []
    for tok in tokens:
        ours_path = work / f"ours-{tok}.txt"
        llama_path = work / f"llama-{tok}.txt"
        p = run([args.ours, "-model", args.model, "-token", str(tok), "-dump-layers", str(ours_path)])
        if p.returncode != 0:
            log(p.stderr[-200:] if p.stderr else "ours failed")
            return 1
        with llama_path.open("w") as out_f:
            p = run([args.llama_dump, "-m", args.model, "-t", str(tok)],
                    stdout=out_f)
        if p.returncode != 0:
            log((p.stderr or "")[-300:])
            return 1
        ours_norm = load_vec_file(ours_path, "NORM")
        ref = load_vec_file(llama_path, "FINAL")
        ref_src = "FINAL"
        c = cos(ours_norm, ref)
        rows.append({
            "token": tok,
            "ref": ref_src,
            "cosine": c,
            "dim": len(ours_norm),
        })
        log(f"token {tok}: cos={c} ref={ref_src}")

    cosines = [r["cosine"] for r in rows if r["cosine"] is not None]
    mean = sum(cosines) / len(cosines) if cosines else 0.0
    mn = min(cosines) if cosines else 0.0
    report = {
        "test": "embedding eval E1",
        "model": args.model,
        "gate_cosine": args.gate,
        "n": len(rows),
        "mean_cosine": mean,
        "min_cosine": mn,
        "passed": bool(cosines) and mn >= args.gate,
        "rows": rows,
    }
    out = work / "e1-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log(f"report: {out}")
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
