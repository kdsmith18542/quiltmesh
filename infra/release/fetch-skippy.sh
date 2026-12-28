#!/usr/bin/env bash
# Fetch the pinned Skippy build for donor stage chains (Linux or Windows
# x86_64), verify its SHA-256 and install it into OUT: the binary at
# OUT/skippy (OUT/skippy.exe on Windows) and its native runtime at
# OUT/runtime, for the daemon's -skippy and -skippy-runtime flags.
# SKIPPY_BASE_URL names another copy of the releases; the hash still applies.
# Usage: fetch-skippy.sh cpu|vulkan|cuda OUT [linux|windows]
set -euo pipefail
TAG=qm-v0.80.18-14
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
  linux:cpu)     SHA=36e9ca657b81fefa0c8de1cdd4888ece3eb85b8a71db97445c0f4f6a8448932f ;;
  linux:vulkan)  SHA=4cf00ed039a885930d5c66c9c267716d21f28b79efb45577c465c2f6d6370a89 ;;
  linux:cuda)    SHA=fd29e9f868b0b056100420625d5fe7102f47aa3b170d37f85fb7fd195756a87b ;;
  windows:cpu)   SHA=879bc16091042e9e32194dab7c0c5b2306b01ffcfade0ae667d388b5bae330a6 ;;
  windows:vulkan) SHA=4e90e21178ef10cb8afdc44c702a8246c086c78552d35cb1ef1958c3a9136e6d ;;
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
  vc_dirs=()
  shopt -s nullglob
  vc_dirs+=("/c/Program Files/Microsoft Visual Studio/2022/"*"/VC/Redist/MSVC/"*"/x64/Microsoft.VC143.CRT")
  vc_dirs+=("/c/Program Files/Microsoft Visual Studio/2022/"*"/VC/Redist/MSVC/"*"/x64/Microsoft.VC143.OpenMP")
  vc_dirs+=("/c/Windows/System32")
  shopt -u nullglob
  for dll in vcruntime140.dll vcruntime140_1.dll msvcp140.dll vcomp140.dll; do
    src=""
    for d in "${vc_dirs[@]}"; do
      if [ -f "$d/$dll" ]; then
        src="$d/$dll"
        break
      fi
    done
    [ -n "$src" ] || { echo "missing Visual C++ runtime DLL $dll" >&2; exit 1; }
    cp "$src" "$OUT/$dll"
    if [ -d "$OUT/runtime/lib" ]; then
      cp "$src" "$OUT/runtime/lib/$dll"
    fi
  done
fi
echo "Skippy $TAG ($VARIANT, $PLATFORM) installed in $OUT"
if [ "$PLATFORM" = linux ] && ! ldconfig -p 2>/dev/null | grep 'libgomp\.so\.1 ' >/dev/null; then
  echo "Skippy also needs libgomp.so.1; on Ubuntu or Debian, install libgomp1" >&2
fi
