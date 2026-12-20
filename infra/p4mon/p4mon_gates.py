#!/usr/bin/env python3
"""Phase 4 kill-gate harness (05 Phase 4 / 12 farming).

Automates the Sybil/farming *primitives* (blind tokens, portable issuer
caps/replay, ledger dedupe). The business gates (premium subscribers × price,
charter audit, live ad-boost farms) report `ok: null`.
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
        "name": "blind_tokens",
        "gate": "4 farming: blind-token issue/redeem caps + unlinkability",
        "pkg": "./internal/blindtoken",
        "run": "Test",
    },
    {
        "name": "portable_issuer",
        "gate": "4 farming: portable issuer replay/daily-cap/diversity limits",
        "pkg": "./internal/reciprocity",
        "run": "TestPortableIssuer",
    },
    {
        "name": "ledger_farming",
        "gate": "4 farming: ledger credit decay, dedupe, voiding, peer caps",
        "pkg": "./internal/reciprocity",
        "run": "TestLedger|TestReceipt|TestReceiptBundle",
    },
]

UNAUTOMATED = [
    "premium subscribers × net price ≥ monthly relay+index+mirror+signing+update costs",
    "farming test: scripted ad-boost views and Sybil donor farms cannot extract premium",
    "Shared mode quality not degraded by premium (charter audit)",
    "free Shared mode passes its own gates with every boost node switched off",
]


def log(msg: str) -> None:
    print(f"[p4mon] {msg}", flush=True)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", default="/tmp/p4-gates")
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
                       "detail": "needs live business/abuse measurement; not claimed as passed"})
    report = {
        "test": "05 Phase 4 kill gates",
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "checks": checks,
        "passed": all(c.get("ok") is True for c in checks if c.get("ok") is not None),
    }
    out = work / "p4-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log("report: " + str(out))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
