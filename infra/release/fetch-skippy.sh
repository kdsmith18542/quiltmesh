#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux x86_64), verify
# its SHA-256 and install it into OUT: the binary at OUT/skippy and its native
# runtime at OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT
set -euo pipefail
TAG=qm-v0.80.18-12
VARIANT=${1:?variant}
OUT=${2:?output folder}
case "$VARIANT" in
  cpu)    SHA=4573cfa155df2897dd485abcf66d4157b6e07f850201731e69e381b2ae7ede94 ;;
  vulkan) SHA=9cc49cb7927b96ee6c7034908d4f4a1f8629c575f926d7d64f501ccb7556b44a ;;
  cuda)   SHA=cef605a6d76c3a312989d4ae79037ddedf887e316f2ddcf7311e45438b2d0a2c ;;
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
BASE=${SKIPPY_BASE_URL:-https://github.com/kdsmith18542/Skippy-QM/releases/download}
curl -fsSL --retry 3 -o "$WORK/$NAME.tar.gz" "$BASE/$TAG/$NAME.tar.gz"
echo "$SHA  $WORK/$NAME.tar.gz" | sha256sum -c -
tar xzf "$WORK/$NAME.tar.gz" -C "$WORK"
runtimes=("$WORK/$NAME"/native-runtimes/*/)
[ "${#runtimes[@]}" -eq 1 ] && [ -d "${runtimes[0]}" ] || { echo "expected one native runtime in $NAME" >&2; exit 1; }
test -x "$WORK/$NAME/skippy"
rm -rf "$OUT" && mkdir -p "$OUT"
cp "$WORK/$NAME/skippy" "$WORK/$NAME/"LICEN* "$OUT/"
cp -a "${runtimes[0]}" "$OUT/runtime"
echo "Skippy $TAG ($VARIANT) installed in $OUT"
if ! ldconfig -p 2>/dev/null | grep 'libgomp\.so\.1 ' >/dev/null; then
  echo "Skippy also needs libgomp.so.1; on Ubuntu or Debian, install libgomp1" >&2
fi
