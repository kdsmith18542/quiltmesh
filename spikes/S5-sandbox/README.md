# S5 spike: sandboxed daemon (Linux)

Results: [../results/S5.md](../results/S5.md).

```bash
go build -trimpath -o qm-s5 .
# escape checks (expect "RESULT all escapes blocked")
./qm-s5 run -state "$PWD/work/state" -bins "$PWD" -- "$PWD/qm-s5" probe -state "$PWD/work/state"
# CPU cap: watch the unit's cpu.stat while this runs
./qm-s5 run -state "$PWD/work/state" -bins "$PWD" -- "$PWD/qm-s5" burn -secs 20
# real daemon, GPU executor, peers only (no 443)
./qm-s5 run -wait=false -gpu -tcp-bind 8791 -tcp-connect 8787 -ro /path/to/llama/bin \
  -state /path/to/state -bins /path/to/bins -- /path/to/bins/qm-daemon -state-dir /path/to/state ...
```

`run` needs systemd with user cgroup delegation (cpu, memory, pids);
`inner` needs Landlock (ABI ≥ 4 for TCP rules).
