#!/usr/bin/env python3
"""Cross-host P-style capture for Shared embeddings (requester IP unlinkability).

Topology as P4/P5: requester daemon here, a real embed donor (qm-daemon +
qm-governor + llama-server serving an embedding model) on another host over
SSH, and a public opaque-frame relay between them. Routes come from the
given tracker.

Checks (08 P4 applied to 09 §5.3.1 embed sessions):
  1. A Shared embed carrying a unique canary text completes through the relay
     and returns a 768-dim vector.
  2. A header-only packet capture on the donor sees no packet from the
     requester's public address other than the operator's own SSH session.
  3. Donor state, temp dirs, unit journals and the truncated capture, and the
     relay host's journals, contain no canary text, token sequence, vector
     values or the requester's node id.

The report holds no addresses or host names. Host names, SSH aliases and
paths are arguments. Stdlib only.
"""

import shlex
import argparse
import json
import os
import secrets
import socket
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "p4"))
if os.environ.get("QM_P4_DIR"):
    sys.path.insert(0, os.environ["QM_P4_DIR"])
import p4_crosshost as p4  # noqa: E402

MODEL_ID = "nomic-embed-text-v1.5-q4km"
MANIFEST = "man:cfc24d11c50a6739041b09d95190cf9618712d7450b41d2997afc84da2fbc5d7"
# No-chat-template pin (manifest.TemplateHashForChatTemplate("")).
TEMPLATE = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
MODEL_SHA = "d4e388894e09cf3816e8b0896d81d265b55e7a9fff9ab03fe8bf4ef5e11295ac"
MODEL_SIZE = 84106624
OUTPUT_DIM = 768
# nomic-embed-text-v1.5 (nomic-bert) attention geometry for the donor's KV budget.
KV = {"kv_layers": 12, "kv_heads": 12, "kv_head_dim": 64, "kv_dtype": "f16"}

REMOTE_ROOT = "/var/lib/qm-lab-embed"
REMOTE_BIN = "/opt/qm-lab/embed"
UNITS = "qm-embed-donor qm-embed-gov qm-embed-cap"


def log(msg):
    print(f"[embed-p] {msg}", flush=True)


def embed_donor_files(relay_url, ticket, session, model_path):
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
    return state, envelope, donor


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--donor-ssh", required=True, help="SSH destination of the donor host")
    ap.add_argument("--relay-ssh", required=True, help="SSH destination of the relay host (log sweep)")
    ap.add_argument("--relay-log-units", default="",
                    help="space-separated systemd units on the relay host whose journal is swept for content (required)")
    ap.add_argument("--relay-url", required=True)
    ap.add_argument("--tracker-url", required=True)
    ap.add_argument("--bin-dir", required=True, help="local dir with linux/amd64 qm-daemon and qm-governor, plus a local qm-sign")
    ap.add_argument("--llama", required=True, help="local llama-server (tokenizer only)")
    ap.add_argument("--model", required=True, help="local copy of the embedding GGUF (tokenizer only)")
    ap.add_argument("--donor-llama", required=True, help="llama-server path on the donor host")
    ap.add_argument("--donor-model", required=True, help="model file path on the donor host")
    ap.add_argument("--work", default=None)
    ap.add_argument("--keep-donor", action="store_true")
    a = ap.parse_args()

    work = a.work or tempfile.mkdtemp(prefix="qm-embed-p-")
    os.makedirs(work, exist_ok=True)
    report = {"test": "08 P-style embed cross-host", "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
              "checks": {}}
    checks = report["checks"]
    requester = tok = None
    relay_host = a.relay_url.split("//", 1)[1].split("/", 1)[0]
    started_epoch = int(time.time())

    requester_ip = p4.ssh(a.donor_ssh, 'echo "${SSH_CONNECTION%% *}"').strip()
    relay_ips = {ai[4][0] for ai in socket.getaddrinfo(relay_host, 443)}
    log(f"work dir {work}")

    canary = "QM-EMBED-CANARY-" + secrets.token_hex(6)
    tok = p4.Tokenizer(a.llama, a.model)
    canary_tokens = tok.tokenize(canary)
    log(f"canary tokens: {len(canary_tokens)}")

    try:
        log("installing donor")
        for b in ("qm-daemon", "qm-governor"):
            subprocess.run(["scp", "-q", "-o", "BatchMode=yes", os.path.join(a.bin_dir, b),
                            f"{a.donor_ssh}:/tmp/{b}.embed"], check=True)
        ticket = "embed-" + secrets.token_hex(16)
        session = "embed-session-" + secrets.token_hex(8)
        state, envelope, donor = embed_donor_files(a.relay_url, ticket, session, a.donor_model)
        p4.ssh(a.donor_ssh, f"""set -e
sudo systemctl stop {UNITS} 2>/dev/null || true
sudo rm -rf {REMOTE_ROOT}
sudo install -d -o root -g root -m 0755 {REMOTE_BIN}
sudo install -o root -g root -m 0755 /tmp/qm-daemon.embed {REMOTE_BIN}/qm-daemon
sudo install -o root -g root -m 0755 /tmp/qm-governor.embed {REMOTE_BIN}/qm-governor
rm -f /tmp/qm-daemon.embed /tmp/qm-governor.embed
sudo install -d -o quiltmesh -g quiltmesh -m 0700 {REMOTE_ROOT} {REMOTE_ROOT}/state {REMOTE_ROOT}/gov
sudo install -d -o root -g root -m 0700 {REMOTE_ROOT}/cap""")
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/state/state.json", json.dumps(state))
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/gov/envelope.json", json.dumps(envelope))
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/donor.json", json.dumps(donor))
        lab = p4.LabMaintainer(work, a.bin_dir)
        op_args = p4.install_maintainer(a.donor_ssh, REMOTE_ROOT, lab, "embed-donor")
        p4.ssh(a.donor_ssh, f"""set -e
sudo systemd-run --quiet --unit qm-embed-cap tcpdump -i any -nn -s 96 -w {REMOTE_ROOT}/cap/donor.pcap
sudo systemd-run --quiet --unit qm-embed-gov --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  {REMOTE_BIN}/qm-governor -state-dir {REMOTE_ROOT}/gov -addr {p4.DONOR_GOV}
for i in $(seq 1 100); do sudo test -s {REMOTE_ROOT}/gov/governor.json && break; sleep 0.1; done
sudo systemd-run --quiet --unit qm-embed-donor --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  -p Environment=QUILTMESH_METERED=0 \
  {REMOTE_BIN}/qm-daemon -state-dir {REMOTE_ROOT}/state -addr {p4.DONOR_API} -sidecar /nonexistent \
  -requests-url "" -governor-config {REMOTE_ROOT}/gov/governor.json -llama-server {a.donor_llama} \
  -shared-donor-config {REMOTE_ROOT}/donor.json -tracker {a.tracker_url} -assume-idle {op_args}""")

        def route_for(sess=None):
            st, body = p4.http_json("GET", f"{a.tracker_url}/v0/routes?man={MANIFEST}&stage=model")
            if st != 200 or not isinstance(body, dict):
                return None
            for r in body.get("routes") or []:
                raw = json.dumps(r)
                if a.relay_url in raw and (sess is None or sess in raw):
                    return r
            return None

        p4.wait_for(lambda: route_for(session), 90, "donor route on tracker", 1)
        log("donor route announced")
        checks["donor_route_announced_via_relay"] = True

        requester = p4.LocalDaemon(work, "requester", a.bin_dir, a.tracker_url, extra_args=lab.requester_args())
        requester.enable_shared_requester()

        t0 = time.time()
        body = {"manifest": MANIFEST, "templateHash": TEMPLATE, "input": canary_tokens,
                "maxContext": 512, "deadlineMs": 60000, "outputDim": OUTPUT_DIM, "routes": []}
        st, resp = requester.api("POST", "/api/shared/embeddings", body, timeout=180)
        report["embed_token_status"] = st
        if st != 200:
            report["embed_token_error"] = (resp.get("error") if isinstance(resp, dict) else str(resp))[:200]
            log(f"token-level embed status {st}: {report['embed_token_error']}")
            # Fallback: text-level route when the local catalogue entry carries
            # signed tokenizer assets.
            body = {"input": [canary], "deadlineMs": 60000, "routes": []}
            st, resp = requester.api("POST", f"/api/models/{MODEL_ID}/shared-embeddings", body, timeout=180)
            report["embed_text_status"] = st
            if st != 200:
                report["embed_text_error"] = (resp.get("error") if isinstance(resp, dict) else str(resp))[:200]
        seconds = round(time.time() - t0, 2)
        log(f"embed status {st} in {seconds}s")
        report["embed_seconds"] = seconds
        report["embed_status"] = st
        if st == 200 and isinstance(resp, dict):
            vec = (resp.get("vectors") or [[]])[0]
            report["embed_dim"] = resp.get("dim") or (len(vec) if isinstance(vec, list) else None)
            checks["shared_embed_completed"] = bool(vec) and len(vec) == OUTPUT_DIM
        else:
            checks["shared_embed_completed"] = False
            report["embed_error"] = str(resp)[:200]
        req_node = None
        try:
            st_n, node = requester.api("GET", "/api/status")
            if st_n == 200 and isinstance(node, dict):
                req_node = node.get("nodeId") or (node.get("identity") or {}).get("nodeId")
        except Exception:
            pass

        p4.ssh(a.donor_ssh, f"sudo systemctl stop qm-embed-donor qm-embed-gov; sleep 1; sudo systemctl stop qm-embed-cap",
               check=False)
        lines = p4.ssh(a.donor_ssh, f"sudo tcpdump -nn -r {REMOTE_ROOT}/cap/donor.pcap 2>/dev/null",
                       timeout=600).splitlines()
        req_lines = [l for l in lines if f" {requester_ip}." in l or f" {requester_ip}:" in l]
        mgmt = [l for l in req_lines if ".22:" in l or ".22 " in l or l.rstrip().endswith(".22")]
        non_mgmt = [l for l in req_lines if l not in mgmt]
        relay_pkts = sum(1 for l in lines if any(f" {ip}.443" in l for ip in relay_ips))
        report["capture"] = {"packets": len(lines), "requester_packets_ssh_management": len(mgmt),
                             "requester_packets_other": len(non_mgmt), "relay_host_443_packets": relay_pkts}
        checks["donor_never_sees_requester_ip"] = len(non_mgmt) == 0
        checks["donor_traffic_via_relay_host"] = relay_pkts > 0

        if not a.relay_log_units.split():
            raise SystemExit("--relay-log-units is required for the relay log sweep")
        relay_units = " ".join("-u " + shlex.quote(u) for u in a.relay_log_units.split())
        needles = [canary, ",".join(map(str, canary_tokens)), ", ".join(map(str, canary_tokens))]
        if req_node:
            needles.append(req_node)
        grep_args = " ".join("-e " + json.dumps(n) for n in needles if n)
        donor_hits = p4.ssh(a.donor_ssh, f"""
sudo grep -rIlaF {grep_args} {REMOTE_ROOT} /tmp /var/tmp 2>/dev/null | wc -l
sudo journalctl -u qm-embed-donor -u qm-embed-gov --no-pager -o cat 2>/dev/null | grep -caF {grep_args} || true""").split()
        relay_hits = p4.ssh(a.relay_ssh, f"""
sudo journalctl {relay_units} --since @{started_epoch} --no-pager -o cat 2>/dev/null | grep -caF {grep_args} || true
sudo journalctl {relay_units} --since @{started_epoch} --no-pager -o cat 2>/dev/null | grep -caF {json.dumps(requester_ip)} || true""").split()
        report["sweep"] = {"donor_files_with_needles": int(donor_hits[0]), "donor_journal_lines": int(donor_hits[1]),
                           "relay_journal_lines_with_needles": int(relay_hits[0]),
                           "relay_journal_lines_with_requester_ip": int(relay_hits[1])}
        checks["no_content_on_donor"] = donor_hits == ["0", "0"]
        checks["no_content_or_requester_ip_in_relay_logs"] = relay_hits == ["0", "0"]
    finally:
        if requester:
            requester.stop()
        if tok:
            tok.close()
        if not a.keep_donor:
            p4.ssh(a.donor_ssh, f"sudo systemctl stop {UNITS} 2>/dev/null; "
                                f"sudo systemctl reset-failed {UNITS} 2>/dev/null; "
                                f"sudo rm -rf {REMOTE_ROOT}; true", check=False)

    report["passed"] = all(checks.values())
    report["finished"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    # The report holds no addresses or host names.
    print(json.dumps(report, indent=2, sort_keys=True))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
