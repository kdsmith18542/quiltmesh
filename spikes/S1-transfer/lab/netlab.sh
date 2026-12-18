#!/usr/bin/env bash
# S1 network lab: 1 fetcher + up to 5 seeders as containers on one bridge.
# Each host's upload is shaped with netem (rate, delay = RTT/2, jitter,
# loss). Downloads are never the bottleneck in these runs (sum of seeder
# uploads <= fetcher downstream), so egress shaping is enough.
#
#   lab/netlab.sh <model.gguf> <profile> <seeders> <cap: full|10pct> <limit_bytes>
# profiles: N1 N2 N3 N4 N5 N6  (N3 here = its speed/RTT only; NAT is not modelled)
set -u
MODEL=$1 P=$2 NS=$3 CAP=$4 LIM=$5
HERE=$(cd "$(dirname "$0")/.." && pwd); W=$HERE/work; N=$W/net; mkdir -p $N/res
NET=qmlab
case $P in   # up_mbit down_mbit half_rtt_ms jitter_ms loss_pct udp_blocked
N1) UP=20 DOWN=300 D=10 J=0 L=0 UDPB=0;;
N2) UP=3 DOWN=25 D=20 J=0 L=0 UDPB=0;;
N3) UP=10 DOWN=50 D=30 J=0 L=0 UDPB=0;;
N4) UP=10 DOWN=100 D=15 J=0 L=0 UDPB=1;;
N5) UP=10 DOWN=100 D=15 J=0 L=0 UDPB=1;;
N6) UP=20 DOWN=100 D=12 J=7 L=1 UDPB=0;;
N6L) UP=20 DOWN=100 D=12 J=0 L=1 UDPB=0;;   # N6 split: loss only
N6J) UP=20 DOWN=100 D=12 J=7 L=0 UDPB=0;;   # N6 split: jitter only (netem reorders)
*) echo "unknown profile"; exit 2;;
esac
MAN=manifest-$(basename "$MODEL" .gguf).json
[ -f $W/$MAN ] || $HERE/../S8-tiler/qm-tile -manifest $W/$MAN "$MODEL" >/dev/null
SEEDCAP=0; [ "$CAP" = 10pct ] && SEEDCAP=$(python3 -c "print($UP*0.1)")
docker network inspect $NET >/dev/null 2>&1 || docker network create --subnet 10.77.0.0/24 $NET >/dev/null
# queue = BUF_MS of data at the upload rate (home routers: ~100-500 ms)
QLIM=$(python3 -c "print(max(32,int($UP*1e6*${BUF_MS:-250}/1000/12000)))")
SHAPE="tc qdisc replace dev eth0 root netem delay ${D}ms $([ $J != 0 ] && echo "${J}ms distribution normal") $([ $L != 0 ] && echo "loss $L%") rate ${UP}mbit limit $QLIM"
# No 'docker exec' (this host's containerd can't create exec temp files):
# every container shapes its own link and runs its program at start.
crun() { # name ip cmd...
  local n=$1 ip=$2; shift 2
  docker rm -f $n >/dev/null 2>&1
  docker run -d --name $n --network $NET --ip $ip --cap-add NET_ADMIN \
    -v $W:/w -v "$MODEL":/model.gguf:ro qm-lab:local sh -c "$*" >/dev/null
}
cleanup() { for c in qf qs1 qs2 qs3 qs4 qs5; do docker rm -f $c >/dev/null 2>&1; done; }
trap cleanup EXIT
cleanup; rm -f $N/*.t $N/*.log $W/net-out.gguf $W/net-out.gguf.have
for i in $(seq $NS); do
  crun qs$i 10.77.0.1$i "$SHAPE && exec env QM_CC=${CC:-cubic} qm-s1 seed --file /model.gguf --manifest /w/$MAN --bind 0.0.0.0:7000 \
     --advertise 10.77.0.1$i:7000 --ticket /w/net/s$i.t --up-mbit $SEEDCAP 2>/w/net/s$i.log"
done
for i in $(seq $NS); do for _ in $(seq 300); do [ -s $N/s$i.t ] && break; sleep 0.2; done; done
PEERS=$(for i in $(seq $NS); do printf -- "--peer /w/net/s%d.t " $i; done)
NAME=${P}_${NS}s_${CAP}${BUF_MS:+_buf$BUF_MS}${CC:+_$CC}
T0=$(date +%s.%N)
HOSTILE=""
[ $UDPB = 1 ] && HOSTILE="nft add table inet h && nft add chain inet h out '{ type filter hook output priority 0; }' && nft add rule inet h out udp dport != 53 drop && nft add chain inet h in '{ type filter hook input priority 0; }' && nft add rule inet h in udp sport != 53 drop &&"
docker rm -f qf >/dev/null 2>&1
docker run --rm --name qf --network $NET --ip 10.77.0.10 --cap-add NET_ADMIN -v $W:/w qm-lab:local sh -c \
  "$SHAPE && $HOSTILE env QM_CC=${CC:-cubic} qm-s1 fetch --manifest /w/$MAN --out /w/net-out.gguf $PEERS --limit-bytes $LIM --stats /w/net/res/$NAME.json >/dev/null 2>/w/net/res/$NAME.err"
RC=$?; T1=$(date +%s.%N)
for i in $(seq $NS); do docker kill --signal INT qs$i >/dev/null; done
for i in $(seq $NS); do docker wait qs$i >/dev/null; done
python3 - $N/res/$NAME.json $RC $T0 $T1 $UP $DOWN $NS $SEEDCAP "$NAME" $N <<'PY'
import json,sys,os,re
f,rc,t0,t1,up,down,ns,cap,name,nd=sys.argv[1:]
up,down,ns,cap=float(up),float(down),int(ns),float(cap)
supply=ns*(cap if cap>0 else up)
avail=min(down,supply)
if not os.path.exists(f):
    print(f"{name}: exit={rc} no stats; gave up after {float(t1)-float(t0):.1f}s"); sys.exit()
d=json.load(open(f))
use=[re.search(r"cpu_s=([\d.]+) peak_rss_mib=([\d.]+) uptime_s=([\d.]+)",open(f"{nd}/s{i}.log").read()) for i in range(1,ns+1)]
print(f"{name}: exit={rc} got {d['mbit_per_s']:.2f} Mbit/s over {d['seconds']:.1f}s; seeders can supply {supply:g}, "
      f"fetcher down {down:g} -> {100*d['mbit_per_s']/avail:.0f}% of available, {100*d['mbit_per_s']/down:.0f}% of downstream; "
      f"first byte {d['first_verified_byte_ms']} ms; tiles ok={d['sha256_ok']}")
for i,u in enumerate(use,1):
    if u: print(f"   s{i}: cpu {float(u[1]):.2f}s over {float(u[3]):.0f}s, peak rss {float(u[2]):.0f} MiB")
for p in d['peers']:
    if p['dropped_for']: print("   dropped:",p['peer'],p['dropped_for'])
PY
