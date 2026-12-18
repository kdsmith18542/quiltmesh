"""Per-token overhead of the daemon proxy vs talking to llama-server directly.
usage: python3 lab/latency.py <state dir> <llama key env file or ''> [runs]"""
import json, socket, sys, time, http.client

state, runs = sys.argv[1], int(sys.argv[2]) if len(sys.argv) > 2 else 5
d = json.load(open(f"{state}/daemon.json"))
host, port = d["url"].split("//")[1].split(":")
body = json.dumps({"messages": [{"role": "user", "content": "Count from 1 to 200, one number per line."}],
                   "max_tokens": 200, "temperature": 0, "stream": True, "ignore_eos": True})

class UnixConn(http.client.HTTPConnection):
    def __init__(self, path): super().__init__("llama"); self.path_ = path
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX); self.sock.connect(self.path_)

def run(conn, headers):
    t0 = time.perf_counter(); conn.request("POST", "/v1/chat/completions", body, headers)
    r = conn.getresponse(); times = []; buf = b""
    while True:
        line = r.fp.readline()
        if not line: break
        if b"[DONE]" in line: break
        if line.startswith(b"data: "):
            times.append(time.perf_counter())
    conn.close()
    gaps = [b - a for a, b in zip(times, times[1:])]
    return times[0] - t0, sum(gaps) / len(gaps), len(times)

key = open(f"{state}/llama.key").read().strip()
res = {"direct": [], "proxy": []}
for i in range(runs):
    res["direct"].append(run(UnixConn(d["llama_socket"]), {"Content-Type": "application/json", "Authorization": "Bearer " + key}))
    res["proxy"].append(run(http.client.HTTPConnection(host, int(port)),
        {"Content-Type": "application/json", "Authorization": "Bearer " + d["token"], "Origin": "tauri://localhost"}))
for k, v in res.items():
    ft = sorted(x[0] for x in v)[len(v)//2]; g = sorted(x[1] for x in v)[len(v)//2]
    print(f"{k:6s} first chunk {ft*1000:7.1f} ms  per token {g*1000:6.2f} ms  ({v[0][2]} chunks)  median of {runs}")
dg = sorted(x[1] for x in res['proxy'])[runs//2] - sorted(x[1] for x in res['direct'])[runs//2]
print(f"proxy overhead per token: {dg*1000:+.3f} ms")
