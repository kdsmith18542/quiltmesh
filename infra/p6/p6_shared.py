#!/usr/bin/env python3
"""P6 Shared mode assignment lab harness (one machine, no donor config).

Runs one tracker, one TLS relay, one local HTTPS mirror, three automatic chain
donors with different shares and no donor configuration file, one requester
daemon with no model file, and a full-model llama-server for reference replies.
Everything runs on loopback.

Checks (each printed on one line; exit non-zero if any fails):
  - all 36 layers of Qwen3 8B are covered
  - tracker /v0/capacity shows three helping donors
  - every donor's /api/status help state is "helping" with seenAt
  - greedy Shared replies on three prompts equal the full model's replies
  - a second simultaneous chat sees a place in line and then answers
  - killing a donor leaves capacity within 60 seconds
  - no donor directory holds the full model file size on disk

The requester has no model file. Donors download only the tiles their assigned
layer ranges need from the local HTTPS mirror into sparse slice files and
verify each tile. The full model file is used only by the local mirror and the
reference llama-server; it never enters any donor or requester state directory.

Usage:
  python3 infra/p6/p6_shared.py --skippy DIR --model PATH/Qwen3-8B-Q4_K_M.gguf

This script needs the Qwen3 8B Q4_K_M GGUF already on disk; it does not
download models. Tokenizer assets are fetched by the requester daemon from
the manifest's Hugging Face source on first use unless already trusted/cached.
Ask the operator before running: the run uses the CPU heavily for several
minutes. Run under `nice -n 19` (the script lowers its own priority). With
--gpu only one donor uses Vulkan, and the run stops if the GPU reaches 80 C.
"""

import argparse
import hashlib
import http.server
import json
import os
import re
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
MODEL_ID = "qwen3-8b-q4km"
CATALOG = os.path.join(REPO, "daemon", "internal", "catalog", "assets", "qwen3-8b.json")
LAYERS = 36
KV_HEADS = 8
KV_HEAD_DIM = 128
CONTEXT_TOKENS = 4096
OVERHEAD = 512 << 20
MEMORY_STEP = 256 << 20
MAX_REPLY_TOKENS = 8
PROMPTS = [
    "The capital of France is",
    "Name the largest planet in the solar system.",
    "Write one short sentence about the sea.",
]
ROLE_RE = re.compile(
    r"^(?:layer/(\d+)(?:/\d+)?|experts/(\d+)(?:/r?\d+)?|(embed)(?:/\d+)?|(head)(?:/\d+)?)(?:/p\d+)?$"
)


def log(msg):
    print(f"[p6] {msg}", file=sys.stderr, flush=True)


def clean_detail(text):
    return " ".join(str(text).split())


class Checks:
    def __init__(self, report):
        self.report = report

    def add(self, name, ok, detail=""):
        ok = bool(ok)
        detail = clean_detail(detail)
        print(f"{'PASS' if ok else 'FAIL'} {name}: {detail}", flush=True)
        self.report["checks"][name] = {"ok": ok, "detail": detail}
        return ok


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
                return resp.status, json.loads(raw) if raw else None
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


def port_free(port):
    try:
        with socket.socket() as s:
            s.bind(("127.0.0.1", port))
        return True
    except OSError:
        return False


def reserve_port_base(used):
    for base in range(20000, 59990):
        ports = [base, base + 1, base + 2]
        if any(p in used for p in ports):
            continue
        if all(port_free(p) for p in ports):
            used.update(ports)
            return base
    raise RuntimeError("no three consecutive free loopback ports")


def wait_for(pred, timeout, what, interval=0.5):
    end = time.time() + timeout
    last = None
    while time.time() < end:
        try:
            v = pred()
        except Exception as e:  # noqa: BLE001
            last = e
            v = None
        if v:
            return v
        time.sleep(interval)
    suffix = f" ({last})" if last else ""
    raise RuntimeError(f"timed out waiting for {what}{suffix}")


def wait_port(port, timeout=20, tls_ca=None):
    def ok():
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=1):
                pass
        except OSError:
            return False
        if tls_ca is None:
            return True
        ctx = ssl.create_default_context(cafile=tls_ca)
        try:
            with ctx.wrap_socket(socket.create_connection(("127.0.0.1", port), timeout=2),
                                 server_hostname="127.0.0.1"):
                return True
        except OSError:
            return False
    wait_for(ok, timeout, f"loopback port {port}", 0.2)


def read_meminfo_total():
    try:
        for line in open("/proc/meminfo"):
            if line.startswith("MemTotal:"):
                return int(line.split()[1]) * 1024
    except OSError:
        pass
    try:
        return os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
    except (ValueError, OSError):
        return 0


def gpu_info():
    exe = shutil.which("nvidia-smi")
    if not exe:
        return None
    try:
        out = subprocess.run([exe, "--query-gpu=memory.total,temperature.gpu", "--format=csv,noheader,nounits"],
                             capture_output=True, text=True, timeout=10)
    except (OSError, subprocess.SubprocessError):
        return None
    if out.returncode != 0:
        return None
    first = out.stdout.strip().splitlines()[0].split(",")
    return {"vram_bytes": int(float(first[0].strip()) * (1 << 20)),
            "temp_c": float(first[1].strip())}


def gpu_temperature():
    exe = shutil.which("nvidia-smi")
    if not exe:
        return None
    try:
        out = subprocess.run([exe, "--query-gpu=temperature.gpu", "--format=csv,noheader,nounits"],
                             capture_output=True, text=True, timeout=5)
        if out.returncode == 0:
            return float(out.stdout.strip().splitlines()[0])
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    return None


def catalog_model():
    entry = json.load(open(CATALOG))
    m = entry["manifest"]
    file = m["files"][0]
    layer_bytes = [0] * LAYERS
    embed = head = other = 0
    for t in m["tiles"]:
        role = t["role"]
        if role == "header":
            continue
        if role.startswith("other/"):
            other += t["length"]
            continue
        mt = ROLE_RE.match(role)
        if not mt:
            raise RuntimeError(f"unknown tile role {role}")
        if mt.group(3):
            embed += t["length"]
        elif mt.group(4):
            head += t["length"]
        else:
            layer_bytes[int(mt.group(1) or mt.group(2))] += t["length"]
    if any(b == 0 for b in layer_bytes):
        raise RuntimeError("manifest is missing layers")
    tied = head * 64 < embed
    kv_layer = 2 * KV_HEADS * KV_HEAD_DIM * 2 * CONTEXT_TOKENS

    def run_disk(start, end):
        n = sum(layer_bytes[start:end])
        first, last = start == 0, end == LAYERS
        if first or (last and tied):
            n += embed
        if last:
            n += head
        return n

    def run_cost(start, end):
        return run_disk(start, end) + (end - start) * kv_layer + OVERHEAD

    return {
        "entry": entry, "sha256": file["sha256"], "size": file["size"],
        "embed": embed, "head": head, "other": other, "tied": tied,
        "run_disk": run_disk, "run_cost": run_cost, "whole_cost": run_cost(0, LAYERS),
    }


def make_memory_caps(model):
    caps = []
    for frac in (0.38, 0.56, 0.75):
        raw = int(model["whole_cost"] * frac)
        cap = ((raw + MEMORY_STEP - 1) // MEMORY_STEP) * MEMORY_STEP
        if caps and cap <= caps[-1]:
            cap = caps[-1] + MEMORY_STEP
        caps.append(cap)
    if caps[-1] >= model["whole_cost"]:
        raise RuntimeError("memory caps would allow a whole model")
    return caps


def share_for_cap(cap, total, minimum=0):
    if total <= 0:
        raise RuntimeError("machine memory size could not be measured")
    pct = max(1, (cap * 100 + total - 1) // total)
    while int(total * pct / 100.0) < cap:
        pct += 1
    pct = max(pct, minimum)
    if pct > 100:
        raise RuntimeError(f"cannot give a donor {cap >> 20} MiB of {total >> 20} MiB")
    return pct


def write_private(path, text):
    os.makedirs(os.path.dirname(path), mode=0o700, exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        f.write(text)
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)


def verify_model(path):
    info = catalog_model()
    st = os.stat(path)
    if st.st_size != info["size"]:
        raise RuntimeError(f"model size {st.st_size} != manifest {info['size']}")
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(8 << 20), b""):
            h.update(chunk)
    if h.hexdigest() != info["sha256"]:
        raise RuntimeError("model SHA-256 does not match the manifest")
    return info


def generate_cert(work):
    cert = os.path.join(work, "relay-cert.pem")
    key = os.path.join(work, "relay-key.pem")
    for p in (cert, key):
        if os.path.exists(p):
            os.remove(p)
    subprocess.run([
        "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
        "-nodes", "-days", "1", "-subj", "/CN=qm-p6-local",
        "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost",
        "-keyout", key, "-out", cert,
    ], check=True, capture_output=True)
    os.chmod(key, 0o600)
    os.chmod(cert, 0o600)
    return cert, key


class LocalMirror:
    """HTTPS range mirror of the full model file, so slice downloads are local."""

    def __init__(self, model_path, sha, size, cert, key):
        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _path_ok(self):
                return self.path.split("?", 1)[0] == "/m/" + sha

            def _not_found(self):
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_HEAD(self):
                if not self._path_ok():
                    self._not_found()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(size))
                self.send_header("Accept-Ranges", "bytes")
                self.end_headers()

            def do_GET(self):
                if not self._path_ok():
                    self._not_found()
                    return
                rng = self.headers.get("Range")
                start, end = 0, size - 1
                if rng:
                    m = re.match(r"^bytes=(\d+)-(\d*)$", rng.strip())
                    if not m:
                        self.send_response(416)
                        self.send_header("Content-Length", "0")
                        self.end_headers()
                        return
                    start = int(m.group(1))
                    end = int(m.group(2)) if m.group(2) else size - 1
                    if start > end or end >= size:
                        self.send_response(416)
                        self.send_header("Content-Range", f"bytes */{size}")
                        self.send_header("Content-Length", "0")
                        self.end_headers()
                        return
                length = end - start + 1
                if rng:
                    self.send_response(206)
                    self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
                else:
                    self.send_response(200)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(length))
                self.send_header("Accept-Ranges", "bytes")
                self.end_headers()
                try:
                    with open(model_path, "rb") as f:
                        f.seek(start)
                        left = length
                        while left > 0:
                            chunk = f.read(min(1 << 20, left))
                            if not chunk:
                                break
                            self.wfile.write(chunk)
                            left -= len(chunk)
                except (BrokenPipeError, ConnectionResetError):
                    pass

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.minimum_version = ssl.TLSVersion.TLSv1_3
        ctx.load_cert_chain(cert, key)
        self.httpd.socket = ctx.wrap_socket(self.httpd.socket, server_side=True)
        self.port = self.httpd.server_address[1]
        self.url = f"https://127.0.0.1:{self.port}"
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def close(self):
        try:
            self.httpd.shutdown()
            self.httpd.server_close()
        except Exception:  # noqa: BLE001
            pass


class Processes:
    def __init__(self, work):
        self.work = work
        self.bins = None
        self.procs = []

    def start(self, name, cmd, env=None, log_name=None):
        log_path = os.path.join(self.work, (log_name or name) + ".log")
        logf = open(log_path, "ab")
        p = subprocess.Popen(cmd, stdout=logf, stderr=logf, env=env, start_new_session=True)
        self.procs.append((name, p, logf))
        return p

    @staticmethod
    def stop_proc(p, timeout=5):
        if p is None or p.poll() is not None:
            return
        try:
            os.killpg(p.pid, signal.SIGTERM)
        except OSError:
            pass
        try:
            p.wait(timeout=timeout)
            return
        except subprocess.TimeoutExpired:
            pass
        try:
            os.killpg(p.pid, signal.SIGKILL)
        except OSError:
            pass
        try:
            p.wait(timeout=2)
        except subprocess.TimeoutExpired:
            pass

    def close(self):
        for _, p, logf in reversed(self.procs):
            self.stop_proc(p)
            try:
                logf.close()
            except Exception:  # noqa: BLE001
                pass


def build_bins(bin_dir, work):
    if bin_dir:
        return os.path.abspath(bin_dir)
    out = os.path.join(work, "bin")
    os.makedirs(out, exist_ok=True)
    for name in ("qm-tracker", "qm-relay", "qm-daemon", "qm-governor"):
        log(f"building {name}")
        subprocess.run(["go", "build", "-p", "4", "-trimpath", "-o", os.path.join(out, name),
                        "./cmd/" + name], cwd=os.path.join(REPO, "daemon"), check=True)
    return out


def make_envelope(share_pct, ram_cap, gpu_enabled=False, gpu_cap=0):
    return {
        "v": 0,
        "sharedMode": True,
        "sharePct": share_pct,
        "resources": {
            "cpu": {"enabled": True, "dutyPct": share_pct, "windowMs": 10000, "burstMs": 250},
            "gpu": {"enabled": gpu_enabled, "dutyPct": share_pct if gpu_enabled else 10,
                    "windowMs": 10000, "burstMs": 250,
                    "vramBytes": gpu_cap if gpu_enabled else (1 << 30)},
            "ram": {"enabled": True, "maxBytes": ram_cap},
            "disk": {"enabled": True, "maxBytes": 50 << 30, "maxFreePct": 0},
            "network": {"enabled": False, "upPct": 10, "downPct": 10,
                        "upKbpsOverride": None, "downKbpsOverride": None},
            "uploadBytesMonth": 50 << 30,
        },
        "guards": {"idleOnly": False, "idleThresholdSec": 300, "pauseOnBattery": False,
                   "pauseOnMetered": False, "foregroundEvict": False},
        "leaseMs": 30000,
    }


def requester_envelope():
    env = make_envelope(0, 1 << 30, False, 0)
    env["resources"]["cpu"]["enabled"] = False
    env["resources"]["cpu"]["dutyPct"] = 10
    env["resources"]["ram"]["enabled"] = False
    env["resources"]["disk"]["enabled"] = False
    return env


def start_governor(procs, work, name, envelope):
    gov_dir = os.path.join(work, name + "-gov")
    state_dir = os.path.join(work, name + "-state")
    os.makedirs(gov_dir, mode=0o700, exist_ok=True)
    os.chmod(gov_dir, 0o700)
    os.makedirs(state_dir, mode=0o700, exist_ok=True)
    os.chmod(state_dir, 0o700)
    write_private(os.path.join(gov_dir, "envelope.json"), json.dumps(envelope, indent=2) + "\n")
    port = free_port()
    proc = procs.start(name + "-gov",
                       [os.path.join(procs.bins, "qm-governor"),
                        "-state-dir", gov_dir, "-addr", f"127.0.0.1:{port}"])
    cfg_path = os.path.join(gov_dir, "governor.json")
    cfg = wait_for(lambda: json.load(open(cfg_path)) if os.path.exists(cfg_path) and os.path.getsize(cfg_path) else None,
                   20, f"{name} governor config")
    return {"proc": proc, "state_dir": state_dir, "gov_dir": gov_dir, "cfg_path": cfg_path,
            "url": cfg["url"], "token": cfg["token"]}


def governor_envelope(gov):
    st, body = http_json("GET", gov["url"] + "/v1/envelope",
                         headers={"Authorization": "Bearer " + gov["token"]}, timeout=10)
    return body if st == 200 and isinstance(body, dict) else None


def daemon_config(state_dir):
    path = os.path.join(state_dir, "daemon.json")
    try:
        cfg = json.load(open(path))
        return cfg if cfg.get("url") and cfg.get("token") else None
    except (OSError, ValueError):
        return None


def daemon_api(daemon, method, path, body=None, timeout=30):
    return http_json(method, daemon["url"] + path, body,
                     {"Authorization": "Bearer " + daemon["token"]}, timeout=timeout)


def start_daemon(procs, name, state_dir, gov_cfg, tracker_urls, extra, env=None):
    trackers = [arg for url in tracker_urls for arg in ("-tracker", url)]
    proc = procs.start(name, [
        os.path.join(procs.bins, "qm-daemon"),
        "-state-dir", state_dir, "-addr", "127.0.0.1:0",
        "-sidecar", os.path.join(procs.work, "no-sidecar"),
        "-requests-url", "", "-governor-config", gov_cfg, *trackers,
        "-assume-idle", "-local-gpu", "off", *extra,
    ], env=env)
    cfg = wait_for(lambda: daemon_config(state_dir), 20, f"{name} daemon config")
    info = {"name": name, "url": cfg["url"], "token": cfg["token"], "proc": proc, "state_dir": state_dir}
    wait_for(lambda: daemon_api(info, "GET", "/api/status")[0] == 200, 20, f"{name} daemon health")
    return info


def start_donor(procs, work, skippy_dir, tracker_urls, relay_url, backup_url, cert, mirror_url,
                index, share_pct, ram_cap, gpu_enabled, gpu_cap, used_ports):
    name = f"donor{index}"
    gov = start_governor(procs, work, name, make_envelope(share_pct, ram_cap, gpu_enabled, gpu_cap))
    base = reserve_port_base(used_ports)
    denv = dict(os.environ, QUILTMESH_METERED="0", SSL_CERT_FILE=cert)
    extra = [
        "-mirror", mirror_url,
        "-shared-inference", "-shared-relay", relay_url, "-shared-relay", backup_url,
        "-shared-ca-cert", cert,
        "-skippy", os.path.join(skippy_dir, "skippy"),
        "-skippy-runtime", os.path.join(skippy_dir, "runtime"),
        "-chain-port-base", str(base),
        "-activity-retention", "0",
    ]
    info = start_daemon(procs, name, gov["state_dir"], gov["cfg_path"], tracker_urls, extra, env=denv)
    info.update({"gov": gov, "share_pct": share_pct, "ram_cap": ram_cap,
                 "gpu_enabled": gpu_enabled, "base": base, "help": None, "status": None})
    return info


def start_requester(procs, work, tracker_urls, relay_url, cert):
    gov = start_governor(procs, work, "requester", requester_envelope())
    extra = [
        "-shared-inference", "-shared-relay", relay_url, "-shared-ca-cert", cert,
        "-activity-retention", "0",
    ]
    info = start_daemon(procs, "requester", gov["state_dir"], gov["cfg_path"], tracker_urls, extra,
                        env=dict(os.environ, QUILTMESH_METERED="0"))
    info["gov"] = gov
    return info


def enable_shared_requester(requester):
    """Mirror the governor envelope into the daemon store through its native path."""
    for path, body in (("/api/idle", {"idleSeconds": 600}), ("/api/power", {"onBattery": False})):
        st, resp = daemon_api(requester, "PUT", path, body)
        if st != 200:
            raise RuntimeError(f"requester {path} -> {st} {str(resp)[:200]}")
    token_file = os.path.join(requester["gov"]["gov_dir"], "native-approval.token")
    native = open(token_file).read().strip()
    st, env = daemon_api(requester, "GET", "/api/governor")
    if st != 200 or not isinstance(env, dict):
        raise RuntimeError(f"requester governor -> {st} {str(env)[:200]}")
    st, resp = http_json("PUT", requester["url"] + "/api/governor/native", env,
                         {"Authorization": "Bearer " + requester["token"],
                          "X-QM-Native-Approval": native})
    if st != 200:
        raise RuntimeError(f"requester native Shared enable -> {st} {str(resp)[:200]}")
    st, status = daemon_api(requester, "GET", "/api/status")
    sharing = (status or {}).get("sharing") or {}
    if st != 200 or not sharing.get("sharedMode"):
        raise RuntimeError("requester Shared mode was not enabled in its store")


def capacity(tracker_url):
    st, body = http_json("GET", tracker_url + "/v0/capacity", timeout=10)
    if st != 200 or not isinstance(body, dict):
        return None
    return body


def relays_in_use(tracker_url, manifest):
    st, body = http_json("GET", tracker_url + "/v0/routes?man=" + urllib.parse.quote(manifest), timeout=10)
    if st != 200 or not isinstance(body, dict):
        return []
    return sorted((r.get("hint") or r).get("relay_url") for r in body.get("routes") or [])


def help_range(h):
    start = h.get("layerStart") or 0
    end = h.get("layerEnd")
    if not isinstance(start, int) or not isinstance(end, int):
        return None
    return max(0, start), min(LAYERS, end)


def donor_status(donor):
    st, body = daemon_api(donor, "GET", "/api/status", timeout=10)
    if st != 200 or not isinstance(body, dict):
        return None
    return body


def donor_help(donor):
    body = donor_status(donor)
    return (body or {}).get("help") or {}


def model_capacity(cap):
    for m in (cap or {}).get("models", []):
        if m.get("layers") == LAYERS:
            return m
    return None


class LlamaReference:
    def __init__(self, url, proc=None):
        self.url = url
        self.proc = proc

    def reply(self, prompt):
        body = {
            "messages": [{"role": "user", "content": prompt}],
            "max_tokens": MAX_REPLY_TOKENS, "temperature": 0, "top_k": 1, "seed": 7,
            "stream": False, "chat_template_kwargs": {"enable_thinking": False},
        }
        st, resp = http_json("POST", self.url + "/v1/chat/completions", body, timeout=300)
        if st != 200 or not isinstance(resp, dict):
            raise RuntimeError(f"reference chat failed: {st} {str(resp)[:300]}")
        msg = resp["choices"][0]["message"]
        content = msg.get("content") or ""
        reasoning = msg.get("reasoning_content") or ""
        return content, (resp.get("usage") or {}).get("completion_tokens"), reasoning


def start_reference(procs, llama, model):
    port = free_port()
    proc = procs.start("reference-llama", [
        llama, "-m", model, "--host", "127.0.0.1", "--port", str(port),
        "-c", "4096", "-ngl", "0", "--no-webui", "--jinja",
    ])

    def healthy():
        if proc.poll() is not None:
            raise RuntimeError("reference llama-server exited")
        try:
            return http_json("GET", f"http://127.0.0.1:{port}/health", timeout=2)[0] == 200
        except OSError:
            return False
    wait_for(healthy, 180, "reference llama-server")
    return LlamaReference(f"http://127.0.0.1:{port}", proc)


def stream_shared_chat(requester, prompt, on_event=None, timeout=900):
    body = {
        "messages": [{"role": "user", "content": prompt}],
        "maxTokens": MAX_REPLY_TOKENS, "maxContext": 4096, "deadlineMs": 600000,
        "sampling": {"temperatureMilli": 0, "topPMilli": 1000, "topK": 1, "seed": 7},
        "stream": True,
    }
    data = json.dumps(body).encode()
    req = urllib.request.Request(
        requester["url"] + f"/api/models/{MODEL_ID}/shared-chat", data=data, method="POST")
    req.add_header("Authorization", "Bearer " + requester["token"])
    req.add_header("Content-Type", "application/json")
    start = time.monotonic()
    events = []
    reply = ""
    error = None
    first_delta = None
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        for raw in resp:
            line = raw.decode("utf-8", errors="replace").strip()
            if not line.startswith("data:"):
                continue
            payload = line[5:].strip()
            if not payload:
                continue
            try:
                ev = json.loads(payload)
            except ValueError:
                continue
            at = time.monotonic() - start
            events.append((at, ev))
            if on_event:
                on_event(ev)
            if "error" in ev and error is None:
                error = ev
            if "delta" in ev:
                if first_delta is None:
                    first_delta = at
                reply += ev["delta"]
    return {
        "reply": reply, "events": events, "error": error,
        "total_s": round(time.monotonic() - start, 3),
        "first_delta_s": round(first_delta, 3) if first_delta is not None else None,
    }


def allocated_bytes(root):
    total = 0
    for dirpath, _, files in os.walk(root):
        for name in files:
            try:
                st = os.stat(os.path.join(dirpath, name))
            except OSError:
                continue
            total += st.st_blocks * 512
    return total


def donor_slice_info(state_dir, model_size):
    found = []
    slices = os.path.join(state_dir, "slices")
    for dirpath, _, files in os.walk(slices):
        for name in files:
            path = os.path.join(dirpath, name)
            try:
                st = os.stat(path)
            except OSError:
                continue
            if st.st_size == model_size:
                found.append((path, st.st_blocks * 512))
    return found


class TempMonitor(threading.Thread):
    def __init__(self, on_hot):
        super().__init__(daemon=True)
        self.on_hot = on_hot
        self.stop_event = threading.Event()
        self.max_temp = None
        self.hot = False

    def run(self):
        while not self.stop_event.wait(2.0):
            t = gpu_temperature()
            if t is None:
                continue
            self.max_temp = t if self.max_temp is None else max(self.max_temp, t)
            if t > 80 and not self.hot:
                self.hot = True
                self.on_hot()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--skippy", required=True, help="CPU Skippy install directory (skippy binary and runtime/)")
    ap.add_argument("--skippy-gpu", default=None, help="Vulkan Skippy install directory for --gpu")
    ap.add_argument("--model", default=None, help="full Qwen3 8B Q4_K_M GGUF (or set QUILTMESH_QWEN3_8B)")
    ap.add_argument("--llama", default=None, help="llama-server path (default: PATH or QUILTMESH_LLAMA_SERVER)")
    ap.add_argument("--work", default=None, help="work directory for state and logs")
    ap.add_argument("--bin-dir", default=None, help="prebuilt daemon binaries; omitted builds them into work/bin")
    ap.add_argument("--gpu", action="store_true", help="run one donor on Vulkan and stop if it reaches 80 C")
    a = ap.parse_args()

    try:
        os.nice(19)
    except (AttributeError, OSError):
        pass

    skippy_dir = os.path.abspath(a.skippy)
    if not os.path.isfile(os.path.join(skippy_dir, "skippy")) or \
            not os.path.isdir(os.path.join(skippy_dir, "runtime")):
        print("FAIL setup: --skippy must contain skippy and runtime/", flush=True)
        return 1
    skippy_gpu_dir = os.path.abspath(a.skippy_gpu) if a.skippy_gpu else None
    if a.gpu:
        if not skippy_gpu_dir or not os.path.isfile(os.path.join(skippy_gpu_dir, "skippy")) or \
                not os.path.isdir(os.path.join(skippy_gpu_dir, "runtime")):
            print("FAIL setup: --gpu needs --skippy-gpu pointing at the Vulkan Skippy install", flush=True)
            return 1
    model_path = a.model or os.environ.get("QUILTMESH_QWEN3_8B") or os.path.join(
        REPO, "models", "Qwen3-8B-Q4_K_M.gguf")
    if not os.path.isfile(model_path):
        print("FAIL setup: Qwen3 8B GGUF not found; pass --model PATH (not downloaded automatically)", flush=True)
        return 1
    llama = a.llama or os.environ.get("QUILTMESH_LLAMA_SERVER") or shutil.which("llama-server")
    if not llama or not os.path.isfile(llama):
        print("FAIL setup: llama-server not found; pass --llama PATH", flush=True)
        return 1

    work = os.path.abspath(a.work or tempfile.mkdtemp(prefix="qm-p6-"))
    os.makedirs(work, mode=0o700, exist_ok=True)
    report = {"test": "p6 shared mode assignment lab",
              "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "checks": {}}
    checks = Checks(report)
    procs = Processes(work)
    mirror = None
    monitor = None
    gpu_hot = threading.Event()
    try:
        info = verify_model(model_path)
        report["model"] = {"layers": LAYERS, "size": info["size"]}
        free = shutil.disk_usage(work).free
        if free < info["size"] * 2:
            raise RuntimeError(f"work filesystem has only {free >> 30} GiB free; need room for slices")
        log(f"work dir {work}")
        procs.bins = build_bins(a.bin_dir, work)
        report["binaries"] = "given" if a.bin_dir else "built"
        cert, key = generate_cert(work)
        mirror = LocalMirror(model_path, info["sha256"], info["size"], cert, key)

        def start_tracker(name, port):
            proc = procs.start(name, [os.path.join(procs.bins, "qm-tracker"),
                                      "-addr", f"127.0.0.1:{port}"])
            url = f"http://127.0.0.1:{port}"
            wait_for(lambda: http_json("GET", url + "/healthz", timeout=2)[0] == 200, 20, name)
            return proc, url

        tracker_port = free_port()
        tracker_proc, tracker_url = start_tracker("tracker", tracker_port)
        spare_tracker_url = start_tracker("tracker-spare", free_port())[1]

        def start_relay(name, port):
            proc = procs.start(name, [
                os.path.join(procs.bins, "qm-relay"), "-addr", f"127.0.0.1:{port}",
                "-tls-cert", cert, "-tls-key", key,
            ])
            wait_port(port, 20, tls_ca=cert)
            return proc

        relay_port, backup_port = free_port(), free_port()
        relay_proc = start_relay("relay", relay_port)
        start_relay("relay-backup", backup_port)
        relay_url = f"https://127.0.0.1:{relay_port}"
        backup_url = f"https://127.0.0.1:{backup_port}"

        # Full-model greedy reference replies, then release the reference server.
        ref = start_reference(procs, llama, model_path)
        references = []
        for prompt in PROMPTS:
            content, toks, reasoning = ref.reply(prompt)
            if reasoning:
                raise RuntimeError("reference llama-server returned reasoning with thinking disabled")
            references.append({"prompt": prompt, "reply": content, "tokens": toks})
        procs.stop_proc(ref.proc)
        report["references"] = references
        log("reference replies ready")

        # Three distinct shares; effective RAM ceilings are the three caps.
        ram_total = read_meminfo_total()
        caps = make_memory_caps(info)
        gpu = gpu_info() if a.gpu else None
        if a.gpu and not gpu:
            raise RuntimeError("--gpu needs nvidia-smi and a visible GPU")
        shares = []
        for i, cap in enumerate(caps):
            pct = share_for_cap(cap, ram_total)
            if a.gpu and i == 0:
                pct = share_for_cap(cap, gpu["vram_bytes"], minimum=pct)
            shares.append(pct)
        for i in range(1, len(shares)):
            if shares[i] <= shares[i - 1]:
                shares[i] = shares[i - 1] + 1
        if len(set(shares)) != 3 or max(shares) > 100:
            raise RuntimeError(f"could not choose three distinct shares from {shares}")
        report["shares"] = shares
        report["memory_caps_mib"] = [c >> 20 for c in caps]

        # Donors, started in order, with no donor configuration file.
        used_ports = set()
        donors = []
        for i in range(3):
            gpu_on = bool(a.gpu and i == 0)
            donor = start_donor(procs, work, skippy_gpu_dir if gpu_on else skippy_dir,
                                [tracker_url, spare_tracker_url], relay_url, backup_url, cert, mirror.url,
                                i, shares[i], caps[i], gpu_on, caps[i] if gpu_on else 0, used_ports)
            donors.append(donor)
            log(f"started donor{i} share {shares[i]}% ram cap {caps[i] >> 20} MiB"
                + (" (Vulkan)" if gpu_on else ""))
            wait_for(lambda d=donor: donor_help(d).get("state") in ("helping", "fetching", "unseen"),
                     180, f"donor{i} assignment")

        if a.gpu:
            def hot():
                gpu_hot.set()
                log("GPU reached 80 C; stopping the GPU donor")
                for d in donors:
                    if d.get("gpu_enabled"):
                        Processes.stop_proc(d["proc"])
            monitor = TempMonitor(hot)
            monitor.start()

        def all_helping():
            if gpu_hot.is_set():
                return "hot"
            for d in donors:
                h = donor_help(d)
                if h.get("state") != "helping" or not h.get("seenAt"):
                    return False
            cap = capacity(tracker_url)
            m = model_capacity(cap)
            return bool(m and m.get("covered") == LAYERS and (cap.get("donors") or {}).get("helping") == 3)

        try:
            wait_for(all_helping, 240, "three helping donors and full layer coverage", 1)
        except RuntimeError:
            pass
        if gpu_hot.is_set():
            raise RuntimeError("GPU temperature limit reached")
        if not all_helping():
            raise RuntimeError("donors did not all become helping with full layer coverage")

        for d in donors:
            d["help"] = donor_help(d)
            d["status"] = donor_status(d)
            d["gov_env"] = governor_envelope(d["gov"])
        cap = capacity(tracker_url) or {}
        m = model_capacity(cap) or {}
        donors_cap = cap.get("donors") or {}
        checks.add("all_36_layers_covered", m.get("covered") == LAYERS,
                   f"layers={m.get('layers')} covered={m.get('covered')} needed={m.get('needed')}")
        checks.add("capacity_three_helping", donors_cap.get("helping") == 3,
                   f"helping={donors_cap.get('helping')} busy={donors_cap.get('busy')} "
                   f"fetching={donors_cap.get('fetching')} waiting={donors_cap.get('waiting')}")

        helps = [d.get("help") or {} for d in donors]
        seen_ok = all(h.get("state") == "helping" and h.get("seenAt") for h in helps)
        gov_shares = [((d.get("gov_env") or {}).get("sharePct")) for d in donors]
        distinct = len(set(gov_shares)) == 3 and None not in gov_shares
        ranges = [f"{help_range(h)[0]}-{help_range(h)[1]}" if help_range(h) else "None" for h in helps]
        checks.add("donors_helping_and_seen", seen_ok and distinct,
                   f"states={[h.get('state') for h in helps]} seen={[bool(h.get('seenAt')) for h in helps]} "
                   f"shares={gov_shares} ranges={ranges}")

        # Slices must be sparse and smaller on disk than the full model file.
        disk_rows = []
        disk_ok = True
        for d in donors:
            total = allocated_bytes(d["state_dir"])
            slices = donor_slice_info(d["state_dir"], info["size"])
            if not slices or total >= info["size"]:
                disk_ok = False
            disk_rows.append({"name": d["name"], "allocated_bytes": total,
                              "slice_allocated": sum(x[1] for x in slices), "slices": len(slices)})
        report["donor_disk"] = disk_rows
        checks.add("no_donor_holds_full_model_on_disk", disk_ok,
                   ", ".join(f"{r['name']} allocated={r['allocated_bytes'] >> 20}MiB" for r in disk_rows)
                   + f" full={info['size'] >> 20}MiB")

        # Requester with no model file and Shared mode on (share 0).
        requester = start_requester(procs, work, [tracker_url, spare_tracker_url], relay_url, cert)
        enable_shared_requester(requester)
        models_dir = os.path.join(requester["state_dir"], "models")
        report["requester_model_files"] = os.path.isdir(models_dir) and len(os.listdir(models_dir)) > 0

        # Sequential greedy chats on three prompts, streaming; compare to full model.
        chat_rows = []
        replies_match = True
        stream_ok = True
        for i, ref_row in enumerate(references):
            if gpu_hot.is_set():
                raise RuntimeError("GPU temperature limit reached")
            res = stream_shared_chat(requester, ref_row["prompt"])
            events = res["events"]
            done = any(ev.get("done") for _, ev in events)
            if res["error"] or res["reply"] != ref_row["reply"] or not done:
                replies_match = False
            if not done or any("error" in ev for _, ev in events):
                stream_ok = False
            decode_s = None
            tok_s = None
            if res["first_delta_s"] is not None and ref_row["tokens"]:
                decode_s = max(0.001, res["total_s"] - res["first_delta_s"])
                tok_s = round(ref_row["tokens"] / decode_s, 3)
            chat_rows.append({
                "prompt_idx": i, "reply": res["reply"], "total_s": res["total_s"],
                "first_delta_s": res["first_delta_s"], "decode_tok_s": tok_s,
                "error": res["error"],
            })
        checks.add("greedy_replies_match_full_model", replies_match and stream_ok,
                   f"matched={sum(1 for i, r in enumerate(chat_rows) if r['reply'] == references[i]['reply'])}/3 "
                   f"stream_ok={stream_ok} ttft_s={[r['first_delta_s'] for r in chat_rows]} "
                   f"total_s={[r['total_s'] for r in chat_rows]} tok_s={[r['decode_tok_s'] for r in chat_rows]}")
        report["chat_rows"] = chat_rows

        # A second simultaneous chat must see a place in line and then answer.
        if gpu_hot.is_set():
            raise RuntimeError("GPU temperature limit reached")
        first_route = threading.Event()

        def on_a(ev):
            if ev.get("connecting") or "delta" in ev:
                first_route.set()

        holder = {}

        def run_a():
            holder["a"] = stream_shared_chat(requester, PROMPTS[0], on_event=on_a)

        def run_b():
            holder["b"] = stream_shared_chat(requester, PROMPTS[1])

        ta = threading.Thread(target=run_a, daemon=True)
        ta.start()
        wait_for(lambda: first_route.is_set(), 180, "first simultaneous chat route")
        tb = threading.Thread(target=run_b, daemon=True)
        tb.start()
        ta.join(timeout=900)
        tb.join(timeout=900)
        if ta.is_alive() or tb.is_alive():
            raise RuntimeError("simultaneous chats did not finish")
        ra, rb = holder.get("a"), holder.get("b")
        wait_positions = []
        if rb:
            for _, ev in rb["events"]:
                if "waiting" in ev:
                    wait_positions.append(ev["waiting"].get("position"))
        sim_ok = bool(
            ra and rb and not ra["error"] and not rb["error"]
            and ra["reply"] == references[0]["reply"] and rb["reply"] == references[1]["reply"]
            and any(isinstance(p, int) and p > 0 for p in wait_positions)
            and any(ev.get("done") for _, ev in rb["events"])
        )
        checks.add("simultaneous_chat_waits_then_answers", sim_ok,
                   f"waiting_positions={wait_positions} "
                   f"a_total_s={ra['total_s'] if ra else None} b_total_s={rb['total_s'] if rb else None} "
                   f"a_match={bool(ra and ra['reply'] == references[0]['reply'])} "
                   f"b_match={bool(rb and rb['reply'] == references[1]['reply'])}")
        report["simultaneous"] = {
            "waiting_positions": wait_positions,
            "a_total_s": ra["total_s"] if ra else None,
            "b_total_s": rb["total_s"] if rb else None,
        }

        # Let every donor settle back to listed/helping before the kill test.
        def all_helping_again():
            cap = capacity(tracker_url) or {}
            m = model_capacity(cap) or {}
            return (cap.get("donors") or {}).get("helping") == 3 and m.get("covered") == LAYERS
        try:
            wait_for(all_helping_again, 60, "donors to settle back to helping", 1)
        except RuntimeError:
            pass

        # Stop the first relay: donors must gather on the backup and serve there,
        # then return once the first one is back.
        manifest = (model_capacity(capacity(tracker_url)) or {}).get("manifest") or ""

        def move_and_ask(url, limit):
            began = time.monotonic()
            wait_for(lambda: relays_in_use(tracker_url, manifest) == [url] * 3, limit,
                     "donors to change relay", 0.5)
            took = round(time.monotonic() - began, 1)
            res = stream_shared_chat(requester, references[0]["prompt"])
            return took, not res["error"] and res["reply"] == references[0]["reply"], res["error"]

        for name, url, limit in (("relay_down_moves_to_backup", backup_url, 60),
                                 ("relay_back_donors_return", relay_url, 90)):
            if url == backup_url:
                procs.stop_proc(relay_proc)
            else:
                start_relay("relay-again", relay_port)
            try:
                took, matched, err = move_and_ask(url, limit)
                checks.add(name, matched, f"moved_s={took} reply_matches={matched} error={err}")
            except RuntimeError as exc:
                checks.add(name, False,
                           f"{exc} relays={relays_in_use(tracker_url, manifest)}")
        try:
            wait_for(all_helping_again, 60, "donors to settle back to helping", 1)
        except RuntimeError:
            pass

        # Stop the first tracker: the second plans the chain. Then start it again
        # and ask before the donors are listed on it.
        for name in ("tracker_down_second_answers", "tracker_restarted_second_answers"):
            if name == "tracker_down_second_answers":
                procs.stop_proc(tracker_proc)
            else:
                start_tracker("tracker-again", tracker_port)
            wait_for(lambda: (((capacity(spare_tracker_url) or {}).get("donors") or {}).get("helping") == 3),
                     60, "donors on the second tracker", 0.5)
            res = stream_shared_chat(requester, references[0]["prompt"])
            checks.add(name, not res["error"] and res["reply"] == references[0]["reply"],
                       f"ttft_s={res['first_delta_s']} error={res['error']}")
        try:
            wait_for(all_helping_again, 90, "donors to be listed on the first tracker again", 1)
        except RuntimeError as exc:
            checks.add("donors_listed_on_the_first_tracker_again", False, str(exc))
        else:
            checks.add("donors_listed_on_the_first_tracker_again", True)

        # Kill a donor that holds a unique layer when possible, then watch capacity.
        coverage = [0] * LAYERS
        for h in helps:
            span = help_range(h)
            if span:
                for layer in range(span[0], span[1]):
                    coverage[layer] += 1
        victim_idx = 0
        victim_unique = False
        for i, h in enumerate(helps):
            span = help_range(h)
            if span and any(coverage[layer] == 1 for layer in range(span[0], span[1])):
                victim_idx, victim_unique = i, True
                break
        victim = donors[victim_idx]
        kill_at = time.monotonic()
        try:
            os.kill(victim["proc"].pid, signal.SIGKILL)
        except OSError:
            pass
        try:
            victim["proc"].wait(timeout=5)
        except subprocess.TimeoutExpired:
            pass
        changed_at = None
        changed_detail = ""
        deadline = kill_at + 62
        while time.monotonic() < deadline:
            cap = capacity(tracker_url) or {}
            mc = model_capacity(cap) or {}
            dcap = cap.get("donors") or {}
            helping = dcap.get("helping")
            covered = mc.get("covered")
            changed = helping is not None and helping <= 2 and (not victim_unique or (covered is not None and covered < LAYERS))
            if changed:
                changed_at = time.monotonic() - kill_at
                changed_detail = f"helping={helping} covered={covered} needed={mc.get('needed')}"
                break
            time.sleep(1.0)
        checks.add("killed_donor_capacity_within_60s",
                   changed_at is not None and changed_at <= 60.0,
                   (f"donor{victim_idx} unique_layer={victim_unique} observed_s={round(changed_at, 1)} {changed_detail}"
                    if changed_at is not None else
                    f"donor{victim_idx} no capacity change within 62 s"))

        if a.gpu and monitor:
            report["gpu_max_temp_c"] = monitor.max_temp
            checks.add("gpu_temperature_below_80", not gpu_hot.is_set(),
                       f"max={monitor.max_temp} C")

        report["finished"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        report["passed"] = all(c["ok"] for c in report["checks"].values())
        out = os.path.join(work, "p6-report.json")
        with open(out, "w") as f:
            json.dump(report, f, indent=2)
        log("report: " + out)
        return 0 if report["passed"] else 1
    except Exception as e:  # noqa: BLE001
        print("FAIL setup: " + clean_detail(e), flush=True)
        report["error"] = clean_detail(e)
        report["finished"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        try:
            with open(os.path.join(work, "p6-report.json"), "w") as f:
                json.dump(report, f, indent=2)
        except OSError:
            pass
        return 1
    finally:
        if monitor:
            monitor.stop_event.set()
        if mirror:
            mirror.close()
        procs.close()


if __name__ == "__main__":
    sys.exit(main())
