#!/usr/bin/env python3
"""Phase 3 kill-gate harness (05 Phase 3a/3b).

Maps the software-doable Phase 3 gates onto existing daemon tests and emits
one JSON report (no host names). Gates that need real donors, human testers
or day-30 retention report `ok: null` rather than a false pass.

Gates covered here:
  donor_privacy          — requester canary/IP unlinkability (P4 class)
  spot_audits            — injected wrong-model/garbage donors are caught
  queue_fairness         — per-identity rate limits and fair queueing
  private_no_fallback    — private network mode never silently falls back
  mode_boundary          — Local opens no Shared work; leaving Shared stops it
  canary_leak_donor      — scripted leaking donor is caught after the fact

Gates NOT automated (report ok:null):
  ≥20-donor regional throughput, trust-label usability, pipeline ≥4 donors,
  day-30 retention, Sybil cost, DeepSeek-class MoE stretch.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DAEMON = REPO / "daemon"

# (report name, 05 gate, go test selector)
SUITE = [
    {
        "name": "queue_fairness",
        "gate": "3a queue fairness and per-identity rate limits",
        "pkg": "./internal/sharednode",
        "run": "TestQueue",
    },
    {
        "name": "spot_audits",
        "gate": "3a/3b spot audits catch injected garbage/wrong-model",
        "pkg": "./internal/sharedrequester",
        "run": "TestRequestSharedSpot|TestRequestPipelineSharedStageHiddenSpot|TestRequestEmbedSharedAlternateDonorSpot",
    },
    {
        "name": "spot_audits_unit",
        "gate": "3a/3b spot runtime comparison and voiding",
        "pkg": "./internal/audit",
        "run": "TestSpot|TestCompareTopK|TestStageSpot|TestEmbedSpot",
    },
    {
        "name": "donor_privacy",
        "gate": "3a donor learns no IP / canary sweep",
        "pkg": "./internal/sharedrun",
        "run": "TestP4P5WholeModelEncryptedFlowReceiptAuditAndCanary",
    },
    {
        "name": "mode_boundary",
        "gate": "3a private/Local mode boundary",
        "pkg": "./internal/transfer",
        "run": "TestLocalModeBoundary|TestGovernorLeaseForegroundPreemptionAndModeBoundary",
    },
    {
        "name": "canary_leak_donor",
        "gate": "3a canary audits catch a leaking donor",
        "pkg": "./cmd/qm-daemon",
        "run": "TestPrivacy|Test.*Canary|TestShared.*Canary",
    },
]

UNAUTOMATED = [
    "3a first-token/sustained rate with ≥20 donors in one region (real donors + region)",
    "3a trust label usability ≥4 of 5 non-technical users (human testers)",
    "3b pipeline throughput across ≥4 home donors (real donors)",
    "3b node killed mid-generation resumes <10s (cross-host churn run)",
    "3b donor retention ≥20% at day 30 (longitudinal)",
    "3b Sybil cost > extractable value (economic analysis + live farms)",
    "3b DeepSeek-class MoE warm pipeline (stretch, real model)",
    # Embedding spot/capture evidence lives in EP1/EP2 (cross-host); the
    # comparison path itself is in spot_audits_unit above.
    "post-v2 cross-host garbage-injection embed donor (patched binary run)",
]


def log(msg: str) -> None:
    print(f"[p3] {msg}", flush=True)


def run_suite(item: dict) -> dict:
    cmd = ["go", "test", "-count=1", "-timeout", "180s", item["pkg"], "-run", item["run"]]
    log("run: " + " ".join(cmd))
    try:
        proc = subprocess.run(cmd, cwd=DAEMON, text=True, capture_output=True, timeout=240)
    except subprocess.TimeoutExpired:
        return {**item, "ok": False, "detail": "timeout"}
    out = (proc.stdout or "") + (proc.stderr or "")
    passed = proc.returncode == 0
    # pull "ok  github.com/..." or FAIL lines for detail
    detail = ""
    for line in out.splitlines():
        if line.startswith("ok ") or line.startswith("FAIL") or line.startswith("--- FAIL"):
            detail = line.strip()
            break
    if not detail:
        detail = out.strip().splitlines()[-1] if out.strip() else f"rc={proc.returncode}"
    return {**item, "ok": passed, "detail": detail, "rc": proc.returncode}


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", default="/tmp/p3-gates")
    ap.add_argument("--only", help="regex on gate name")
    args = ap.parse_args()
    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)

    checks = []
    for item in SUITE:
        if args.only and not re.search(args.only, item["name"]):
            continue
        checks.append(run_suite(item))

    for g in UNAUTOMATED:
        checks.append({
            "name": g.split()[0] + "_unautomated",
            "gate": g,
            "ok": None,
            "detail": "needs real-world measurement; not claimed as passed",
        })

    report = {
        "test": "05 Phase 3 kill gates",
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "checks": checks,
        "passed": all(c.get("ok") is True for c in checks if c.get("ok") is not None),
    }
    out = work / "p3-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log("report: " + str(out))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
