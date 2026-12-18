#!/usr/bin/env bash
# S2 download runs (user-approved, 18 Dec 2026). Pinned commits.
set -u
cd "$(dirname "$0")"; W=work; T=../S8-tiler/qm-tile
run() { # name repo commit file
  local n=$1 u="https://huggingface.co/$2/resolve/$3/$4"
  echo "== $n whole"; ./qm-https whole -url "$u" -out $W/$n.gguf -stats $W/res/$n-whole.json | grep -E '"(mbit_per_s|seconds|sha256_ok|ratelimit_after_resolve|signed_url_valid_for)"'
  $T -manifest $W/$n.json $W/$n.gguf | head -3
  for p in 4 8 16; do
    echo "== $n ranges par=$p"; rm -f $W/$n-r.gguf
    ./qm-https ranges -url "$u" -manifest $W/$n.json -out $W/$n-r.gguf -par $p -stats $W/res/$n-r$p.json | grep -E '"(mbit_per_s|seconds|sha256_ok|retries|tiles_failed_verification|slowest_tile_s)"|"[0-9]{3}"'
  done
  rm -f $W/$n-r.gguf
}
run qwen06 Qwen/Qwen3-0.6B-GGUF 23749fefcc72300e3a2ad315e1317431b06b590a Qwen3-0.6B-Q8_0.gguf
run qwen8  Qwen/Qwen3-8B-GGUF 7c41481f57cb95916b40956ab2f0b139b296d974 Qwen3-8B-Q4_K_M.gguf
