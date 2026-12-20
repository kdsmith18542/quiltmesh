#!/usr/bin/env python3
"""Embedding eval harness (Landing B, 05 post-v2 gate + multi-token pooling).

Measures cosine(Ours, Reference) for the same input using:
  - Ours:   `qm-onnx-llama-ref` NORM / NORM@i (post output_norm)
  - Llama:  `s9-layer-dump` FINAL / FINAL@i (pooling none, per-token)

Modes
-----
Single-token (legacy E1):
  python3 infra/embed/eval_embed.py --model ... --each-token --tokens 9707,198,9

Multi-token sequence + pooling (mean/cls/last/max):
  python3 infra/embed/eval_embed.py --model ... --seq 9707,198,9
  python3 infra/embed/eval_embed.py --model ... --sentences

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
import subprocess
import sys
from pathlib import Path

# Fixed multi-token sentence token-id sets for the SPEC §10.4 gate.
# 3–12 tokens each; ids are Qwen3 BPE (qwen06.gguf).
FIXED_SENTENCES: list[tuple[str, list[int]]] = [
    ("short-hello-nl-bang", [9707, 198, 9]),
    ("hello-how-are-you?", [9707, 477, 271, 374, 348, 30]),
    (
        "longer-mix",
        [9707, 198, 9, 477, 271, 374, 348, 30, 389, 315, 264, 13],
    ),
]

POOLINGS = ("mean", "cls", "last", "max")


def log(msg: str) -> None:
    print(f"[embed-eval] {msg}", flush=True)


def parse_named_vecs(path: Path, key_prefix: str) -> list[tuple[str, list[float]]]:
    """Parse 'NAME v0 v1 ...' lines; return (name, vec) for key_prefix matches.

    Accepts bare NAME (single-token dumps) and NAME@i (multi-token dumps),
    ordered by @index when present, else file order.
    """
    found: list[tuple[str, list[float]]] = []
    text = path.read_text()
    for line in text.splitlines():
        parts = line.split()
        if not parts:
            continue
        name = parts[0]
        if not (name == key_prefix or name.startswith(key_prefix)):
            continue
        # skip e.g. NORM_foo when we want NORM@ / NORM only — accept both
        rest = name[len(key_prefix) :]
        if rest and not rest.startswith("@"):
            continue
        vals = []
        for x in parts[1:]:
            try:
                vals.append(float(x))
            except ValueError:
                pass
        if vals:
            found.append((name, vals))
    if not found:
        raise SystemExit(f"no vector matching {key_prefix!r} in {path}")

    def sort_key(item: tuple[str, list[float]]) -> tuple[int, str]:
        name = item[0]
        if "@" in name:
            try:
                return (0, f"{int(name.split('@', 1)[1]):08d}")
            except ValueError:
                return (1, name)
        return (0, "00000000")

    found.sort(key=sort_key)
    return found


def load_vec_file(path: Path, key_prefix: str | None = None) -> list[float]:
    """Parse a single 'NAME v0 v1 ...' line dump (legacy helper)."""
    if key_prefix is None:
        raise SystemExit("key_prefix required")
    pairs = parse_named_vecs(path, key_prefix)
    return pairs[0][1]


def cos(a: list[float], b: list[float]) -> float:
    n = min(len(a), len(b))
    a, b = a[:n], b[:n]
    dot = sum(x * y for x, y in zip(a, b))
    na = math.sqrt(sum(x * x for x in a))
    nb = math.sqrt(sum(x * x for x in b))
    if na == 0 or nb == 0:
        return 0.0
    return dot / (na * nb)


def pool(vectors: list[list[float]], policy: str) -> list[float]:
    """Pool per-token vectors with mean | cls | last | max.

    cls: vector of token index 0 (BPE models have no trained CLS head;
    first-token is the conventional stand-in and is labeled honestly).
    """
    if not vectors:
        raise ValueError("empty vector list")
    dim = len(vectors[0])
    if policy == "mean":
        out = [0.0] * dim
        for v in vectors:
            for i, x in enumerate(v):
                out[i] += x
        inv = 1.0 / len(vectors)
        return [x * inv for x in out]
    if policy == "cls":
        return list(vectors[0])
    if policy == "last":
        return list(vectors[-1])
    if policy == "max":
        out = list(vectors[0])
        for v in vectors[1:]:
            for i, x in enumerate(v):
                if x > out[i]:
                    out[i] = x
        return out
    raise ValueError(f"unknown pooling {policy!r}")


def run(cmd: list[str], **kw) -> subprocess.CompletedProcess:
    log("run: " + " ".join(cmd))
    if "stdout" in kw or "stderr" in kw:
        kw.setdefault("stderr", subprocess.PIPE)
        kw.pop("capture_output", None)
        return subprocess.run(cmd, text=True, **kw)
    return subprocess.run(cmd, text=True, capture_output=True, **kw)


def eval_sequence(
    tokens: list[int],
    label: str,
    model: str,
    ours_bin: str,
    llama_bin: str,
    work: Path,
) -> list[dict]:
    """Run both dumps for one token sequence; return per-pooling rows."""
    seq_tag = label.replace("/", "_")
    ours_path = work / f"ours-seq-{seq_tag}.txt"
    llama_path = work / f"llama-seq-{seq_tag}.txt"
    seq_csv = ",".join(str(t) for t in tokens)

    p = run(
        [
            ours_bin,
            "-model",
            model,
            "-tokens",
            seq_csv,
            "-dump-layers",
            str(ours_path),
        ]
    )
    if p.returncode != 0:
        log((p.stderr or "")[-300:])
        raise SystemExit(f"ours dump failed for {label}")

    with llama_path.open("w") as out_f:
        p = run([llama_bin, "-m", model, "-t", seq_csv], stdout=out_f)
    if p.returncode != 0:
        log((p.stderr or "")[-300:])
        raise SystemExit(f"llama dump failed for {label}")

    ours_vecs = [v for _, v in parse_named_vecs(ours_path, "NORM")]
    ref_vecs = [v for _, v in parse_named_vecs(llama_path, "FINAL")]
    if len(ours_vecs) != len(tokens):
        log(f"warn: ours dumped {len(ours_vecs)} vecs for {len(tokens)} tokens")
    if len(ref_vecs) != len(tokens):
        log(f"warn: llama dumped {len(ref_vecs)} vecs for {len(tokens)} tokens")
    n = min(len(ours_vecs), len(ref_vecs), len(tokens))

    rows = []
    for policy in POOLINGS:
        op = pool(ours_vecs[:n], policy)
        rp = pool(ref_vecs[:n], policy)
        c = cos(op, rp)
        rows.append(
            {
                "mode": "seq",
                "label": label,
                "tokens": tokens[:n],
                "n_tokens": n,
                "pooling": policy,
                "ref": "FINAL",
                "cosine": c,
                "dim": len(op),
            }
        )
        log(f"{label} pooling={policy}: cos={c:.8f}")
    return rows


def eval_each_token(
    tokens: list[int],
    model: str,
    ours_bin: str,
    llama_bin: str,
    work: Path,
) -> list[dict]:
    """Legacy E1 mode: each token is an independent single-token forward."""
    rows = []
    for tok in tokens:
        ours_path = work / f"ours-{tok}.txt"
        llama_path = work / f"llama-{tok}.txt"
        p = run(
            [
                ours_bin,
                "-model",
                model,
                "-token",
                str(tok),
                "-dump-layers",
                str(ours_path),
            ]
        )
        if p.returncode != 0:
            log((p.stderr or "")[-200:] if p.stderr else "ours failed")
            raise SystemExit("ours failed")
        with llama_path.open("w") as out_f:
            p = run([llama_bin, "-m", model, "-t", str(tok)], stdout=out_f)
        if p.returncode != 0:
            log((p.stderr or "")[-300:])
            raise SystemExit("llama failed")
        ours_norm = load_vec_file(ours_path, "NORM")
        ref = load_vec_file(llama_path, "FINAL")
        c = cos(ours_norm, ref)
        rows.append(
            {
                "mode": "each-token",
                "label": f"tok-{tok}",
                "tokens": [tok],
                "n_tokens": 1,
                "pooling": "none",
                "ref": "FINAL",
                "cosine": c,
                "dim": len(ours_norm),
            }
        )
        log(f"token {tok}: cos={c}")
    return rows


def main() -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument("--model", required=True)
    ap.add_argument(
        "--tokens",
        default="9707,198,9,477,271",
        help="comma-separated token ids (with --each-token: each is a single-token test)",
    )
    ap.add_argument(
        "--seq",
        action="append",
        default=[],
        help="comma-separated multi-token sequence (repeatable); e.g. --seq 9707,198,9",
    )
    ap.add_argument(
        "--sentences",
        action="store_true",
        help="run the built-in fixed multi-token sentence set",
    )
    ap.add_argument(
        "--each-token",
        action="store_true",
        help="legacy E1: evaluate each --tokens id as an independent single-token forward",
    )
    ap.add_argument("--ours", default="/tmp/qm-onnx-llama-ref")
    ap.add_argument(
        "--llama-dump", default="/tmp/s9-layer-dump", help="s9-layer-dump (prints FINAL)"
    )
    ap.add_argument("--work", default="/tmp/embed-eval")
    ap.add_argument("--gate", type=float, default=0.999, help="min cosine (05 gate)")
    args = ap.parse_args()

    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)

    rows: list[dict] = []
    if args.each_token:
        tokens = [int(t) for t in args.tokens.split(",") if t.strip()]
        rows.extend(
            eval_each_token(tokens, args.model, args.ours, args.llama_dump, work)
        )

    sequences: list[tuple[str, list[int]]] = []
    for s in args.seq:
        toks = [int(t) for t in s.split(",") if t.strip()]
        if toks:
            sequences.append((f"seq-{len(toks)}t-{toks[0]}", toks))
    if args.sentences:
        sequences.extend(FIXED_SENTENCES)
    if not sequences and not args.each_token:
        # Default: treat --tokens as one sequence so multi-token works out of the box.
        toks = [int(t) for t in args.tokens.split(",") if t.strip()]
        if toks:
            sequences.append(("tokens", toks))

    for label, toks in sequences:
        rows.extend(
            eval_sequence(toks, label, args.model, args.ours, args.llama_dump, work)
        )

    # Aggregate: gate is on multi-token pooled rows (and single-token rows).
    gate_rows = [r for r in rows if r["pooling"] in POOLINGS or r["pooling"] == "none"]
    cosines = [r["cosine"] for r in gate_rows if r["cosine"] is not None]
    mean = sum(cosines) / len(cosines) if cosines else 0.0
    mn = min(cosines) if cosines else 0.0

    # Per-pooling aggregate (SPEC §10.4 style).
    by_pool: dict[str, dict] = {}
    for pol in POOLINGS:
        cs = [r["cosine"] for r in rows if r["pooling"] == pol]
        if not cs:
            continue
        by_pool[pol] = {
            "n": len(cs),
            "mean_cosine": sum(cs) / len(cs),
            "min_cosine": min(cs),
            "passed": min(cs) >= args.gate,
        }

    report = {
        "test": "embedding eval E1+E2 multi-token pooling",
        "model": args.model,
        "gate_cosine": args.gate,
        "n": len(rows),
        "mean_cosine": mean,
        "min_cosine": mn,
        "passed": bool(cosines) and mn >= args.gate,
        "by_pooling": by_pool,
        "rows": rows,
    }
    out = work / "e1-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))

    # Human summary table.
    print()
    print(f"{'label':<22} {'pool':<6} {'cosine':>12}  gate")
    for r in rows:
        ok = "PASS" if r["cosine"] >= args.gate else "FAIL"
        print(f"{r['label']:<22} {r['pooling']:<6} {r['cosine']:>12.8f}  {ok}")
    print()
    for pol, agg in by_pool.items():
        print(
            f"pooling {pol:<5}  mean={agg['mean_cosine']:.8f}  "
            f"min={agg['min_cosine']:.8f}  "
            f"{'PASS' if agg['passed'] else 'FAIL'}"
        )
    print(
        f"aggregate  mean={mean:.8f}  min={mn:.8f}  "
        f"{'PASS' if report['passed'] else 'FAIL'}  (gate={args.gate})"
    )
    log(f"report: {out}")
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
