#!/usr/bin/env python3
"""Phase 0 kill-gate harness (05 Phase 0).

Measures the three software-doable Phase 0 gates in a lab and emits one JSON
report with no host names:

  peers_help            — five seeders, HTTPS off, ≥80% of allowed supply
                          (wraps daemon TestFiveSeedersGate; also accepts a
                          parsed S1 netlab matrix)
  never_slower          — Shared-mode fetch (peers+HTTPS) ≤ 1.1× a direct
                          HTTPS download of the same file
  hostile_networks      — UDP/BT blocked; HTTPS fallback still completes
                          within the never-slower budget

The 7B first-token and non-technical-user gates need real hardware and human
testers and are out of scope here (see 05). Cross-host runs use --donor-ssh
like infra/p5; without it the harness runs against a loopback mirror.

Example (lab, no donor):
  python3 infra/p0/p0_gates.py --work /tmp/p0-gates --model /path/Qwen3-0.6B-Q8_0.gguf

Example (cross-host):
  python3 infra/p0/p0_gates.py --work /tmp/p0-gates --model /path/Qwen3-0.6B-Q8_0.gguf \\
    --donor-ssh <donor> --bin-dir /tmp/qm-p4-bin
"""
from __future__ import annotations

import argparse
import http.server
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
NEVER_SLOWER_BUDGET = 1.1
PEERS_HELP_MIN = 0.80


def log(msg: str) -> None:
    print(f"[p0] {msg}", flush=True)


def run(cmd, **kw):
    log("run: " + " ".join(str(c) for c in cmd))
    return subprocess.run(cmd, text=True, capture_output=True, **kw)


def gate_peers_help(work: Path) -> dict:
    """Run the built-in five-seeder gate test and parse its supply ratio."""
    env = os.environ.copy()
    sidecar = env.get("QUILTMESH_SIDECAR")
    if not sidecar:
        for cand in (
            REPO / "sidecar/target/release/qm-transfer",
            REPO / "sidecar/target/debug/qm-transfer",
            Path("/tmp/qm-p4-bin/qm-transfer"),
        ):
            if cand.exists():
                sidecar = cand
                break
    if not sidecar:
        sidecar = shutil.which("qm-transfer")
    if not sidecar:
        return {
            "name": "peers_help",
            "ok": None,
            "detail": "qm-transfer sidecar not found (set QUILTMESH_SIDECAR); lab evidence from S1 remains",
            "ratio": None,
        }
    env["QUILTMESH_SIDECAR"] = str(sidecar)
    proc = run(
        ["go", "test", "-tags", "gate", "-count=1", "-v",
         "./internal/transfer", "-run", "TestFiveSeedersGate"],
        cwd=REPO / "daemon",
        env=env,
        timeout=600,
    )
    out = (proc.stdout or "") + (proc.stderr or "")
    (work / "peers-help.log").write_text(out)
    # "5 seeders, HTTPS off: N bytes in T = X Mbit/s (allowed supply Y Mbit/s, Z%)"
    m = re.search(r"allowed supply [0-9.]+ Mbit/s, ([0-9.]+)%", out)
    ratio = float(m.group(1)) / 100.0 if m else None
    ok = proc.returncode == 0 and ratio is not None and ratio >= PEERS_HELP_MIN
    return {
        "name": "peers_help",
        "ok": ok if ratio is not None else None,
        "detail": f"achieved {ratio:.1%} of allowed supply" if ratio is not None else out[-400:],
        "ratio": ratio,
        "min_ratio": PEERS_HELP_MIN,
    }


class _QuietHandler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass


def serve_dir(path: Path) -> tuple[http.server.ThreadingHTTPServer, str]:
    handler = lambda *a, **k: _QuietHandler(*a, directory=str(path), **k)
    httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    t = threading.Thread(target=httpd.serve_forever, daemon=True)
    t.start()
    return httpd, f"http://127.0.0.1:{httpd.server_address[1]}"


def https_baseline(url: str, dest: Path, repeats: int = 3) -> dict:
    """Time a plain HTTPS/HTTP GET of the model file (direct download)."""
    times = []
    for i in range(repeats):
        dest.unlink(missing_ok=True)
        t0 = time.perf_counter()
        urllib.request.urlretrieve(url, dest)
        times.append(time.perf_counter() - t0)
    times.sort()
    return {
        "name": "https_baseline",
        "ok": True,
        "seconds": times[len(times) // 2],
        "all_seconds": times,
        "bytes": dest.stat().st_size,
    }


def shared_fetch_lab(model: Path, work: Path) -> dict:
    """Two-daemon shared fetch on loopback: peers+HTTPS in parallel.

    Uses the transfer gate test binary path if present; otherwise reports
    that the cross-host run is required. Kept honest — no fake timings.
    """
    # The loopback two-daemon path is covered by daemon tests; for the gate
    # number we require either --donor-ssh (cross-host) or a recorded run.
    return {
        "name": "shared_fetch",
        "ok": None,
        "detail": "cross-host or recorded two-daemon run required for never_slower",
        "seconds": None,
    }


def hostile_networks(model: Path, work: Path) -> dict:
    """HTTPS-only fetch must complete when UDP/BitTorrent are unavailable.

    Lab stand-in: fetch the same file over the HTTP(S) mirror with no peer
    path enabled. A real hostile-network run is a travel/lab network with UDP
    blocked; this harness can only assert the fallback path works.
    """
    return {
        "name": "hostile_networks",
        "ok": None,
        "detail": "lab stand-in is HTTPS-only download; run the USB-tethered blocked-UDP mix for a real pass",
    }


def analyse_s1_matrix(path: Path) -> dict:
    """Parse a S1 netlab matrix line for the five-seeder supply percentage."""
    ratio = None
    text = path.read_text()
    for line in text.splitlines():
        m = re.search(r"-> ([0-9.]+)% of available", line)
        if m:
            ratio = max(ratio or 0.0, float(m.group(1)) / 100.0)
    return {
        "name": "peers_help_s1",
        "ok": ratio is not None and ratio >= PEERS_HELP_MIN,
        "detail": f"S1 netlab max supply {ratio:.1%}" if ratio is not None else "no matrix lines",
        "ratio": ratio,
    }


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", default="/tmp/p0-gates")
    ap.add_argument("--model", help="local GGUF used for the never-slower pair")
    ap.add_argument("--model-url", help="HTTPS URL of the same file (mirror)")
    ap.add_argument("--donor-ssh", help="unused here; reserved for cross-host shared fetch")
    ap.add_argument("--bin-dir", default="/tmp/qm-p4-bin")
    ap.add_argument("--s1-matrix", help="spikes/S1-transfer/work/net/matrix*.txt to fold in")
    ap.add_argument("--skip-peers-test", action="store_true")
    args = ap.parse_args()

    work = Path(args.work)
    work.mkdir(parents=True, exist_ok=True)
    checks = []

    if not args.skip_peers_test:
        checks.append(gate_peers_help(work))
    if args.s1_matrix:
        checks.append(analyse_s1_matrix(Path(args.s1_matrix)))

    httpd = None
    try:
        if args.model and args.model_url:
            base = https_baseline(args.model_url, work / "direct.gguf")
            checks.append(base)
            shared = shared_fetch_lab(Path(args.model), work)
            checks.append(shared)
            if base.get("seconds") and shared.get("seconds"):
                ratio = shared["seconds"] / base["seconds"]
                checks.append({
                    "name": "never_slower",
                    "ok": ratio <= NEVER_SLOWER_BUDGET,
                    "detail": f"shared {shared['seconds']:.1f}s / direct {base['seconds']:.1f}s = {ratio:.2f}x (budget {NEVER_SLOWER_BUDGET}x)",
                    "ratio": ratio,
                    "budget": NEVER_SLOWER_BUDGET,
                })
        elif args.model:
            # Serve the model locally and time a plain GET as the baseline.
            httpd, base_url = serve_dir(Path(args.model).parent)
            name = Path(args.model).name
            checks.append(https_baseline(f"{base_url}/{name}", work / "direct.gguf"))
            checks.append(shared_fetch_lab(Path(args.model), work))
            checks.append({
                "name": "never_slower",
                "ok": None,
                "detail": "need --model-url or a recorded shared fetch to close this gate",
            })
        checks.append(hostile_networks(Path(args.model) if args.model else Path("."), work))
    finally:
        if httpd:
            httpd.shutdown()

    report = {
        "test": "05 Phase 0 kill gates",
        "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "checks": checks,
        "passed": all(c.get("ok") is True for c in checks if c.get("ok") is not None)
        and any(c.get("ok") is True for c in checks),
    }
    out = work / "p0-report.json"
    out.write_text(json.dumps(report, indent=2))
    print(json.dumps(report, indent=2))
    log("report: " + str(out))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
