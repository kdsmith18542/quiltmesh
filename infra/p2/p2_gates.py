#!/usr/bin/env python3
"""Phase 2 kill-gate harness (05 Phase 2 / 03 Kill gate).

Maps the software-doable Phase 2 red-team and governor gates onto existing
daemon tests and emits one JSON report. Hardware (foreground degradation,
VRAM-pressure events on three real machines) and the 5-user usability test
report `ok: null`.

Red-team layers covered here (03 Kill gate):
  executor_caps     — governor leases, duty queue, VRAM kill, fail-closed
  daemon_sandbox    — cannot raise caps (UI lower-only vs native raise)
  malicious_model   — hostile GGUF headers rejected
  web_page          — llama-server over a private socket, Host/Origin checks
  mode_boundary     — Local opens no Shared work; switching stops leases
  shared_caps       — bursts/preemption/eviction stay in declared bounds
"""
from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DAEMON = REPO / "daemon"

SUITE = [
    {
        "name": "executor_caps",
        "gate": "03 executor compromised: caps hold, fail-closed leases",
        "pkg": "./internal/governor",
        "run": "TestLeaseManager|TestGovernor|TestResourceMonitor|TestNetworkGate|TestEnvelope",
    },
    {
        "name": "daemon_sandbox",
        "gate": "03 daemon/GUI cannot raise caps (lower-only UI)",
        "pkg": "./internal/governor",
        "run": "TestApplyUIUpdateLowerOnly|TestApplyNativeUpdate",
    },
    {
        "name": "malicious_model",
        "gate": "03 malicious signed model: fuzzed GGUF rejected",
        "pkg": "./internal/gguf",
        "run": "TestHostile|TestValidate",
    },
    {
        "name": "web_page",
        "gate": "03 web page cannot reach llama-server/daemon API",
        "pkg": "./internal/infer",
        "run": "TestChatStreamsOverPrivateSocket|TestChat",
    },
    {
        "name": "mode_boundary",
        "gate": "03 mode boundary: Local has no Shared listener/announce",
        "pkg": "./cmd/qm-daemon",
        "run": "TestLocalModeBoundary|TestSharedModeIsExplicit",
    },
    {
        "name": "shared_caps",
        "gate": "03 Shared mode caps: bursts, preemption, eviction",
        "pkg": "./internal/governor",
        "run": "TestGovernorDutyQueue|TestGovernorGuardsResourceTogglesAndPreemption|TestGovernorAdmission",
    },
]

UNAUTOMATED = [
    "foreground degradation <5% and zero VRAM-pressure on mid-range Windows gaming PC",
    "foreground degradation <5% and zero VRAM-pressure on budget Windows laptop",
    "foreground degradation <5% and zero VRAM-pressure on a MacBook",
    "plain-language usability ≥4 of 5 explain Local vs Shared mode",
]


def log(msg: str) -> None:
    print(f"[p2] {msg}", flush=True)


def run_suite(item: dict) -> dict:
    cmd = ["go", "test", "-count=1", "-timeout", "180s", item["pkg"], "-run", item["run"]]
    log("run: " + " ".join(cmd))
    try:
        proc = subprocess.run(cmd, cwd=DAEMON, text=True, capture_output=True, timeout=240)
    except subprocess.TimeoutExpired:
        return {**item, "ok": False, "detail": "timeout"}
    out = (proc.stdout or "") + (proc.stderr or "")
    detail = ""
    for line in out.splitlines():
        if line.startswith("ok ") or line.startswith("FAIL") or line.startswith("--- FAIL"):
            detail = line.strip()
            break
    if not detail:
        detail = out.strip().splitlines()[-1] if out.strip() else f"rc={proc.returncode}"
    return {**item, "ok": proc.returncode == 0, "detail": detail, "rc": proc.returncode}


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", default="/tmp/p2-gates")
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
            "name": re.sub(r"\W+", "_", g.lower())[:40],
            "gate": g,
            "ok": None,
            "detail": "needs real hardware or human testers; not claimed as passed",
        })

    report = {
        "test": "05 Phase 2 kill gates / 03 red-team",
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "checks": checks,
        "passed": all(c.get("ok") is True for c in checks if c.get("ok") is not None),
    }
    out = work / "p2-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log("report: " + str(out))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
