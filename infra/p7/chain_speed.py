#!/usr/bin/env python3
"""Measure a Skippy stage chain under simulated relay delay.

Runs the stages directly, with the daemon's stage arguments but without its
sandbox, and sends every link through a forwarder that delays it. Each arm adds
its own arguments to stage 0. Prints JSON lines; never prints prompts or
replies.
"""
import argparse, asyncio, collections, itertools, json, os, pathlib, shutil, signal, socket, struct
import subprocess, sys, tempfile, threading, time, urllib.request

BUCKETS = [256, 1024, 4096, 16384, 32768, 65536, 262144, 1048576]

PROMPTS = {
    "prose": "Explain in a few sentences why the sky looks blue during the day.",
    "edit": "Repeat this code exactly, but rename the function total to add_all:\n"
            "def total(items):\n    result = 0\n    for item in items:\n        result = result + item\n"
            "    return result\n\ndef average(items):\n    if len(items) == 0:\n        return 0\n"
            "    return total(items) / len(items)\n",
    "list": "List the numbers from 1 to 12 with their squares, one per line, as 'N squared is M'.",
    # Long enough for Skippy's prompt cache, which skips short prompts.
    "long": "Summarise these notes in one sentence.\n" + "\n".join(
        f"Note {i}: the {w} order was packed, checked and sent on day {i * 3}."
        for i, w in enumerate(["apple", "copper", "linen", "maple", "silver", "cotton"] * 10)),
}


PROMPTS.update({f"q{i}": q for i, q in enumerate([
    "Write a short story about a lighthouse keeper who finds a letter.",
    "What are the main differences between a virus and a bacterium?",
    "Give advice to someone who is nervous about a job interview.",
    "Explain how a bicycle stays upright, for a curious ten-year-old.",
    "Translate into French and explain one grammar point: 'If I had known, I would have come earlier.'",
    "A train leaves at 14:35 and arrives at 17:10. How long is the trip, and what is its average speed over 310 km?",
])})


def chat(text):
    return f"<|im_start|>user\n{text}<|im_end|>\n<|im_start|>assistant\n<think>\n\n</think>\n\n"


def padded(n, extra=()):
    """The size a frame is sent as: the daemon's buckets plus any extra ones."""
    return next((b for b in sorted([*BUCKETS, *extra]) if n <= b), n)


class Forwarders:
    """One-way-delay TCP forwarders on their own event loop."""

    def __init__(self):
        self.delay = 0.0
        self.rate = 0.0  # upload of each donor in bytes a second; 0 is unlimited
        self.extra = []  # padding sizes to try besides the daemon's
        self.pad = 0  # least size a write counts as when upload is limited
        self.chunks = 0
        self.bursts = {}  # (link, direction) -> writes at most 1 ms apart, joined
        self.loop = asyncio.new_event_loop()
        threading.Thread(target=self.loop.run_forever, daemon=True).start()

    def add(self, listen, target, name):
        async def handle(r, w):
            for _ in range(600):
                try:
                    tr, tw = await asyncio.open_connection("127.0.0.1", target)
                    break
                except OSError:
                    await asyncio.sleep(0.1)
            else:
                w.close()
                return
            await asyncio.gather(self.pipe(r, tw, (name, "out")), self.pipe(tr, w, (name, "back")))

        asyncio.run_coroutine_threadsafe(
            asyncio.start_server(handle, "127.0.0.1", listen), self.loop).result(5)

    async def pipe(self, r, w, key):
        q = asyncio.Queue()
        last = free = 0.0

        async def read():
            nonlocal last, free
            while True:
                try:
                    data = await r.read(1 << 20)
                except OSError:
                    data = b""
                # As the daemon does, one stage message becomes one frame.
                while data and self.rate:
                    try:
                        more = await asyncio.wait_for(r.read(1 << 20), 0.001)
                    except (asyncio.TimeoutError, OSError):
                        break
                    if not more:
                        break
                    data += more
                now = self.loop.time()
                if data:
                    sizes = self.bursts.setdefault(key, [])
                    if sizes and now - last < 0.001:
                        sizes[-1] += data
                    else:
                        sizes.append(bytearray(data))
                    last = now
                sent = now
                if data and self.rate:
                    floor = self.pad if key[1] == "out" and not key[0].endswith("-0") else 0
                    free = sent = max(now, free) + padded(max(len(data), floor), self.extra) / self.rate
                await q.put((sent + self.delay, data))
                if not data:
                    return

        task = asyncio.ensure_future(read())
        try:
            while True:
                due, data = await q.get()
                wait = due - self.loop.time()
                if wait > 0:
                    await asyncio.sleep(wait)
                if not data:
                    break
                self.chunks += 1
                w.write(data)
                await w.drain()
        except OSError:
            pass
        finally:
            task.cancel()
            w.close()


def count_ids(writes):
    """Counts one link's messages whose token ids can be read or are sealed.

    A stage message is a fixed header, options, token ids, positions and
    activations, so the ids are found from the end.
    """
    checked = named = sealed = 0
    for w in writes:
        if len(w) < 80:
            continue
        kind, _, _, tokens, positions = struct.unpack_from("<5i", w)
        activation, = struct.unpack_from("<i", w, 60)
        start = len(w) - activation - 4 * (tokens + positions)
        if kind not in (1, 2, 4, 21) or tokens < 1 or activation < 1 or start < 80:
            continue
        checked += 1
        flags, = struct.unpack_from("<i", w, 32)
        if flags >> 28 & 1:
            sealed += 1
        else:
            named += any(w[start:start + 4 * tokens])
    return {"checked": checked, "readable": named, "sealed": sealed}


def plan(a, work):
    out = work / "plan"
    cmd = [a.skippy, "--runtime-bundle", a.runtime, "--runtime-selection", a.selection, "plan-split",
           "--model-path", a.model, "--model-id", "bench", "--run-id", "bench", "--ctx-size", str(a.ctx),
           "--n-gpu-layers", "0", "--output-dir", str(out)]
    for i in range(len(a.split) + 1):
        cmd += ["--worker", f"127.0.0.1:{9700 + i}"]
    for s in a.split:
        cmd += ["--split-at", str(s)]
    r = subprocess.run(cmd, capture_output=True, text=True)
    if r.returncode:
        sys.exit("planner failed:\n" + r.stderr[-3000:] + r.stdout[-1000:])
    return [json.loads((out / f"stage-{i}.json").read_text()) for i in range(len(a.split) + 1)]


class Chain:
    def __init__(self, a, configs, base, fw, extra, work):
        self.api, self.procs, n = base + 2, [], len(configs)
        work.mkdir()
        for i in range(n):
            own = json.loads(json.dumps(configs[i]))
            stage, bridge = base + 10 * i, base + 10 * i + 1
            fw.add(bridge, base + 10 * ((i + 1) % n), f"{i}-{(i + 1) % n}")
            own["bind_addr"] = f"127.0.0.1:{stage}"
            for side in ("upstream", "downstream"):
                if isinstance(own.get(side), dict):
                    own[side]["endpoint"] = f"127.0.0.1:{bridge}"
            stages = [{"host": None, "endpoint": f"127.0.0.1:{stage if j == i else bridge}",
                       **{k: c[k] for k in ("stage_id", "stage_index", "layer_start", "layer_end", "load_mode")}}
                      for j, c in enumerate(configs)]
            (work / f"c{i}.json").write_text(json.dumps(own))
            (work / f"t{i}.json").write_text(json.dumps(
                {"topology_id": own["topology_id"], "model_id": own["model_id"], "stages": stages}))
            cmd = ["nice", "-n", "19", a.skippy, "--runtime-bundle", a.runtime, "--runtime-selection", a.selection,
                   "serve", "--config", str(work / f"c{i}.json"), "--topology", str(work / f"t{i}.json"),
                   "--stage-transport", "binary", "--threads", str(a.threads), "--threads-batch", str(a.threads)]
            cmd += ["--bind-addr", f"127.0.0.1:{self.api}", "--model-id", "bench"] if i == 0 else ["--worker-only"]
            cmd += extra.get("all", []) + (extra.get("first", []) if i == 0 else [])
            self.log = work / "stage.log"
            env = {"HOME": str(work), "TMPDIR": str(work), "PATH": "/usr/bin:/bin", "LANG": "C.UTF-8", "DO_NOT_TRACK": "1",
                   # Otherwise every stage start runs vulkaninfo on the host.
                   "SKIPPY_VULKAN_AVAILABLE": "1"}
            self.procs.append(subprocess.Popen(cmd, env=env, stdout=open(work / f"log{i}", "w"),
                                               stderr=subprocess.STDOUT, start_new_session=True))
        end = time.time() + 180
        for port in [base + 10 * i for i in range(n)] + [self.api]:
            while True:
                try:
                    socket.create_connection(("127.0.0.1", port), 1).close()
                    break
                except OSError:
                    dead = [i for i, p in enumerate(self.procs) if p.poll() is not None]
                    if dead or time.time() > end:
                        logs = "\n".join((work / f"log{i}").read_text()[-1500:] for i in dead or range(n))
                        self.close()
                        raise RuntimeError(f"stage did not start: {dead}\n{logs}")
                    time.sleep(0.1)

    def ask(self, text, tokens, temperature=0.0, seed=1):
        body = json.dumps({"model": "bench", "prompt": chat(text), "max_tokens": tokens, "temperature": temperature,
                           "seed": seed, "stream": True, "return_token_ids": True,
                           "stream_options": {"include_usage": True}}).encode()
        req = urllib.request.Request(f"http://127.0.0.1:{self.api}/v1/completions", body,
                                     {"Content-Type": "application/json"})
        start, first, ids, meta = time.time(), None, [], {}
        with urllib.request.urlopen(req, timeout=300) as resp:
            for line in resp:
                line = line.decode().strip()
                if not line.startswith("data: ") or line == "data: [DONE]":
                    continue
                e = json.loads(line[6:])
                if e.get("error"):
                    raise RuntimeError("completion failed")
                for c in e.get("choices", []):
                    if c.get("token_ids"):
                        first = first or time.time()
                        ids += c["token_ids"]
                for k in ("usage", "timings"):
                    if e.get(k):
                        meta[k] = e[k]
        end = time.time()
        return {"ids": ids, "first_s": round((first or end) - start, 3), "total_s": round(end - start, 3),
                "tok_s": round((len(ids) - 1) / max(1e-6, end - (first or end)), 2), **meta}

    def close(self):
        for p in self.procs:
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            p.wait()


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--skippy", required=True)
    p.add_argument("--runtime", required=True)
    p.add_argument("--selection", default="cpu")
    p.add_argument("--model", required=True)
    p.add_argument("--split", type=int, nargs="+", required=True, help="first layer of each later stage")
    p.add_argument("--ctx", type=int, default=2048)
    p.add_argument("--threads", type=int, default=2)
    p.add_argument("--tokens", type=int, default=64)
    p.add_argument("--delay-ms", type=float, nargs="+", default=[0, 30], help="one-way delay of each link")
    p.add_argument("--mbps", type=float, nargs="+", default=[0], help="upload limit of each donor; 0 is none")
    p.add_argument("--temperature", type=float, default=0.0)
    p.add_argument("--prompts", nargs="+", default=["prose", "edit", "list"], choices=list(PROMPTS))
    p.add_argument("--repeat", type=int, default=1, help="ask each prompt this often in a row")
    p.add_argument("--port-base", type=int, default=24000)
    p.add_argument("--arm", action="append", required=True,
                   help='JSON: {"name": "...", "first": [stage-0 args], "all": [args for every stage], "pad": least bytes per message, "buckets": [more padding sizes]}')
    p.add_argument("--meta", action="store_true", help="print cached tokens and non-zero timing fields")
    p.add_argument("--sizes", action="store_true", help="print the commonest message sizes on each link")
    a = p.parse_args()
    work = pathlib.Path(tempfile.mkdtemp(prefix="chain-speed-"))
    fw, control = Forwarders(), {}
    try:
        configs = plan(a, work)
        for n, arm in enumerate(json.loads(x) for x in a.arm):
            fw.delay = fw.rate = 0
            fw.pad, fw.extra = arm.get("pad", 0), arm.get("buckets", [])
            try:
                chain = Chain(a, configs, a.port_base + 100 * n, fw, arm, work / f"arm{n}")
            except RuntimeError as err:
                print(json.dumps({"arm": arm["name"], "error": str(err)[-1500:]}), flush=True)
                continue
            try:
                chain.ask("Say hi.", 4)  # opens the links
                for delay, mbps in itertools.product(a.delay_ms, a.mbps):
                    fw.delay, fw.rate = delay / 1000, mbps * 1e6 / 8
                    for name in a.prompts:
                        for rep in range(a.repeat):
                            before = fw.chunks
                            fw.bursts.clear()
                            try:
                                r = chain.ask(PROMPTS[name], a.tokens, a.temperature)
                            except Exception as err:
                                print(json.dumps({"arm": arm["name"], "prompt": name, "error": repr(err)}), flush=True)
                                continue
                            ids = r.pop("ids")
                            key = (name, a.temperature)
                            control.setdefault(key, ids)
                            same = next((i for i, (x, y) in enumerate(zip(ids, control[key])) if x != y), None)
                            row = {"arm": arm["name"], "delay_ms": delay, "mbps": mbps, "prompt": name, "rep": rep, "tokens": len(ids),
                                   "first_s": r["first_s"], "tok_s": r["tok_s"], "chunks": fw.chunks - before,
                                   "matches_first_arm": ids == control[key], "differs_at": same}
                            if a.meta:
                                row["cached"] = r.get("usage", {}).get("prompt_tokens_details", {}).get("cached_tokens")
                                row["timings"] = {k: round(v, 2) for k, v in r.get("timings", {}).items()
                                                  if isinstance(v, (int, float)) and v and v is not True}
                            if a.sizes:
                                row["sizes"] = {" ".join(k): collections.Counter(map(len, v)).most_common(8)
                                                for k, v in sorted(fw.bursts.items())}
                                row["word_ids_sent"] = {k[0]: count_ids(v) for k, v in sorted(fw.bursts.items())
                                                        if k[1] == "out" and not k[0].endswith("-0")}
                            print(json.dumps(row), flush=True)
            finally:
                chain.close()
    finally:
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    main()
