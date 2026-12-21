#!/usr/bin/env python3
"""Two-host Shared-embed spot check: alternate-donor re-embed cosine gate.

Runs two real embed donors on two different hosts (each qm-daemon +
qm-governor + llama-server --embedding serving the same signed
class=embedding model), then has the local requester complete one Shared
embed through the tracker. The requester's embed spot runtime re-embeds the
same input on the other donor and records cosine(Ours, Alternate).

Checks (09 §5.3.1, 05 Phase 3 spot-audit family):
  1. Two donor routes announce via the relay/tracker.
  2. The Shared embed completes (dim = signed output_dim).
  3. The alternate-donor re-embed spot check passes (cosine >= 0.999).
  4. Both donors are named in the spot result (replay used the other one).

The report holds no addresses or host names. Host names, SSH aliases and
paths are arguments. Stdlib only.
"""

import argparse
import json
import os
import secrets
import sys
import tempfile
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "p4"))
if os.environ.get("QM_P4_DIR"):
    sys.path.insert(0, os.environ["QM_P4_DIR"])
import p4_crosshost as p4  # noqa: E402

# Keep in sync with the built-in catalogue entry and embed_crosshost.py.
MODEL_ID = "nomic-embed-text-v1.5-q4km"
MANIFEST = "man:cfc24d11c50a6739041b09d95190cf9618712d7450b41d2997afc84da2fbc5d7"
TEMPLATE = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
MODEL_SHA = "d4e388894e09cf3816e8b0896d81d265b55e7a9fff9ab03fe8bf4ef5e11295ac"
MODEL_SIZE = 84106624
OUTPUT_DIM = 768
KV = {"kv_layers": 12, "kv_heads": 12, "kv_head_dim": 64, "kv_dtype": "f16"}


def log(msg):
    print(f"[embed-spot] {msg}", flush=True)


def donor_unit(tag):
    return (f"qm-embed2-{tag}-donor", f"qm-embed2-{tag}-gov")


def install_donor(ssh, tag, relay_url, tracker_url, ticket, session, model_path, llama_path, bin_dir, lab):
    root = f"/var/lib/qm-lab-embed2-{tag}"
    remote_bin = f"/opt/qm-lab/embed2-{tag}"
    donor_unit_name, gov_unit = donor_unit(tag)
    state = {"version": 1, "models": {MODEL_ID: {
        "id": MODEL_ID, "path": model_path, "size": MODEL_SIZE, "sha256": MODEL_SHA,
        "tiler": "qm-tile/0.1.0", "downloaded_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}}}
    envelope = {
        "v": 0, "sharedMode": True, "operator": True,
        "resources": {
            "cpu": {"enabled": True, "dutyPct": 25, "windowMs": 10000, "burstMs": 250},
            "gpu": {"enabled": False, "dutyPct": 0, "windowMs": 10000, "burstMs": 250, "vramBytes": 1 << 30},
            "ram": {"enabled": True, "maxBytes": 2 << 30},
            "disk": {"enabled": False, "maxBytes": 1 << 30, "maxFreePct": 10},
            "network": {"enabled": False, "upPct": 10, "downPct": 10},
            "uploadBytesMonth": 0},
        "guards": {"idleOnly": False, "idleThresholdSec": 300, "pauseOnBattery": False,
                   "pauseOnMetered": False, "foregroundEvict": False},
        "leaseMs": 2000,
    }
    donor = {
        "schema": 0, "relay_url": relay_url, "relay_ticket": ticket, "session_id": session,
        "model_id": MODEL_ID, "manifest": MANIFEST, "template_hash": TEMPLATE,
        "mode": "embedding", "resource": "cpu",
        "max_context_tokens": 512, "max_batch_tokens": 64, "max_output_tokens": 1,
        "max_first_quantum_ms": 2000, "first_quantum_ms": 200, "wait_deadline_ms": 0,
        **KV,
    }
    for b in ("qm-daemon", "qm-governor"):
        p4.subprocess.run(["scp", "-q", "-o", "BatchMode=yes", os.path.join(bin_dir, b),
                           f"{ssh}:/tmp/{b}.{tag}"], check=True)
    p4.ssh(ssh, f"""set -e
sudo systemctl stop {donor_unit_name} {gov_unit} 2>/dev/null || true
sudo rm -rf {root}
sudo install -d -o root -g root -m 0755 {remote_bin}
sudo install -o root -g root -m 0755 /tmp/qm-daemon.{tag} {remote_bin}/qm-daemon
sudo install -o root -g root -m 0755 /tmp/qm-governor.{tag} {remote_bin}/qm-governor
rm -f /tmp/qm-daemon.{tag} /tmp/qm-governor.{tag}
sudo install -d -o quiltmesh -g quiltmesh -m 0700 {root} {root}/state {root}/gov""")
    p4.put_remote(ssh, f"{root}/state/state.json", json.dumps(state))
    p4.put_remote(ssh, f"{root}/gov/envelope.json", json.dumps(envelope))
    p4.put_remote(ssh, f"{root}/donor.json", json.dumps(donor))
    op_args = p4.install_maintainer(ssh, root, lab, f"embed2-{tag}")
    p4.ssh(ssh, f"""set -e
sudo systemd-run --quiet --unit {gov_unit} --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  {remote_bin}/qm-governor -state-dir {root}/gov -addr 127.0.0.1:18893
for i in $(seq 1 100); do sudo test -s {root}/gov/governor.json && break; sleep 0.1; done
sudo systemd-run --quiet --unit {donor_unit_name} --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  -p Environment=QUILTMESH_METERED=0 \
  {remote_bin}/qm-daemon -state-dir {root}/state -addr 127.0.0.1:18892 -sidecar /nonexistent \
  -requests-url "" -governor-config {root}/gov/governor.json -llama-server {llama_path} \
  -shared-donor-config {root}/donor.json -tracker {tracker_url} -assume-idle {op_args}""")
    return donor_unit_name, gov_unit


def stop_donor(ssh, tag):
    donor_unit_name, gov_unit = donor_unit(tag)
    root = f"/var/lib/qm-lab-embed2-{tag}"
    p4.ssh(ssh, f"sudo systemctl stop {donor_unit_name} {gov_unit} 2>/dev/null; "
                f"sudo systemctl reset-failed {donor_unit_name} {gov_unit} 2>/dev/null; "
                f"sudo rm -rf {root}; true", check=False)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--donor-ssh", action="append", required=True,
                    help="SSH destination of a donor host (repeat exactly twice)")
    ap.add_argument("--relay-url", required=True)
    ap.add_argument("--tracker-url", required=True)
    ap.add_argument("--bin-dir", required=True)
    ap.add_argument("--llama", required=True, help="local llama-server (tokenizer only)")
    ap.add_argument("--model", required=True, help="local copy of the embedding GGUF (tokenizer only)")
    ap.add_argument("--donor-model", required=True, help="model file path on each donor host")
    ap.add_argument("--donor-llama", required=True, help="llama-server path on each donor host")
    ap.add_argument("--work", default=None)
    ap.add_argument("--keep-donors", action="store_true")
    a = ap.parse_args()
    if len(a.donor_ssh) != 2:
        ap.error("--donor-ssh must be given exactly twice")

    work = a.work or tempfile.mkdtemp(prefix="qm-embed-spot-")
    os.makedirs(work, exist_ok=True)
    report = {"test": "EP2 two-host embed spot check",
              "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "checks": {}}
    checks = report["checks"]
    requester = tok = None
    units = []
    try:
        tok = p4.Tokenizer(a.llama, a.model)
        canary = "QM-EMBED-SPOT-" + secrets.token_hex(6)
        canary_tokens = tok.tokenize(canary)
        log(f"canary tokens: {len(canary_tokens)}")

        sessions = []
        lab = p4.LabMaintainer(work, a.bin_dir)
        for i, ssh in enumerate(a.donor_ssh):
            tag = "a" if i == 0 else "b"
            ticket = f"embed2{tag}-" + secrets.token_hex(16)
            session = f"embed2-{tag}-session-" + secrets.token_hex(8)
            log(f"installing donor {tag}")
            units.append((ssh, tag))
            install_donor(ssh, tag, a.relay_url, a.tracker_url, ticket, session, a.donor_model, a.donor_llama, a.bin_dir, lab)
            sessions.append(session)

        def routes():
            st, body = p4.http_json("GET", f"{a.tracker_url}/v0/routes?man={MANIFEST}&stage=model")
            if st != 200 or not isinstance(body, dict):
                return []
            out = []
            for r in body.get("routes") or []:
                if a.relay_url in json.dumps(r):
                    out.append(r)
            return out

        def announced_sessions():
            got = set()
            for r in routes():
                hint = r.get("hint") or {}
                sid = hint.get("session_id") or hint.get("sessionId") or ""
                if sid:
                    got.add(sid)
            return got

        p4.wait_for(lambda: announced_sessions() >= set(sessions),
                    90, "two donor routes on tracker", 1)
        log("both donor routes announced")
        checks["two_donor_routes_announced"] = True

        requester = p4.LocalDaemon(work, "requester", a.bin_dir, a.tracker_url, extra_args=lab.requester_args())
        requester.enable_shared_requester()

        t0 = time.time()
        body = {"manifest": MANIFEST, "templateHash": TEMPLATE, "input": canary_tokens,
                "maxContext": 512, "deadlineMs": 60000, "outputDim": OUTPUT_DIM, "routes": []}
        st, resp = requester.api("POST", "/api/shared/embeddings", body, timeout=180)
        seconds = round(time.time() - t0, 2)
        report["embed_seconds"] = seconds
        report["embed_status"] = st
        log(f"embed status {st} in {seconds}s")
        if st != 200:
            report["embed_error"] = (resp.get("error") if isinstance(resp, dict) else str(resp))[:200]
            checks["shared_embed_completed"] = False
        else:
            vec = (resp.get("vectors") or [[]])[0]
            checks["shared_embed_completed"] = bool(vec) and len(vec) == OUTPUT_DIM
            report["embed_dim"] = resp.get("dim") or (len(vec) if isinstance(vec, list) else None)
            report["embed_donor"] = "donor-1"

        # Poll the requester's embed spot-check reporter.
        spot = None
        for _ in range(40):
            st_s, body_s = requester.api("GET", "/api/spot-checks")
            if st_s == 200 and isinstance(body_s, dict):
                embed_results = body_s.get("embedResults") or []
                if embed_results:
                    spot = embed_results[0]
                    break
            time.sleep(0.5)
        report["spot"] = spot
        if spot is None:
            checks["alternate_donor_spot_recorded"] = False
            checks["alternate_donor_spot_passed"] = False
        else:
            checks["alternate_donor_spot_recorded"] = True
            checks["alternate_donor_spot_passed"] = (
                spot.get("outcome") == "passed" and float(spot.get("cosine") or 0) >= 0.999
            )
            checks["spot_used_other_donor"] = bool(spot.get("replayDonor")) and spot.get("replayDonor") != spot.get("donor")
            report["spot_cosine"] = spot.get("cosine")
            report["spot_outcome"] = spot.get("outcome")
            report["spot_reason"] = spot.get("reason")
    finally:
        if requester:
            requester.stop()
        if tok:
            tok.close()
        if not a.keep_donors:
            for ssh, tag in units:
                stop_donor(ssh, tag)

    report["passed"] = all(checks.values())
    report["finished"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    print(json.dumps(report, indent=2, sort_keys=True))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
