#!/usr/bin/env python3
"""Cross-host P4 (Shared unlinkability transport) acceptance run.

Topology: requester daemon on the machine running this script, a real donor
daemon (qm-daemon + qm-governor + llama-server) on a separate host reached
over SSH, and a public opaque-frame relay between them. Route discovery uses
the given tracker.

Checks (08 P4):
  1. A Shared chat carrying a unique canary prompt completes through the relay.
  2. A header-only packet capture on the donor sees no packet from the
     requester's public address other than the operator's own SSH session.
  3. A second conversation gets a fresh donor session and lease.
  4. With the relay's TLS made unusable for the requester (tracker still
     reachable), the request fails closed and still nothing reaches the donor.
  5. Donor state, temp dirs, unit journals and the truncated capture, and the
     relay host's relay/TLS-front journals, contain no canary prompt or reply
     text, token sequence, or the requester's node id.

The report printed at the end holds no IP addresses or host names, so it can
be pasted into public docs. Host names, SSH aliases and paths are arguments.
Stdlib only.
"""

import argparse
import base64
import json
import os
import secrets
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

MODEL_ID = "qwen3-0.6b-q8"
MANIFEST = "man:86c473ea3101ade22546e223a7a2f4e123ccebd63a757e1c12dfbbc751ad46ab"
TEMPLATE = "sha256:a55ee1b1660128b7098723e0abcd92caa0788061051c62d51cbe87d9cf1974d8"
MODEL_SHA = "9465e63a22add5354d9bb4b99e90117043c7124007664907259bd16d043bb031"
MODEL_SIZE = 639446688
# Qwen3-0.6B attention geometry for the donor's KV budget.
KV = {"kv_layers": 28, "kv_heads": 8, "kv_head_dim": 128, "kv_dtype": "f16"}

REMOTE_ROOT = "/var/lib/qm-lab-p4"
REMOTE_BIN = "/opt/qm-lab/p4"
DONOR_API = "127.0.0.1:18792"
DONOR_GOV = "127.0.0.1:18793"


def log(msg):
    print(f"[p4] {msg}", file=sys.stderr, flush=True)


def ssh(host, script, stdin=None, check=True, timeout=300):
    """Run script on host. Without stdin the script is fed to bash -s; with
    stdin the script is the remote command and stdin is its input."""
    if stdin is None:
        cmd, data = ["ssh", "-o", "BatchMode=yes", host, "bash", "-s"], script
    else:
        cmd, data = ["ssh", "-o", "BatchMode=yes", host, script], stdin
    r = subprocess.run(cmd, input=data, capture_output=True, text=True, timeout=timeout)
    if check and r.returncode != 0:
        raise RuntimeError(f"ssh {host} failed ({r.returncode}): {r.stderr.strip()[-800:]}")
    return r.stdout


def put_remote(host, path, data, owner="quiltmesh", mode="0600"):
    ssh(host, f"sudo install -o {owner} -g {owner} -m {mode} /dev/stdin {path}", stdin=data)


def http_json(method, url, body=None, headers=None, timeout=30):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            try:
                return resp.status, (json.loads(raw) if raw else None)
            except ValueError:
                return resp.status, raw.decode(errors="replace")
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except ValueError:
            return e.code, raw.decode(errors="replace")


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(pred, timeout, what, interval=0.5):
    end = time.time() + timeout
    while time.time() < end:
        try:
            v = pred()
        except OSError:
            v = None
        if v:
            return v
        time.sleep(interval)
    raise RuntimeError(f"timed out waiting for {what}")


def node_id_from_key(key_path):
    """identity.NodeID for an ed25519 seed stored base64url in node.key."""
    seed = base64.urlsafe_b64decode(open(key_path).read().strip() + "==")
    der = bytes.fromhex("302e020100300506032b657004220420") + seed
    pub = subprocess.run(["openssl", "pkey", "-inform", "DER", "-pubout", "-outform", "DER"],
                         input=der, capture_output=True, check=True).stdout[-32:]
    return "ed25519:" + base64.urlsafe_b64encode(pub).decode().rstrip("=")


class LabMaintainer:
    """Lab-only maintainer trust (06 #45). Whole-model Shared routes are
    maintainer-only: the donor needs a boost role certificate and the
    requester must pin the root that signed it. This creates a throwaway
    root, revocation snapshot and certificates with qm-sign; nothing here is
    a production key."""

    def __init__(self, work, bins):
        self.work, self.qm_sign = work, os.path.join(bins, "qm-sign")
        self.key = os.path.join(work, "lab-maintainer-root.key")
        self.roots = os.path.join(work, "lab-maintainer-roots.json")
        self.revocation = os.path.join(work, "lab-maintainer-revocation.json")
        for f in (self.key, self.roots):
            if os.path.exists(f):
                os.remove(f)
        subprocess.run([self.qm_sign, "keygen", "-out", self.key, "-operator-roots", self.roots],
                       check=True, capture_output=True)
        now = time.time()
        self._sign("role-revoke", "lab-revocation-in.json", self.revocation, {
            "v": 0, "issued_at": _rfc3339(now - 60), "expires_at": _rfc3339(now + 86400), "revoked": []})

    def _sign(self, cmd, in_name, out_path, payload):
        in_path = os.path.join(self.work, in_name)
        with open(in_path, "w") as f:
            json.dump(payload, f)
        if os.path.exists(out_path):
            os.remove(out_path)
        subprocess.run([self.qm_sign, cmd, "-key", self.key, "-in", in_path, "-out", out_path],
                       check=True, capture_output=True)

    def certify(self, node_key, serial):
        """Sign a boost certificate for node_key ("ed25519:<base64url>")."""
        now = time.time()
        out = os.path.join(self.work, f"lab-maintainer-{serial}.json")
        self._sign("role-cert", f"lab-cert-{serial}-in.json", out, {
            "v": 0, "role": "boost", "node_key": node_key, "privacy_class": "operator-readable",
            "capabilities": ["inference"], "issued_at": _rfc3339(now - 60),
            "expires_at": _rfc3339(now + 6 * 3600), "serial": serial,
            "revocation_ref": "https://example.invalid/lab-revocations"})
        return out

    def requester_args(self):
        return ["-operator-roots", self.roots, "-operator-revocation", self.revocation]


def _rfc3339(t):
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(t))


def new_node_key():
    """A fresh node.key seed (base64url) and its "ed25519:<base64url>" id."""
    seed = secrets.token_bytes(32)
    raw = base64.urlsafe_b64encode(seed).decode().rstrip("=")
    with tempfile.NamedTemporaryFile("w", delete=False) as f:
        f.write(raw + "\n")
        path = f.name
    try:
        return raw + "\n", node_id_from_key(path)
    finally:
        os.remove(path)


def install_maintainer(host, remote_root, lab, serial):
    """Give a remote donor a fresh node key and a lab maintainer certificate
    (whole-model routes are maintainer-only, 06 #45). Returns the qm-daemon
    operator flags for the donor command line."""
    seed, node_key = new_node_key()
    put_remote(host, f"{remote_root}/state/node.key", seed)
    cert = lab.certify(node_key, serial)
    for local, name in ((lab.roots, "operator-roots.json"), (lab.revocation, "operator-revocation.json"),
                        (cert, "operator-cert.json")):
        with open(local) as f:
            put_remote(host, f"{remote_root}/{name}", f.read())
    return (f"-operator-roots {remote_root}/operator-roots.json -operator-cert {remote_root}/operator-cert.json "
            f"-operator-revocation {remote_root}/operator-revocation.json")


class Tokenizer:
    """Local llama-server used only to turn the canary into Qwen token ids."""

    def __init__(self, llama, model):
        self.port = free_port()
        self.proc = subprocess.Popen(
            [llama, "-m", model, "--host", "127.0.0.1", "--port", str(self.port), "-c", "512", "--no-webui"],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        wait_for(lambda: self._ok(), 120, "local tokenizer llama-server")

    def _ok(self):
        try:
            return http_json("GET", f"http://127.0.0.1:{self.port}/health", timeout=2)[0] == 200
        except OSError:
            return False

    def tokenize(self, text):
        return http_json("POST", f"http://127.0.0.1:{self.port}/tokenize", {"content": text})[1]["tokens"]

    def detokenize(self, tokens):
        return http_json("POST", f"http://127.0.0.1:{self.port}/detokenize", {"tokens": tokens})[1]["content"]

    def close(self):
        self.proc.terminate()
        self.proc.wait(timeout=10)


class LocalDaemon:
    def __init__(self, work, name, bins, tracker, env_extra=None, extra_args=None):
        self.state = os.path.join(work, f"{name}-state")
        self.gov = os.path.join(work, f"{name}-gov")
        os.makedirs(self.state, mode=0o700, exist_ok=True)
        os.makedirs(self.gov, mode=0o700, exist_ok=True)
        env = dict(os.environ, QUILTMESH_METERED="0", **(env_extra or {}))
        self.logf = open(os.path.join(work, f"{name}.log"), "ab")
        self.gproc = subprocess.Popen([os.path.join(bins, "qm-governor"), "-state-dir", self.gov,
                                       "-addr", f"127.0.0.1:{free_port()}"],
                                      stdout=self.logf, stderr=self.logf, env=env)
        govcfg = os.path.join(self.gov, "governor.json")
        wait_for(lambda: os.path.exists(govcfg) and os.path.getsize(govcfg) > 0, 20, "local governor config")
        for f in ("daemon.json",):
            try:
                os.remove(os.path.join(self.state, f))
            except FileNotFoundError:
                pass
        self.dproc = subprocess.Popen(
            [os.path.join(bins, "qm-daemon"), "-state-dir", self.state, "-addr", "127.0.0.1:0",
             "-sidecar", os.path.join(work, "no-sidecar"), "-requests-url", "",
             "-governor-config", govcfg, "-tracker", tracker, *(extra_args or [])],
            stdout=self.logf, stderr=self.logf, env=env)
        cfg_path = os.path.join(self.state, "daemon.json")

        def cfg():
            try:
                c = json.load(open(cfg_path))
                return c if c.get("url") and c.get("token") else None
            except (OSError, ValueError):
                return None
        c = wait_for(cfg, 20, "local daemon config")
        self.url, self.token = c["url"], c["token"]
        wait_for(lambda: self._health(), 20, "local daemon health")

    def _health(self):
        try:
            return self.api("GET", "/api/status")[0] == 200
        except OSError:
            return False

    def api(self, method, path, body=None, headers=None, timeout=30):
        h = {"Authorization": "Bearer " + self.token}
        h.update(headers or {})
        return http_json(method, self.url + path, body, h, timeout=timeout)

    def enable_shared_requester(self):
        for path, body in (("/api/idle", {"idleSeconds": 600}), ("/api/power", {"onBattery": False})):
            st, _ = self.api("PUT", path, body)
            if st != 200:
                raise RuntimeError(f"{path} -> {st}")
        token = open(os.path.join(self.gov, "native-approval.token")).read().strip()
        st, env = self.api("GET", "/api/governor")
        env["sharedMode"] = True
        for res in ("cpu", "ram", "gpu", "network"):
            if isinstance(env.get("resources", {}).get(res), dict):
                env["resources"][res]["enabled"] = False
        st, body = self.api("PUT", "/api/governor/native", env, {"X-QM-Native-Approval": token})
        if st != 200:
            raise RuntimeError(f"native Shared enable -> {st} {body}")

    def stop(self):
        for p in (self.dproc, self.gproc):
            if p.poll() is None:
                p.send_signal(signal.SIGTERM)
                try:
                    p.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    p.kill()
        self.logf.close()


def donor_files(relay_url, ticket, session, model_path, workarounds=False):
    state = {"version": 1, "models": {MODEL_ID: {
        "id": MODEL_ID, "path": model_path, "size": MODEL_SIZE, "sha256": MODEL_SHA,
        "tiler": "qm-tile/0.2.0", "downloaded_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}}}
    envelope = {
        "v": 0, "sharedMode": True, "operator": True,
        "resources": {
            # Product defaults (250 ms burst, 2 s governor lease) unless the
            # first run's workarounds are asked for (see P4.md Findings).
            "cpu": {"enabled": True, "dutyPct": 25, "windowMs": 10000, "burstMs": 10000 if workarounds else 250},
            "gpu": {"enabled": False, "dutyPct": 0, "windowMs": 10000, "burstMs": 250, "vramBytes": 1 << 30},
            "ram": {"enabled": True, "maxBytes": 2 << 30},
            "disk": {"enabled": False, "maxBytes": 1 << 30, "maxFreePct": 10},
            "network": {"enabled": False, "upPct": 10, "downPct": 10},
            "uploadBytesMonth": 0},
        "guards": {"idleOnly": False, "idleThresholdSec": 300, "pauseOnBattery": False,
                   "pauseOnMetered": False, "foregroundEvict": False},
        "leaseMs": 60000 if workarounds else 2000}
    donor = {"schema": 0, "relay_url": relay_url, "relay_ticket": ticket, "session_id": session,
             "model_id": MODEL_ID, "manifest": MANIFEST, "template_hash": TEMPLATE, "resource": "cpu",
             "max_context_tokens": 1024, "max_batch_tokens": 256, "max_output_tokens": 64 if workarounds else 256,
             "max_first_quantum_ms": 2000, "first_quantum_ms": 200, "wait_deadline_ms": 0,
             "max_batch_output_tokens": 8, **KV}
    return state, envelope, donor


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--donor-ssh", required=True, help="SSH destination of the donor host")
    ap.add_argument("--relay-ssh", required=True, help="SSH destination of the relay host (log sweep, tracker tunnel)")
    ap.add_argument("--relay-log-units", default="",
                    help="space-separated systemd units on the relay host whose journal is swept for content (required)")
    ap.add_argument("--relay-url", required=True)
    ap.add_argument("--tracker-url", required=True)
    ap.add_argument("--relay-host-tracker", required=True, help="tracker address on the relay host for the fail-closed tunnel")
    ap.add_argument("--bin-dir", required=True, help="local dir with linux/amd64 qm-daemon and qm-governor, plus a local qm-sign")
    ap.add_argument("--llama", required=True, help="local llama-server (tokenizer only)")
    ap.add_argument("--model", required=True, help="local copy of the Qwen3 0.6B Q8_0 GGUF (tokenizer only)")
    ap.add_argument("--donor-llama", required=True, help="llama-server path on the donor host")
    ap.add_argument("--donor-model", required=True, help="model file path on the donor host")
    ap.add_argument("--work", default=None)
    ap.add_argument("--keep-donor", action="store_true", help="leave donor state for inspection")
    ap.add_argument("--workarounds", action="store_true",
                    help="use the first run's workarounds (10 s burst, 60 s lease, /no_think, 64 output tokens)")
    a = ap.parse_args()

    work = a.work or tempfile.mkdtemp(prefix="qm-p4-")
    os.makedirs(work, exist_ok=True)
    report = {"test": "08 P4 cross-host", "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
              "checks": {}}
    checks = report["checks"]
    requester = tok = tunnel = None
    relay_host = a.relay_url.split("//", 1)[1].split("/", 1)[0]
    started_epoch = int(time.time())

    requester_ip = ssh(a.donor_ssh, 'echo "${SSH_CONNECTION%% *}"').strip()
    relay_ips = {ai[4][0] for ai in socket.getaddrinfo(relay_host, 443)}
    log(f"work dir {work}")

    canary = "QM-P4-CANARY-" + secrets.token_hex(6)
    # "/no_think" is Qwen3's in-prompt switch. The first run needed it because
    # the donor kept only llama-server's visible content and dropped the
    # reasoning; the donor now returns the raw generated text, thoughts
    # included, so by default the prompt goes without it.
    prompt = f"Repeat this code exactly once and nothing else: {canary}"
    if a.workarounds:
        prompt = "/no_think " + prompt
    tok = Tokenizer(a.llama, a.model)
    prompt_tokens = tok.tokenize(prompt)
    canary_tokens = tok.tokenize(canary)

    try:
        # Donor host: binaries, state, header-only capture, governor, daemon.
        log("installing donor")
        for b in ("qm-daemon", "qm-governor"):
            subprocess.run(["scp", "-q", "-o", "BatchMode=yes", os.path.join(a.bin_dir, b), f"{a.donor_ssh}:/tmp/{b}.p4"], check=True)
        ticket = "p4-" + secrets.token_hex(16)
        session = "p4-session-" + secrets.token_hex(8)
        state, envelope, donor = donor_files(a.relay_url, ticket, session, a.donor_model, a.workarounds)
        ssh(a.donor_ssh, f"""set -e
sudo systemctl stop qm-p4-donor qm-p4-gov qm-p4-cap 2>/dev/null || true
sudo rm -rf {REMOTE_ROOT}
sudo install -d -o root -g root -m 0755 {REMOTE_BIN}
sudo install -o root -g root -m 0755 /tmp/qm-daemon.p4 {REMOTE_BIN}/qm-daemon
sudo install -o root -g root -m 0755 /tmp/qm-governor.p4 {REMOTE_BIN}/qm-governor
rm -f /tmp/qm-daemon.p4 /tmp/qm-governor.p4
sudo install -d -o quiltmesh -g quiltmesh -m 0700 {REMOTE_ROOT} {REMOTE_ROOT}/state {REMOTE_ROOT}/gov
sudo install -d -o root -g root -m 0700 {REMOTE_ROOT}/cap""")
        put_remote(a.donor_ssh, f"{REMOTE_ROOT}/state/state.json", json.dumps(state))
        put_remote(a.donor_ssh, f"{REMOTE_ROOT}/gov/envelope.json", json.dumps(envelope))
        put_remote(a.donor_ssh, f"{REMOTE_ROOT}/donor.json", json.dumps(donor))
        lab = LabMaintainer(work, a.bin_dir)
        op_args = install_maintainer(a.donor_ssh, REMOTE_ROOT, lab, "p4-donor")
        ssh(a.donor_ssh, f"""set -e
sudo systemd-run --quiet --unit qm-p4-cap tcpdump -i any -nn -s 96 -w {REMOTE_ROOT}/cap/donor.pcap
sudo systemd-run --quiet --unit qm-p4-gov --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  {REMOTE_BIN}/qm-governor -state-dir {REMOTE_ROOT}/gov -addr {DONOR_GOV}
for i in $(seq 1 100); do sudo test -s {REMOTE_ROOT}/gov/governor.json && break; sleep 0.1; done
sudo systemd-run --quiet --unit qm-p4-donor --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  -p Environment=QUILTMESH_METERED=0 \
  {REMOTE_BIN}/qm-daemon -state-dir {REMOTE_ROOT}/state -addr {DONOR_API} -sidecar /nonexistent \
  -requests-url "" -governor-config {REMOTE_ROOT}/gov/governor.json -llama-server {a.donor_llama} \
  -shared-donor-config {REMOTE_ROOT}/donor.json -tracker {a.tracker_url} -assume-idle {op_args}""")

        def route_for(sess=None):
            st, body = http_json("GET", f"{a.tracker_url}/v0/routes?man={MANIFEST}&stage=model")
            if st != 200 or not isinstance(body, dict):
                return None
            for r in body.get("routes") or []:
                raw = json.dumps(r)
                if a.relay_url in raw and (sess is None or sess in raw):
                    return r
            return None

        wait_for(lambda: route_for(session), 90, "donor route on tracker", 1)
        log("donor route announced")
        checks["donor_route_announced_via_relay"] = True

        # Requester: real daemon here, Shared enabled through native approval.
        requester = LocalDaemon(work, "requester", a.bin_dir, a.tracker_url, extra_args=lab.requester_args())
        requester.enable_shared_requester()
        req_node = node_id_from_key(os.path.join(requester.state, "node.key"))

        def chat():
            body = {"manifest": MANIFEST, "templateHash": TEMPLATE, "promptTokens": prompt_tokens,
                    "maxTokens": 48, "maxContext": 1024, "deadlineMs": 120000, "stage": "model",
                    "requiredContextLen": 1024, "requiredBatch": 1,
                    "sampling": {"temperatureMilli": 0, "topPMilli": 1000, "topK": 1, "seed": 7}}
            return requester.api("POST", "/api/shared/chat", body, timeout=180)

        results = []
        for n in (1, 2):
            if n == 2:
                wait_for(lambda: route_for(), 90, "rotated donor route", 1)
            t0 = time.time()
            st, body = chat()
            if st != 200:
                raise RuntimeError(f"chat {n} -> {st} {str(body)[:400]}")
            reply = tok.detokenize(body.get("outputTokens") or [])
            results.append({"session": body.get("sessionId"), "lease": body.get("leaseId"),
                            "reply": reply, "seconds": round(time.time() - t0, 1)})
            log(f"chat {n}: {reply!r}")
        checks["shared_chat_completed"] = all(r["reply"] for r in results)
        checks["canary_echoed_by_real_model"] = canary in results[0]["reply"]
        checks["fresh_session_and_lease_per_conversation"] = (
            results[0]["session"] != results[1]["session"] and results[0]["lease"] != results[1]["lease"])
        report["chat_seconds"] = [r["seconds"] for r in results]
        reply_texts = [r["reply"].strip() for r in results if r["reply"].strip()]

        # Fail closed: relay TLS unusable for the requester, tracker via tunnel.
        requester.stop()
        lport = free_port()
        tunnel = subprocess.Popen(["ssh", "-o", "BatchMode=yes", "-N", "-L",
                                   f"127.0.0.1:{lport}:{a.relay_host_tracker}", a.relay_ssh])
        bogus_dir = os.path.join(work, "bogus-ca")
        os.makedirs(bogus_dir, exist_ok=True)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
                        "-nodes", "-days", "1", "-subj", "/CN=qm-p4-bogus-root",
                        "-keyout", os.path.join(bogus_dir, "k.pem"), "-out", os.path.join(bogus_dir, "ca.pem")],
                       check=True, capture_output=True)
        wait_for(lambda: http_json("GET", f"http://127.0.0.1:{lport}/healthz", timeout=2)[0] == 200, 20, "tracker tunnel")
        wait_for(lambda: route_for(), 90, "donor route before fail-closed", 1)
        requester = LocalDaemon(work, "requester", a.bin_dir, f"http://127.0.0.1:{lport}",
                                {"SSL_CERT_FILE": os.path.join(bogus_dir, "ca.pem"), "SSL_CERT_DIR": bogus_dir},
                                extra_args=lab.requester_args())
        requester.enable_shared_requester()
        fail_from = time.time()
        st, body = chat()
        checks["relay_failure_fails_closed"] = st != 200
        report["fail_closed_status"] = st
        report["fail_closed_message"] = (body.get("error") if isinstance(body, dict) else str(body))[:200]
        report["fail_closed_seconds"] = round(time.time() - fail_from, 1)
        requester.stop()
        requester = None
        tunnel.terminate()
        tunnel = None

        # Stop donor and capture, then analyse headers and sweep for canaries.
        ssh(a.donor_ssh, "sudo systemctl stop qm-p4-donor qm-p4-gov; sleep 1; sudo systemctl stop qm-p4-cap", check=False)
        lines = ssh(a.donor_ssh, f"sudo tcpdump -nn -r {REMOTE_ROOT}/cap/donor.pcap 2>/dev/null", timeout=600).splitlines()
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
        needles = [canary, ",".join(map(str, canary_tokens)), ", ".join(map(str, canary_tokens)), req_node] + reply_texts
        grep_args = " ".join("-e " + json.dumps(n) for n in needles if n)
        donor_hits = ssh(a.donor_ssh, f"""
sudo grep -rIlaF {grep_args} {REMOTE_ROOT} /tmp /var/tmp 2>/dev/null | wc -l
sudo journalctl -u qm-p4-donor -u qm-p4-gov --no-pager -o cat 2>/dev/null | grep -caF {grep_args} || true""").split()
        relay_hits = ssh(a.relay_ssh, f"""
sudo journalctl {relay_units} --since @{started_epoch} --no-pager -o cat 2>/dev/null | grep -caF {grep_args} || true
sudo journalctl {relay_units} --since @{started_epoch} --no-pager -o cat 2>/dev/null | grep -caF {json.dumps(requester_ip)} || true""").split()
        report["sweep"] = {"donor_files_with_needles": int(donor_hits[0]), "donor_journal_lines": int(donor_hits[1]),
                           "relay_journal_lines_with_needles": int(relay_hits[0]),
                           "relay_journal_lines_with_requester_ip": int(relay_hits[1])}
        checks["no_content_or_requester_id_on_donor"] = donor_hits == ["0", "0"]
        checks["no_content_or_requester_ip_in_relay_logs"] = relay_hits == ["0", "0"]
    finally:
        if requester:
            requester.stop()
        if tunnel:
            tunnel.terminate()
        if tok:
            tok.close()
        if not a.keep_donor:
            ssh(a.donor_ssh, f"sudo systemctl stop qm-p4-donor qm-p4-gov qm-p4-cap 2>/dev/null; "
                             f"sudo systemctl reset-failed qm-p4-donor qm-p4-gov qm-p4-cap 2>/dev/null; "
                             f"sudo rm -rf {REMOTE_ROOT} {REMOTE_BIN}", check=False)

    report["passed"] = bool(checks) and all(checks.values())
    print(json.dumps(report, indent=2))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
