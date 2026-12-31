#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux or Windows
# x86_64), verify its SHA-256 and install it into OUT: the binary at
# OUT/skippy (OUT/skippy.exe on Windows) and its native runtime at
# OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT [linux|windows]
set -euo pipefail
TAG=qm-v0.80.18-17
VARIANT=${1:?variant}
OUT=${2:?output folder}
PLATFORM=${3:-}
if [ -z "$PLATFORM" ]; then
  case "$(uname -s)" in
    Linux*) PLATFORM=linux ;;
    MINGW*|MSYS*|CYGWIN*) PLATFORM=windows ;;
    *) echo "unsupported host $(uname -s); pass linux or windows" >&2; exit 2 ;;
  esac
fi
case "$PLATFORM:$VARIANT" in
  linux:cpu)     SHA=847ec39efa070ef98bc057b078d716f7852a9bf1d56eb0b489cc6bbe68b3806f ;;
  linux:vulkan)  SHA=e24d13b74b03405b8e65644fac6afb7f2fd0245ad7b8894b182f38965765da26 ;;
  linux:cuda)    SHA=31824fb7761d28a5ef65de684369448aa8d8bfceb1f26e8ae610d324083b8ec3 ;;
  windows:cpu)   SHA=f9e668126cc2d2f799024ed2352c6619b3c6f8c918238421ea176a94e46a0aae ;;
  windows:vulkan) SHA=32de44ccc0c165656fbb2f7c7617506cd28785a5817fb4a4445d0d3a4c2bbd7c ;;
  *) echo "no pinned hash for $VARIANT on $PLATFORM" >&2; exit 2 ;;
esac
case "$PLATFORM" in
  linux)   BIN=skippy ;;
  windows) BIN=skippy.exe ;;
  *) echo "unsupported platform $PLATFORM" >&2; exit 2 ;;
esac
# OUT is replaced whole, so it must be new, empty or an earlier install.
if [ -n "$(ls -A "$OUT" 2>/dev/null)" ] && [ ! -f "$OUT/$BIN" ]; then
  echo "$OUT is not a Skippy install; choose another folder" >&2
  exit 1
fi
NAME=skippy-$TAG-$PLATFORM-x86_64-$VARIANT
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
BASE=${SKIPPY_BASE_URL:-https://github.com/kdsmith18542/Skippy-QM/releases/download}
curl -fsSL --retry 3 -o "$WORK/$NAME.tar.gz" "$BASE/$TAG/$NAME.tar.gz"
echo "$SHA  $WORK/$NAME.tar.gz" | sha256sum -c -
tar xzf "$WORK/$NAME.tar.gz" -C "$WORK"
runtimes=("$WORK/$NAME"/native-runtimes/*/)
[ "${#runtimes[@]}" -eq 1 ] && [ -d "${runtimes[0]}" ] || { echo "expected one native runtime in $NAME" >&2; exit 1; }
test -f "$WORK/$NAME/$BIN"
rm -rf "$OUT" && mkdir -p "$OUT"
cp "$WORK/$NAME/$BIN" "$WORK/$NAME/"LICEN* "$OUT/"
mkdir -p "$OUT/runtime"
cp -a "${runtimes[0]}." "$OUT/runtime/"
if [ "$PLATFORM" = windows ]; then
  # Skippy and its llama.cpp DLLs link dynamically against the Visual C++
  # runtime, which a clean Windows install lacks. Put the redistributable
  # DLLs next to skippy.exe (the loader searches its own directory first).
  vc_out=("$OUT")
  if [ -d "$OUT/runtime/lib" ]; then
    vc_out+=("$OUT/runtime/lib")
  fi
  "$(dirname "$0")/add-vc-runtime.sh" "${vc_out[@]}"
fi
echo "Skippy $TAG ($VARIANT, $PLATFORM) installed in $OUT"
if [ "$PLATFORM" = linux ] && ! ldconfig -p 2>/dev/null | grep 'libgomp\.so\.1 ' >/dev/null; then
  echo "Skippy also needs libgomp.so.1; on Ubuntu or Debian, install libgomp1" >&2
fi
