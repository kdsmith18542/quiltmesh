#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux x86_64), verify
# its SHA-256 and install it into OUT: the binary at OUT/skippy and its native
# runtime at OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT
set -euo pipefail
TAG=qm-v0.80.18-3
VARIANT=${1:?variant}
OUT=${2:?output folder}
case "$VARIANT" in
  cpu)    SHA=ee6cbb79fac052baf9425a2b3cf1dccb79eb5b310c1cd0789aa217846ff87311 ;;
  vulkan) SHA=515065dc57e53e94ab623870bc1ef21afd54cc41035e250d3bccb3410c67c513 ;;
  cuda)   SHA=a4622a18f92ee02a0231e3b85ab30834384a8f53c1d765afc610a19a47479318 ;;
  *) echo "unknown variant $VARIANT" >&2; exit 2 ;;
esac
[ -n "$SHA" ] || { echo "no pinned hash for $VARIANT yet" >&2; exit 1; }
# OUT is replaced whole, so it must be new, empty or an earlier install.
if [ -n "$(ls -A "$OUT" 2>/dev/null)" ] && [ ! -f "$OUT/skippy" ]; then
  echo "$OUT is not a Skippy install; choose another folder" >&2; exit 1
fi
NAME=skippy-$TAG-linux-x86_64-$VARIANT
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
BASE=${SKIPPY_BASE_URL:-https://github.com/kdsmith18542/skippy/releases/download}
curl -fsSL --retry 3 -o "$WORK/$NAME.tar.gz" "$BASE/$TAG/$NAME.tar.gz"
echo "$SHA  $WORK/$NAME.tar.gz" | sha256sum -c -
tar xzf "$WORK/$NAME.tar.gz" -C "$WORK"
runtimes=("$WORK/$NAME"/native-runtimes/*/)
[ "${#runtimes[@]}" -eq 1 ] && [ -d "${runtimes[0]}" ] || { echo "expected one native runtime in $NAME" >&2; exit 1; }
test -x "$WORK/$NAME/skippy"
rm -rf "$OUT" && mkdir -p "$OUT"
cp "$WORK/$NAME/skippy" "$WORK/$NAME/LICENSE" "$OUT/"
cp -a "${runtimes[0]}" "$OUT/runtime"
echo "Skippy $TAG ($VARIANT) installed in $OUT"
