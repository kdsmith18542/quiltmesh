#!/usr/bin/env python3
"""Compare per-layer hidden dumps from llama.cpp and our Go forward.

Note (block 27 / FINAL): the last-layer gap is Q8_0 gemv scale error, not a
transformer bug. Activations are quantized to Q8_0 in llama's mul_mat;
with -q8-input, NORM~FINAL cos is ~0.999997. No untied output.weight.

Usage:
  python3 compare-layers.py /tmp/s9-layers.txt /tmp/s9-ours-layers.txt
"""
import math
import sys


def load(path):
    d = {}
    for line in open(path):
        p = line.split()
        d[p[0]] = [float(x) for x in p[1:]]
    return d


def cos(a, b):
    dot = sum(x * y for x, y in zip(a, b))
    na = math.sqrt(sum(x * x for x in a))
    nb = math.sqrt(sum(y * y for y in b))
    return dot / (na * nb) if na and nb else 0.0


def main(llama_path, ours_path):
    llama = load(llama_path)
    ours = load(ours_path)
    print(f"{'layer':6} {'cos':>12} {'max|d|':>12} {'mean|d|':>12}")
    names = [n for n in ours if n.startswith("L")]
    names.sort(key=lambda s: int(s[1:]))
    worst = 1.0
    for name in names:
        if name not in llama:
            # our L28 is post-block; llama uses FINAL for a different tap
            continue
        a, b = ours[name], llama[name]
        c = cos(a, b)
        md = max(abs(x - y) for x, y in zip(a, b))
        me = sum(abs(x - y) for x, y in zip(a, b)) / len(a)
        worst = min(worst, c)
        print(f"{name:6} {c:12.6f} {md:12.6f} {me:12.6f}")
    if "NORM" in ours and "FINAL" in llama:
        a, b = ours["NORM"], llama["FINAL"]
        c = cos(a, b)
        md = max(abs(x - y) for x, y in zip(a, b))
        me = sum(abs(x - y) for x, y in zip(a, b)) / len(a)
        print(f"{'NORM~':6} {c:12.6f} {md:12.6f} {me:12.6f}  (vs llama FINAL; different tap)")
    print(f"\nmin cosine over aligned layer inputs: {worst:.6f}")
    return 0 if worst > 0.99 else 1


if __name__ == "__main__":
    if len(sys.argv) != 3:
        print(__doc__)
        sys.exit(2)
    sys.exit(main(sys.argv[1], sys.argv[2]))
