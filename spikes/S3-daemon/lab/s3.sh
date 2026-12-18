#!/usr/bin/env bash
# S3 tests on loopback. Usage: lab/s3.sh <model.gguf> <manifest.json> [test...]
# Tests: speed1 speed5 crash crash3 killdaemon killdaemon_eof rate
set -u
MODEL=$1; M=$2; shift 2
TESTS=${*:-speed1 speed5 crash crash3 killdaemon killdaemon_eof rate}
HERE=$(cd "$(dirname "$0")/.." && pwd)
S1=$HERE/../S1-transfer/target/release/qm-s1
D=$HERE/qm-s3
W=$HERE/work; mkdir -p $W/res
ulimit -v 16000000
PIDS=()
seed() { local n=$1; shift
  $S1 seed --file "$MODEL" --manifest $M --ticket $W/$n.t "$@" 2>$W/$n.log >/dev/null &
  PIDS+=($!); for _ in $(seq 300); do [ -s $W/$n.t ] && return; sleep 0.2; done; echo "seed $n failed"; }
stopall() { for p in "${PIDS[@]}"; do kill -INT $p 2>/dev/null; done; wait 2>/dev/null; PIDS=(); rm -f $W/s1.t $W/s2.t $W/s3.t $W/s4.t $W/s5.t $W/d.t; }
fresh() { rm -f $W/out.gguf $W/out.gguf.have; }
peers() { for i in $(seq $1); do printf -- "--peer $W/s%d.t " $i; done; }
direct() { fresh; $S1 fetch --manifest $M --out $W/out.gguf --stats $W/res/$1.json $(peers $2) >/dev/null 2>$W/res/$1.err; echo "$1 exit=$? $(python3 -c "import json;d=json.load(open('$W/res/$1.json'));print(f\"{d['mbit_per_s']:.0f} Mbit/s sha={d['sha256_ok']} cpu={d['cpu_seconds']} rss={d['peak_rss_mib']:.0f}MiB\")")"; }
viad() { local n=$1 k=$2; shift 2; [ "${KEEP:-}" = 1 ] || fresh; $D fetch --sidecar $S1 --manifest $M --out $W/out.gguf --stats $W/res/$n.json $(peers $k) "$@" >/dev/null 2>$W/res/$n.err
  echo "$n exit=$? $(python3 -c "import json;d=json.load(open('$W/res/$n.json'));s=d['sidecar_stats'] or {};print(f\"{s.get('mbit_per_s',0):.0f} Mbit/s (last run) wall={d['wall_seconds']:.1f}s restarts={d['sidecar_restarts']} ipc_events={d['ipc_events']} ipc_bytes={d['ipc_bytes']} sha={s.get('sha256_ok')} resumed={s.get('resumed_tiles')}\")")"; }
trap stopall EXIT
for t in $TESTS; do case $t in
speed1) seed s1; for r in 1 2 3; do direct d1_$r 1; viad v1_$r 1; done; stopall;;
speed5) for i in 1 2 3 4 5; do seed s$i; done; for r in 1 2 3; do direct d5_$r 5; viad v5_$r 5; done; stopall;;
crash)  for i in 1 2 3 4 5; do seed s$i; done; viad crash 5 --crash-at 0.4; grep -c CRASH $W/res/crash.err; stopall;;
crash3) for i in 1 2 3 4 5; do seed s$i; done; viad crash3 5 --crash-at 0.9 --crash-times 3; grep CRASH $W/res/crash3.err; stopall;;
killdaemon|killdaemon_eof)
  for i in 1 2 3 4 5; do seed s$i; done; fresh
  [ $t = killdaemon_eof ] && export QM_NO_PDEATHSIG=1
  $D fetch --sidecar $S1 --manifest $M --out $W/out.gguf $(peers 5) >/dev/null 2>$W/res/$t.err & DP=$!
  sleep 3; SP=$(pgrep -P $DP -f "qm-s1 sidecar"); echo "$t: daemon=$DP sidecar=$SP"; kill -9 $DP; T0=$(date +%s%N)
  while kill -0 $SP 2>/dev/null; do sleep 0.01; [ $(( ($(date +%s%N)-T0)/1000000 )) -gt 5000 ] && break; done
  if kill -0 $SP 2>/dev/null; then echo "$t: FAIL sidecar still running after 5 s"; kill -9 $SP; else echo "$t: sidecar gone after $(( ($(date +%s%N)-T0)/1000000 )) ms"; fi
  unset QM_NO_PDEATHSIG
  echo "$t: resume after daemon death:"; KEEP=1 viad ${t}_resume 5
  stopall;;
rate)   # daemon-run seeder capped at 200 Mbit/s, raised to 800 after 10 s via IPC
  $D seed --sidecar $S1 --file "$MODEL" --manifest $M --ticket $W/d.t --up-mbit 200 --rate-after 10s --rate2 800 2>$W/res/rate-seed.err & SDP=$!
  for _ in $(seq 300); do [ -s $W/d.t ] && break; sleep 0.2; done
  fresh; $S1 fetch --manifest $M --out $W/out.gguf --peer $W/d.t --stats $W/res/rate.json >/dev/null 2>&1
  python3 -c "import json;d=json.load(open('$W/res/rate.json'));b=d['fetched_bytes']*8/1e6;s=d['seconds'];exp=10+(b-2000)/800;print(f'rate: {b/1000:.1f} Gbit in {s:.1f}s; expected {exp:.1f}s if 200 then 800 Mbit/s; sha={d[\"sha256_ok\"]}')"
  kill -INT $SDP; wait $SDP 2>/dev/null; sleep 0.5; pgrep -f "qm-s1 sidecar" >/dev/null && echo "rate: FAIL sidecar left running" || echo "rate: sidecar stopped with daemon";;
esac; done
