#!/usr/bin/env python3
"""Phase 1 kill-gate harness (05 Phase 1).

Compiler/progressive-acquisition *behaviour* is automated. The measurement
gates (TPOT within 20% on 3 home machines, eval-suite quant quality,
draft-first ≤30% of full download) need real hardware and the SPEC §12
eval suite; they report `ok: null`.
"""
from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DAEMON = REPO / "daemon"

SUITE = [
    {
        "name": "compiler_selection",
        "gate": "compiler picks a fitting quant/draft and emits plans",
        "pkg": "./internal/compiler",
        "run": "TestCompile",
    },
    {
        "name": "compiler_quality_guard",
        "gate": "compiler rejects quality loss above the hard ceiling",
        "pkg": "./internal/compiler",
        "run": "TestCompileRejectsNoFitBadContextAndQualityLoss|TestSummaryIsMetadataOnly",
    },
    {
        "name": "model_requests",
        "gate": "Model requests page: submit/vote advisory, no arbitrary uploads",
        "pkg": "./internal/requests",
        "run": "Test",
    },
]

UNAUTOMATED = [
    "TPOT within 20% on 3 heterogeneous home machines (incl. budget laptop)",
    "quant quality ≤3pp below full-precision on SPEC §12 eval suite (≤10% hard ceiling)",
    "draft-first time-to-first-useful-token ≤30% of full download",
    "progressive acquisition completes to fully local without user action",
    "adapter-style fine-tune update ≤25% of full size with base present",
]


def log(msg: str) -> None:
    print(f"[p1] {msg}", flush=True)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", default="/tmp/p1-gates")
    args = ap.parse_args()
    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)
    checks = []
    for item in SUITE:
        cmd = ["go", "test", "-count=1", "-timeout", "180s", item["pkg"], "-run", item["run"]]
        log("run: " + " ".join(cmd))
        proc = subprocess.run(cmd, cwd=DAEMON, text=True, capture_output=True, timeout=240)
        out = (proc.stdout or "") + (proc.stderr or "")
        detail = next((ln.strip() for ln in out.splitlines()
                       if ln.startswith("ok ") or ln.startswith("FAIL")), f"rc={proc.returncode}")
        checks.append({**item, "ok": proc.returncode == 0, "detail": detail})
    for g in UNAUTOMATED:
        checks.append({"name": g[:40], "gate": g, "ok": None,
                       "detail": "needs real hardware/eval suite; not claimed as passed"})
    report = {
        "test": "05 Phase 1 kill gates",
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "checks": checks,
        "passed": all(c.get("ok") is True for c in checks if c.get("ok") is not None),
    }
    out = work / "p1-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log("report: " + str(out))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
