# S5 spike: sandboxed daemon (Linux, Windows, macOS)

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

Windows (Job Object + AppContainer) runs in CI:
`.github/workflows/s5-windows.yml`. Locally:

```powershell
go build -o qm-s5.exe .
.\qm-s5.exe probe -plant          # create the test secrets (unsandboxed)
.\qm-s5.exe run -state C:\path\state -bins C:\path\bins -- C:\path\bins\qm-s5.exe probe -state C:\path\state
```

Helpers used by both: `mkdata` / `p2p seed|fetch` drive the product
sidecar directly; `pipe-serve` / `pipe-get` test the named-pipe API
(Windows).

macOS (Seatbelt + background QoS + watchdog) runs in CI:
`.github/workflows/s5-macos.yml` and `s5-macos-remote.yml`. Locally:

```sh
go build -o qm-s5 .
./qm-s5 probe -plant
./qm-s5 run -state /path/state -bins /path/bins -- /path/bins/qm-s5 probe -state /path/state
./qm-s5 profile -state /path/state -bins /path/bins   # print the Seatbelt profile
```

