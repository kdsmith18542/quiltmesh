#!/usr/bin/env bash
# S1 local tests over loopback. Usage: lab/local.sh <model.gguf> [test...]
# Tests: one five corrupt nobad vanish resume cap blobs1 blobs5
set -u
MODEL=$1; shift
TESTS=${*:-one five corrupt nobad vanish resume cap blobs1 blobs5}
HERE=$(cd "$(dirname "$0")/.." && pwd)
BIN=$HERE/target/release/qm-s1
TILE=${QM_TILE:-$HERE/../S8-tiler/qm-tile}
W=$HERE/work; mkdir -p $W/res
[ -x "$TILE" ] || (cd $HERE/../S8-tiler && go build -o qm-tile ./cmd/qm-tile)
M=$W/manifest.json
[ -f $M ] || $TILE -manifest $M "$MODEL" >/dev/null
ulimit -v 16000000

PIDS=()
seed() { # name [extra args]
  local n=$1; shift
  $BIN seed --file "$MODEL" --manifest $M --ticket $W/$n.t "$@" 2>$W/$n.log >/dev/null &
  PIDS+=($!); echo $! > $W/$n.pid
  for _ in $(seq 100); do [ -s $W/$n.t ] && return; sleep 0.2; done; echo "seed $n failed"; cat $W/$n.log
}
bseed() {
  local n=$1; rm -rf $W/$n.store
  $BIN blobs-seed --file "$MODEL" --manifest $M --ticket $W/$n.t --store $W/$n.store 2>$W/$n.log >/dev/null &
  PIDS+=($!); echo $! > $W/$n.pid
  for _ in $(seq 600); do [ -s $W/$n.t ] && return; sleep 0.2; done; echo "bseed $n failed"; cat $W/$n.log
}
usage() { # pid -> "cpu_s rss_mib"
  awk '{print ($14+$15)/100}' /proc/$1/stat | tr '\n' ' '
  awk '/VmHWM/{print $2/1024}' /proc/$1/status
}
stopall() { for p in "${PIDS[@]}"; do kill -INT $p 2>/dev/null; done; wait 2>/dev/null; PIDS=(); rm -f $W/*.t; }
fresh() { rm -f $W/out.gguf $W/out.gguf.have; }
fetch() { # stats-name peers...
  local s=$1; shift; local args=()
  for p in "$@"; do args+=(--peer $W/$p.t); done
  $BIN fetch --manifest $M --out $W/out.gguf --stats $W/res/$s.json "${args[@]}" 2>$W/res/$s.err >/dev/null
  echo "exit=$?"
}
show() { python3 -c "import json,sys; d=json.load(open('$W/res/$1.json')); print('$1', {k:d[k] for k in ['seconds','mbit_per_s','first_verified_byte_ms','corruptions_detected','max_bytes_after_corruption','retries','resumed_tiles','sha256_ok','cpu_seconds','peak_rss_mib']}); [print('   ',p) for p in d['peers']]"; }
trap stopall EXIT

for t in $TESTS; do case $t in
one)   fresh; seed s1; fetch one s1; echo "seeder cpu/rss: $(usage $(cat $W/s1.pid))"; show one; stopall;;
five)  fresh; for i in 1 2 3 4 5; do seed s$i; done; fetch five s1 s2 s3 s4 s5; show five
       for i in 1 2 3 4 5; do echo "  s$i cpu/rss: $(usage $(cat $W/s$i.pid))"; done; stopall;;
corrupt) # 1 bad peer (every response corrupted) + 4 good; repeat 5x
       for r in 1 2 3 4 5; do fresh; seed bad --corrupt-p 1; for i in 1 2 3 4; do seed g$i; done
         fetch corrupt$r bad g1 g2 g3 g4; show corrupt$r; grep -c INJECT $W/bad.log | sed 's/^/  injected=/'
         python3 - $W/bad.log $W/res/corrupt$r.err <<'PY'
import re,sys
inj={int(t):int(p) for t,p in re.findall(r"INJECT tile=(\d+) pos=(\d+)",open(sys.argv[1]).read())}
det={int(t):int(p) for t,p in re.findall(r"DETECT tile=(\d+) stream_pos=(\d+)",open(sys.argv[2]).read())}
for t in sorted(set(inj)|set(det)):
    i,d=inj.get(t),det.get(t)
    print(f"  tile {t}: injected at {i}, detected at {d}, after {None if i is None or d is None else d-i} bytes")
PY
         stopall; done;;
nobad) # only a corrupting peer: fetch must fail and write no wrong byte
       fresh; seed bad --corrupt-p 1; fetch nobad bad; stopall
       python3 - "$MODEL" $W/out.gguf <<'PY'
import sys
a=open(sys.argv[1],'rb'); b=open(sys.argv[2],'rb'); written=0; bad=0
while True:
    x=a.read(1<<22); y=b.read(1<<22)
    if not y: break
    if x==y: written+=len(y); continue
    for i in range(len(y)):          # byte-exact: a written byte is non-zero
        if y[i]!=0:                   # (zeros in the source are ambiguous and
            written+=1                #  can never be "wrong" anyway)
            if y[i]!=x[i]: bad+=1
print(f"nobad: bytes written={written} wrong bytes={bad}")
PY
       ;;
vanish) fresh; seed s1; seed s2; ( sleep 1.0; kill -9 $(cat $W/s2.pid) ) & fetch vanish s1 s2; show vanish; stopall;;
resume) fresh; seed s1 --up-mbit 2000; $BIN fetch --manifest $M --out $W/out.gguf --peer $W/s1.t >/dev/null 2>&1 & FP=$!
       sleep 1.5; kill -9 $FP; wait $FP 2>/dev/null; echo "have after kill: $(wc -l < $W/out.gguf.have) tiles"
       fetch resume s1; show resume; stopall;;
cap)   fresh; seed s1 --up-mbit 100; fetch cap s1; echo "seeder cpu/rss: $(usage $(cat $W/s1.pid))"; show cap; stopall;;
blobs1) fresh; rm -rf $W/fs.store; bseed b1; echo "b1 import: $(grep imported $W/b1.log)"; $BIN blobs-fetch --manifest $M --out $W/out.gguf --peer $W/b1.t --store $W/fs.store --stats $W/res/blobs1.json >/dev/null 2>$W/res/blobs1.err; echo exit=$?
       echo "seeder cpu/rss: $(usage $(cat $W/b1.pid))"; show blobs1; du -sh $W/b1.store $W/fs.store; stopall;;
blobs5) fresh; rm -rf $W/fs.store; for i in 1 2 3 4 5; do bseed b$i; done
       $BIN blobs-fetch --manifest $M --out $W/out.gguf --stats $W/res/blobs5.json --store $W/fs.store $(for i in 1 2 3 4 5; do echo --peer $W/b$i.t; done) >/dev/null 2>$W/res/blobs5.err; echo exit=$?
       show blobs5; stopall;;
esac; done
