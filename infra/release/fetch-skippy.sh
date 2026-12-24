#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux x86_64), verify
# its SHA-256 and install it into OUT: the binary at OUT/skippy and its native
# runtime at OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT
set -euo pipefail
TAG=qm-v0.80.18-7
VARIANT=${1:?variant}
OUT=${2:?output folder}
case "$VARIANT" in
  cpu)    SHA=1e3915974bb763f57a2ba04b6f204d8045da88016d0ccd166b8622952596bb50 ;;
  vulkan) SHA=84b68d65651534ea8893a1dfb0b405c6b76e54150a5719f08f732fd02b1a9581 ;;
  cuda)   SHA=17185869b5452ff64a05d46693857bfa83f4d091823b782e3a5352e1fe9f2620 ;;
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
cp "$WORK/$NAME/skippy" "$WORK/$NAME/LICENSE" "$OUT/"
cp -a "${runtimes[0]}" "$OUT/runtime"
echo "Skippy $TAG ($VARIANT) installed in $OUT"
