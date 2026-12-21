#!/usr/bin/env python3
"""Cross-host P5 (padding / fixed-cadence metadata) measurement.

Topology as P4: requester daemon here, real donor (qm-daemon + qm-governor +
llama-server) on another host over SSH, public relay between them, routes
from the given tracker.

The donor captures headers only (-s 96) of its port-443 traffic, plus the TLS
ClientHello packets so relay and tracker connections can be told apart by
server name (both may share an address). For a matrix of conversations
(prompt length x output limit) it groups the relay traffic into bursts and
reports what an on-path observer of the donor, or the relay, sees:

  1. Prompts of different lengths in the same wire bucket give the same
     burst sizes; a prompt in a larger bucket gives a larger input burst.
  2. Output frames leave the donor on a fixed cadence (as 09 §6 specifies).
  3. What still varies (frame counts, durations) is recorded as residual
     leakage.

The report holds no addresses or host names. Host names, SSH aliases and
paths are arguments. Stdlib only.
"""

import argparse
import json
import os
import re
import statistics
import sys
import tempfile
import time
from urllib.parse import urlparse

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "p4"))
if os.environ.get("QM_P4_DIR"):
    sys.path.insert(0, os.environ["QM_P4_DIR"])
import p4_crosshost as p4  # noqa: E402

REMOTE_ROOT = "/var/lib/qm-lab-p5"
REMOTE_BIN = "/opt/qm-lab/p5"
UNITS = "qm-p5-donor qm-p5-gov qm-p5-cap qm-p5-hs"

# (name, prompt tokens, output limit). 60 and 140 tokens both land in the
# 1024-byte wire bucket at 3-5 CBOR bytes per token; 400 lands in 4096.
MATRIX = [
    ("p60-o48", 60, 48),
    ("p140-o48", 140, 48),
    ("p400-o48", 400, 48),
    ("p60-o8", 60, 8),
]
BURST_GAP = 0.004  # seconds between packets of one burst
# Bursts at or above this many bytes carry a frame (the smallest wire bucket
# is 256 bytes plus HTTP and TLS overhead); smaller ones are empty long-polls
# and their replies.
FRAME_MIN = 1000
SIZE_TOLERANCE = 8  # bytes: request headers carry session ids of varying length
CADENCE = 0.050  # sharedflow.DefaultBatchCadence
CADENCE_TOLERANCE = 0.010
FIRST_OUTPUT_MAX = 0.3  # seconds from gen_input to the first output frame
FIRST_OUTPUT_SPREAD = 0.15  # seconds between the fastest and slowest first frame


def is_power_of_two(n):
    return n > 0 and n & (n - 1) == 0


FILLER = ("Quilted meshes share spare compute. Each patch is small, padded and "
          "sent on a steady beat so sizes and timing say little. ")


def log(msg):
    print(f"[p5] {msg}", file=sys.stderr, flush=True)


def donor_now(host):
    return float(p4.ssh(host, "date +%s.%N").strip())


PKT = re.compile(r"^(\d+\.\d+) (?:.*? )?IP6? (\S+)\.(\d+) > (\S+)\.(\d+): .*?length (\d+)")
HDR = re.compile(r"^\d+\.\d+ (?:.*? )?IP6? \S+\.(\d+) > \S+\.443:")


def server_names(hex_dump, names):
    """Map donor source port -> role from ClientHello server names."""
    ports, port, buf = {}, None, bytearray()

    def flush():
        if port is None:
            return
        for role, host in names.items():
            if host.encode() in buf:
                ports[port] = role
    for line in hex_dump.splitlines():
        m = HDR.match(line)
        if m:
            flush()
            port, buf = m.group(1), bytearray()
            continue
        if line.startswith("\t0x"):
            buf += bytes.fromhex("".join(line.split(":", 1)[1].split()))
        elif not line.startswith("\t"):
            flush()
            port, buf = None, bytearray()
    flush()
    return ports


def packets(lines):
    out = []
    for line in lines:
        m = PKT.match(line)
        if not m:
            continue
        t, _sa, sp, _da, dp, ln = m.groups()
        ln = int(ln)
        if ln == 0:
            continue
        if dp == "443":
            out.append((float(t), "up", sp, ln))
        elif sp == "443":
            out.append((float(t), "down", dp, ln))
    return out


def bursts(pkts):
    """Consecutive same-direction payload packets closer than BURST_GAP."""
    out = []
    for t, d, port, ln in sorted(pkts):
        if out and out[-1]["dir"] == d and t - out[-1]["end"] < BURST_GAP:
            out[-1]["end"] = t
            out[-1]["bytes"] += ln
            out[-1]["packets"] += 1
        else:
            out.append({"start": t, "end": t, "dir": d, "bytes": ln, "packets": 1})
    return out


def frames(burst_list):
    """Split one conversation into offer, input, outputs and receipt frames.

    Frame-carrying bursts from the relay arrive in protocol order: offer,
    input, receipt. Output frames are the donor's frame bursts between the
    input and the receipt."""
    down = [b for b in burst_list if b["dir"] == "down" and b["bytes"] >= FRAME_MIN]
    if len(down) < 3:
        return None
    offer, inp, receipt = down[0], down[1], down[-1]
    outs = [b for b in burst_list if b["dir"] == "up" and b["bytes"] >= FRAME_MIN
            and inp["t"] < b["t"] < receipt["t"]]
    return {"offer": offer, "input": inp, "outputs": outs, "receipt": receipt}


def analyse(raw, matrix):
    checks, rows = {}, []
    parsed = {name: frames(v) for name, v in raw.items()}
    for m in matrix:
        f = parsed.get(m["name"])
        if not f or not f["outputs"]:
            rows.append({"name": m["name"], "parsed": False})
            continue
        outs = f["outputs"]
        gaps = [round(b["t"] - a["t"], 4) for a, b in zip(outs, outs[1:])]
        rows.append({
            "name": m["name"], "prompt_tokens": m["prompt_tokens"], "output_tokens": m["output_tokens"],
            "input_burst_bytes": f["input"]["bytes"],
            "output_frames": len(outs), "output_frame_bytes": sorted({b["bytes"] for b in outs}),
            "output_gap_ms_median": round(statistics.median(gaps) * 1000, 1) if gaps else None,
            "input_to_first_output_s": round(outs[0]["t"] - f["input"]["t"], 3),
        })
    by = {r["name"]: r for r in rows}
    ok = all(r.get("parsed", True) for r in rows)
    checks["all_conversations_parsed"] = ok
    if not ok:
        return checks, rows
    near = lambda x, y: abs(x - y) <= SIZE_TOLERANCE
    checks["same_prompt_bucket_same_input_size"] = near(by["p60-o48"]["input_burst_bytes"], by["p140-o48"]["input_burst_bytes"])
    checks["larger_prompt_bucket_larger_input"] = (
        by["p400-o48"]["input_burst_bytes"] > by["p140-o48"]["input_burst_bytes"] + SIZE_TOLERANCE)
    sizes = [x for r in rows for x in r["output_frame_bytes"]]
    checks["output_frames_one_size"] = max(sizes) - min(sizes) <= SIZE_TOLERANCE
    gaps = [r["output_gap_ms_median"] for r in rows if r["output_gap_ms_median"] is not None]
    checks["output_frames_fixed_cadence"] = bool(gaps) and all(
        abs(g / 1000 - CADENCE) <= CADENCE_TOLERANCE for g in gaps)
    # The stream ends at a power-of-two frame count.
    checks["output_frames_power_of_two"] = all(is_power_of_two(r["output_frames"]) for r in rows)
    # The first frame leaves as soon as the input arrives, whatever the
    # prompt or output: its delay must not track generation time.
    delays = [r["input_to_first_output_s"] for r in rows]
    checks["first_output_delay_uniform"] = (
        max(delays) < FIRST_OUTPUT_MAX and max(delays) - min(delays) < FIRST_OUTPUT_SPREAD)
    return checks, rows


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--donor-ssh", required=True)
    ap.add_argument("--relay-url", required=True)
    ap.add_argument("--tracker-url", required=True)
    ap.add_argument("--bin-dir", required=True)
    ap.add_argument("--llama", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--donor-llama", required=True, help="llama-server path on the donor host")
    ap.add_argument("--donor-model", required=True, help="model file path on the donor host")
    ap.add_argument("--work", default=None)
    ap.add_argument("--keep-donor", action="store_true")
    ap.add_argument("--analyse", metavar="WORK_DIR", help="re-analyse a finished run's work dir and exit")
    if "--analyse" in sys.argv:
        b = argparse.ArgumentParser()
        b.add_argument("--analyse", required=True)
        w = b.parse_args().analyse
        raw = json.load(open(os.path.join(w, "p5-bursts.json")))
        matrix = json.load(open(os.path.join(w, "p5-matrix.json")))
        checks, rows = analyse(raw, matrix)
        print(json.dumps({"checks": checks, "conversations": rows,
                          "passed": all(checks.values())}, indent=2))
        return 0 if all(checks.values()) else 1
    a = ap.parse_args()

    work = a.work or tempfile.mkdtemp(prefix="qm-p5-")
    os.makedirs(work, exist_ok=True)
    relay_host = urlparse(a.relay_url).hostname
    tracker_host = urlparse(a.tracker_url).hostname
    report = {"test": "08 P5 cross-host", "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
              "matrix": [], "checks": {}}
    tok = requester = None
    windows = []
    try:
        tok = p4.Tokenizer(a.llama, a.model)
        filler = tok.tokenize(FILLER * 40)
        if len(filler) < max(m[1] for m in MATRIX):
            raise RuntimeError("filler too short")

        log("installing donor")
        for b in ("qm-daemon", "qm-governor"):
            p4.subprocess.run(["scp", "-q", "-o", "BatchMode=yes", os.path.join(a.bin_dir, b),
                               f"{a.donor_ssh}:/tmp/{b}.p5"], check=True)
        ticket = "p5-" + p4.secrets.token_hex(16)
        session = "p5-session-" + p4.secrets.token_hex(8)
        state, envelope, donor = p4.donor_files(a.relay_url, ticket, session, a.donor_model)
        p4.ssh(a.donor_ssh, f"""set -e
sudo systemctl stop {UNITS} 2>/dev/null || true
sudo rm -rf {REMOTE_ROOT}
sudo install -d -o root -g root -m 0755 {REMOTE_BIN}
sudo install -o root -g root -m 0755 /tmp/qm-daemon.p5 {REMOTE_BIN}/qm-daemon
sudo install -o root -g root -m 0755 /tmp/qm-governor.p5 {REMOTE_BIN}/qm-governor
rm -f /tmp/qm-daemon.p5 /tmp/qm-governor.p5
sudo install -d -o quiltmesh -g quiltmesh -m 0700 {REMOTE_ROOT} {REMOTE_ROOT}/state {REMOTE_ROOT}/gov
sudo install -d -o root -g root -m 0700 {REMOTE_ROOT}/cap""")
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/state/state.json", json.dumps(state))
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/gov/envelope.json", json.dumps(envelope))
        p4.put_remote(a.donor_ssh, f"{REMOTE_ROOT}/donor.json", json.dumps(donor))
        lab = p4.LabMaintainer(work, a.bin_dir)
        op_args = p4.install_maintainer(a.donor_ssh, REMOTE_ROOT, lab, "p5-donor")
        hs_filter = "tcp dst port 443 and (tcp[((tcp[12]&0xf0)>>2)]=0x16)"
        p4.ssh(a.donor_ssh, f"""set -e
sudo systemd-run --quiet --unit qm-p5-cap tcpdump -i any -nn -s 96 -w {REMOTE_ROOT}/cap/donor.pcap tcp port 443
sudo systemd-run --quiet --unit qm-p5-hs tcpdump -i any -nn -s 1024 -w {REMOTE_ROOT}/cap/hello.pcap '{hs_filter}'
sudo systemd-run --quiet --unit qm-p5-gov --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  {REMOTE_BIN}/qm-governor -state-dir {REMOTE_ROOT}/gov -addr {p4.DONOR_GOV}
for i in $(seq 1 100); do sudo test -s {REMOTE_ROOT}/gov/governor.json && break; sleep 0.1; done
sudo systemd-run --quiet --unit qm-p5-donor --uid quiltmesh --gid quiltmesh -p ProtectHome=yes -p PrivateTmp=yes \
  -p Environment=QUILTMESH_METERED=0 \
  {REMOTE_BIN}/qm-daemon -state-dir {REMOTE_ROOT}/state -addr {p4.DONOR_API} -sidecar /nonexistent \
  -requests-url "" -governor-config {REMOTE_ROOT}/gov/governor.json -llama-server {a.donor_llama} \
  -shared-donor-config {REMOTE_ROOT}/donor.json -tracker {a.tracker_url} -assume-idle {op_args}""")

        def route_for(sess=None):
            st, body = p4.http_json("GET", f"{a.tracker_url}/v0/routes?man={p4.MANIFEST}&stage=model")
            if st != 200 or not isinstance(body, dict):
                return None
            for r in body.get("routes") or []:
                raw = json.dumps(r)
                if a.relay_url in raw and (sess is None or sess in raw):
                    return r
            return None

        requester = p4.LocalDaemon(work, "requester", a.bin_dir, a.tracker_url, extra_args=lab.requester_args())
        requester.enable_shared_requester()

        for i, (name, ptoks, maxout) in enumerate(MATRIX):
            p4.wait_for(lambda: route_for(session if i == 0 else None), 120, f"donor route for {name}", 1)
            body = {"manifest": p4.MANIFEST, "templateHash": p4.TEMPLATE, "promptTokens": filler[:ptoks],
                    "maxTokens": maxout, "maxContext": 1024, "deadlineMs": 120000, "stage": "model",
                    "requiredContextLen": 1024, "requiredBatch": 1,
                    "sampling": {"temperatureMilli": 0, "topPMilli": 1000, "topK": 1, "seed": 7}}
            t0 = donor_now(a.donor_ssh)
            w0 = time.time()
            st, resp = requester.api("POST", "/api/shared/chat", body, timeout=180)
            secs = time.time() - w0
            t1 = donor_now(a.donor_ssh)
            if st != 200:
                raise RuntimeError(f"{name} -> {st} {str(resp)[:300]}")
            n_out = len(resp.get("outputTokens") or [])
            windows.append((name, t0, t1))
            report["matrix"].append({"name": name, "prompt_tokens": ptoks, "max_tokens": maxout,
                                     "output_tokens": n_out, "seconds": round(secs, 2)})
            log(f"{name}: {n_out} output tokens in {secs:.1f}s")
            time.sleep(1.0)
        requester.stop()
        requester = None

        p4.ssh(a.donor_ssh, f"sudo systemctl stop qm-p5-donor qm-p5-gov; sleep 1; sudo systemctl stop qm-p5-cap qm-p5-hs",
               check=False)
        lines = p4.ssh(a.donor_ssh, f"sudo tcpdump -tt -nn -r {REMOTE_ROOT}/cap/donor.pcap 2>/dev/null",
                       timeout=600).splitlines()
        hello = p4.ssh(a.donor_ssh, f"sudo tcpdump -tt -nn -x -r {REMOTE_ROOT}/cap/hello.pcap 2>/dev/null",
                       timeout=600)
        # Raw lines hold addresses: kept only in the local work dir for
        # re-analysis, never in the report.
        with open(os.path.join(work, "donor-pkts.txt"), "w") as f:
            f.write("\n".join(lines))
        with open(os.path.join(work, "hello.txt"), "w") as f:
            f.write(hello)
        roles = server_names(hello, {"relay": relay_host, "tracker": tracker_host})
        relay_ports = {p for p, r in roles.items() if r == "relay"}
        all_pkts = packets(lines)
        report["connections"] = {"relay": len(relay_ports),
                                 "tracker": sum(1 for r in roles.values() if r == "tracker"),
                                 "unidentified_with_traffic": len({p for _, _, p, _ in all_pkts} - set(roles))}
        raw = {}
        with open(os.path.join(work, "windows.json"), "w") as f:
            json.dump(windows, f)
        for name, t0, t1 in windows:
            pk = [x for x in all_pkts if x[2] in relay_ports and t0 <= x[0] <= t1 + 0.5]
            bl = bursts(pk)
            base = bl[0]["start"] if bl else t0
            raw[name] = [{"t": round(b["start"] - base, 4), "dur": round(b["end"] - b["start"], 4),
                          "dir": b["dir"], "bytes": b["bytes"], "packets": b["packets"]} for b in bl]
        with open(os.path.join(work, "p5-bursts.json"), "w") as f:
            json.dump(raw, f, indent=1)
        with open(os.path.join(work, "p5-matrix.json"), "w") as f:
            json.dump(report["matrix"], f, indent=1)
        report["checks"], report["conversations"] = analyse(raw, report["matrix"])
        report["burst_counts"] = {n: {"up": sum(1 for b in v if b["dir"] == "up"),
                                      "down": sum(1 for b in v if b["dir"] == "down")} for n, v in raw.items()}
    finally:
        if requester:
            requester.stop()
        if tok:
            tok.close()
        if not a.keep_donor:
            p4.ssh(a.donor_ssh, f"sudo systemctl stop {UNITS} 2>/dev/null; sudo systemctl reset-failed {UNITS} 2>/dev/null; "
                                f"sudo rm -rf {REMOTE_ROOT} {REMOTE_BIN}", check=False)
    report["passed"] = bool(report["checks"]) and all(report["checks"].values())
    print(json.dumps(report, indent=2))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
