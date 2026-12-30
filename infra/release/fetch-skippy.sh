#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux or Windows
# x86_64), verify its SHA-256 and install it into OUT: the binary at
# OUT/skippy (OUT/skippy.exe on Windows) and its native runtime at
# OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT [linux|windows]
set -euo pipefail
TAG=qm-v0.80.18-16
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
  linux:cpu)     SHA=bc1d425d1dd7b7a6c928a58c762ea6b5b489ab9e8c783748b01275f631f5f866 ;;
  linux:vulkan)  SHA=2ee4d1422aeb77fad4215fdfcab8dd5c74e54f23e7ff5a15c62df6c2763eda08 ;;
  linux:cuda)    SHA=08f5e98f550a3e1c4d9c9352404f84e14dd08b9e681ac0aa2217229c424a570b ;;
  windows:cpu)   SHA=304ace7cf2a309c1f41480eb0750d3e3578ee68091a32b476f7afeb810f0a60f ;;
  windows:vulkan) SHA=6341bad2cd4245b2f3b56a08c56e71692f3a58f950bf0b0d14fce06d1396e4cd ;;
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
