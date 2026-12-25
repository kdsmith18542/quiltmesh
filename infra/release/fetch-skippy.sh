#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux x86_64), verify
# its SHA-256 and install it into OUT: the binary at OUT/skippy and its native
# runtime at OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT
set -euo pipefail
TAG=qm-v0.80.18-10
VARIANT=${1:?variant}
OUT=${2:?output folder}
case "$VARIANT" in
  cpu)    SHA=ebf10e4f3490ac89c6f061a79fb9dba421803e50570fbd53c8cf444e14bf65fe ;;
  vulkan) SHA=c2d0791a36bf1b57852e335994c94cb582d2d225a77ad8294fdea826f2421f06 ;;
  cuda)   SHA=a3714059395b4d235cb81bfdb0a53d3bf5ec3ab2d129ba144e8c7df69f52f7e9 ;;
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
