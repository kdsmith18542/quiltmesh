#!/usr/bin/env bash
# S6 checks. Usage: lab/attack.sh <llama-server dir> <model.gguf> [ngl]
set -u
LD=$(cd "$1" && pwd); MODEL=$2; NGL=${3:-99}
HERE=$(cd "$(dirname "$0")/.." && pwd); W=$HERE/work/run; rm -rf $W; mkdir -p $W
export LD_LIBRARY_PATH=$LD
LS=$LD/llama-server
pass() { echo "PASS  $*"; }; fail() { echo "FAIL  $*"; }
body='{"messages":[{"role":"user","content":"Say hi"}],"max_tokens":8,"temperature":0}'

echo "== A. baseline: plain llama-server on loopback TCP, no key (what we must avoid)"
$LS -m $MODEL -ngl $NGL --host 127.0.0.1 --port 18080 -c 2048 >$W/base.log 2>&1 & BP=$!
for _ in $(seq 300); do curl -sf http://127.0.0.1:18080/health >/dev/null && break; sleep 0.2; done
h=$(curl -s -D - -o $W/base.out -H "Origin: http://evil.example" -H "Content-Type: application/json" -d "$body" http://127.0.0.1:18080/v1/chat/completions)
code=$(echo "$h" | head -1 | awk '{print $2}'); acao=$(echo "$h" | grep -i "^access-control-allow-origin" | tr -d '\r')
echo "   any web page: HTTP $code, '$acao'  -> a web page can read replies: $( [ "$code" = 200 ] && echo "$acao" | grep -qi evil && echo YES || echo no)"
kill $BP; wait $BP 2>/dev/null

echo "== B. locked down: qm-s6 daemon + llama-server on a private Unix socket"
$HERE/qm-s6 --llama $LS --model $MODEL --ngl $NGL --state $W/state 2>$W/d.log & DP=$!
for _ in $(seq 600); do grep -q "S6 READY" $W/d.log && break; sleep 0.2; done
U=$(python3 -c "import json;print(json.load(open('$W/state/daemon.json'))['url'])"); T=$(python3 -c "import json;print(json.load(open('$W/state/daemon.json'))['token'])"); S=$W/state/llama.sock
LP=$(pgrep -P $DP -f llama-server)
[ "$(stat -c %a $W/state)" = 700 ] && pass "state dir is 0700 (other users can't reach the socket)" || fail "state dir mode $(stat -c %a $W/state)"
[ "$(stat -c %a $W/state/daemon.json)" = 600 ] && pass "daemon.json is 0600" || fail "daemon.json mode"
n=$(ss -Hltnup 2>/dev/null | grep -c "pid=$LP,") ; [ "$n" = 0 ] && pass "llama-server listens on no TCP/UDP port" || fail "llama-server has $n listening ports"
grep -q "$(python3 -c "import json;print(json.load(open('$W/state/daemon.json'))['token'])")" /proc/$LP/cmdline && fail "token in argv" || pass "no secret in llama-server argv"
tr '\0' ' ' </proc/$LP/cmdline | grep -qi "api-key" && fail "api key in argv" || pass "no API key in argv (environment only)"
c=$(curl -s -o /dev/null -w %{http_code} --unix-socket $S -H "Content-Type: application/json" -d "$body" http://x/v1/chat/completions); [ "$c" = 401 ] && pass "same-user process on the socket without key: $c" || fail "socket without key: $c"
c=$(curl -s -o /dev/null -w %{http_code} --unix-socket $S -H "Authorization: Bearer wrong" -H "Content-Type: application/json" -d "$body" http://x/v1/chat/completions); [ "$c" = 401 ] && pass "socket with wrong key: $c" || fail "socket wrong key: $c"
c=$(curl -s -o /dev/null -w %{http_code} --unix-socket $S http://x/health); echo "   note: /health on the socket without key: $c (llama-server leaves it open)"
c=$(curl -s -o /dev/null -w %{http_code} -H "Content-Type: application/json" -d "$body" $U/v1/chat/completions); [ "$c" = 401 ] && pass "daemon API without token: $c" || fail "daemon no token: $c"
P=${U##*:}
c=$(curl -s -o /dev/null -w %{http_code} -H "Host: evil.example:$P" -H "Authorization: Bearer $T" -d "$body" $U/v1/chat/completions); [ "$c" = 421 ] && pass "DNS-rebinding Host header (even with token): $c" || fail "rebinding: $c"
c=$(curl -s -o /dev/null -w %{http_code} -H "Origin: http://evil.example" -H "Authorization: Bearer $T" -d "$body" $U/v1/chat/completions); [ "$c" = 403 ] && pass "foreign Origin (even with token): $c" || fail "origin: $c"
c=$(curl -s -o /dev/null -w %{http_code} -X OPTIONS -H "Origin: http://evil.example" -H "Access-Control-Request-Method: POST" -H "Access-Control-Request-Headers: authorization" -H "Authorization: Bearer $T" $U/v1/chat/completions); [ "$c" = 403 ] && pass "CORS preflight: $c" || fail "preflight: $c"
c=$(curl -s -o /dev/null -w %{http_code} -H "Authorization: Bearer $T" $U/props); [ "$c" = 404 ] || [ "$c" = 405 ] && pass "llama-server's other routes not exposed (/props: $c)" || fail "/props: $c"
c=$(curl -s -o $W/ok.out -w %{http_code} -H "Authorization: Bearer $T" -H "Origin: tauri://localhost" -H "Content-Type: application/json" -d "$body" $U/v1/chat/completions); [ "$c" = 200 ] && pass "the app (token + app origin) gets a reply: $(python3 -c "import json;print(repr(json.load(open('$W/ok.out'))['choices'][0]['message']['content'][:40]))")" || fail "app request: $c"
echo "$U $T" > $W/daemon.env
kill -INT $DP; wait $DP 2>/dev/null
