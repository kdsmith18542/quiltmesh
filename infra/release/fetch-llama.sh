#!/usr/bin/env bash
# Fetch the pinned official llama.cpp build for one platform, verify its
# SHA-256 and copy llama-server with its libraries into app/src-tauri/llama/.
# On Linux and Windows the Vulkan backend library from the same release goes
# into llama/gpu/: it is loaded only when the daemon asks for GPU offload
# (GGML_BACKEND_PATH), so a CPU retry after a GPU failure never loads it.
# macOS builds include Metal in llama-server itself.
# Usage: fetch-llama.sh linux|windows|macos
set -euo pipefail
TAG=b13559
case "${1:?platform}" in
  linux)   ASSET=llama-$TAG-bin-ubuntu-x64.tar.gz;  SHA=d631ae492143ce7c059d2625c33a729a91aa22a75b2c14392dee2ccea6b79ecb
           GPU_ASSET=llama-$TAG-bin-ubuntu-vulkan-x64.tar.gz; GPU_SHA=54c47b58beee834979eab8ea12c7aa6a79c899b93dce2e9dc19c5991dd9c5a6f
           GPU_LIB=libggml-vulkan.so ;;
  windows) ASSET=llama-$TAG-bin-win-cpu-x64.zip;    SHA=12006875947be52fd210d0b764162e86838ad7624d6e837f9978f5da8a8c8344
           GPU_ASSET=llama-$TAG-bin-win-vulkan-x64.zip; GPU_SHA=4d21c498e36e6ae685ad5a42deffb3b1824957e4fce7b522069fa341ee137031
           GPU_LIB=ggml-vulkan.dll ;;
  macos)   ASSET=llama-$TAG-bin-macos-arm64.tar.gz; SHA=59fdff6b7407771bbeb3cfe7122fcb908193905ff8b2046467a87391c9f19d44
           GPU_ASSET= ;;
  *) echo "unknown platform $1" >&2; exit 2 ;;
esac
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
curl -fsSL --retry 3 -o "$WORK/$ASSET" "https://github.com/ggml-org/llama.cpp/releases/download/$TAG/$ASSET"
echo "$SHA  $WORK/$ASSET" | sha256sum -c -
mkdir -p "$WORK/x"
case "$ASSET" in
  *.zip)
    if command -v unzip >/dev/null; then (cd "$WORK/x" && unzip -q "../$ASSET")
    else 7z x -y -bd -o"$WORK/x" "$WORK/$ASSET" >/dev/null; fi ;;
  *)     tar xzf "$WORK/$ASSET" -C "$WORK/x" ;;
esac
SRC=$(dirname "$(find "$WORK/x" -type f \( -name llama-server -o -name llama-server.exe \) | head -1)")
OUT="$ROOT/app/src-tauri/llama"
rm -rf "$OUT" && mkdir -p "$OUT"
# llama-server, the shared libraries it loads, and the licences. Libraries
# are kept once, under the name the loader asks for: version symlinks
# (libfoo.so.1, libfoo.1.dylib) are copied as files, while development
# symlinks (libfoo.so) and fully versioned files (libfoo.so.1.2.0) are
# skipped. Libraries of the other llama.cpp tools are left out.
for f in "$SRC"/*; do
  b=$(basename "$f")
  case "$b" in
    *llama-server-impl*) ;;
    *llama-*-impl*) continue ;;
  esac
  case "$b" in
    llama-server|llama-server.exe|LICENSE*|*.dll) cp "$f" "$OUT/$b" ;;
    *.so|*.so.*|*.dylib)
      if [ -L "$f" ]; then
        case "$b" in *.so|lib*[!0-9].dylib) continue ;; esac
        cp -L "$f" "$OUT/$b"
      else
        if echo "$b" | grep -Eq '\.so\.[0-9]+\.[0-9]+|\.[0-9]+\.[0-9]+\.[0-9]+\.dylib$'; then continue; fi
        cp "$f" "$OUT/$b"
      fi ;;
  esac
done
test -f "$OUT/llama-server" || test -f "$OUT/llama-server.exe"
if [ "$1" = windows ]; then
  # llama-server and its DLLs link against the Visual C++ runtime, which a
  # clean Windows install lacks.
  "$(dirname "$0")/add-vc-runtime.sh" "$OUT"
fi
if [ -n "$GPU_ASSET" ]; then
  curl -fsSL --retry 3 -o "$WORK/$GPU_ASSET" "https://github.com/ggml-org/llama.cpp/releases/download/$TAG/$GPU_ASSET"
  echo "$GPU_SHA  $WORK/$GPU_ASSET" | sha256sum -c -
  mkdir -p "$WORK/g"
  case "$GPU_ASSET" in
    *.zip)
      if command -v unzip >/dev/null; then (cd "$WORK/g" && unzip -q "../$GPU_ASSET")
      else 7z x -y -bd -o"$WORK/g" "$WORK/$GPU_ASSET" >/dev/null; fi ;;
    *)     tar xzf "$WORK/$GPU_ASSET" -C "$WORK/g" ;;
  esac
  LIB=$(find "$WORK/g" -name "$GPU_LIB" | head -1)
  test -n "$LIB" || { echo "missing $GPU_LIB in $GPU_ASSET" >&2; exit 1; }
  mkdir -p "$OUT/gpu"
  cp -L "$LIB" "$OUT/gpu/$GPU_LIB"
  # The Vulkan library needs libggml-base.so.1 from the parent folder. At
  # run time llama-server has already loaded it, but AppImage bundling
  # resolves each library on its own, so add the parent folder to its
  # search path.
  case "$GPU_LIB" in
    *.so)
      command -v patchelf >/dev/null || { echo "patchelf is required" >&2; exit 1; }
      patchelf --set-rpath '$ORIGIN:$ORIGIN/..' "$OUT/gpu/$GPU_LIB" ;;
  esac
fi
echo "llama.cpp $TAG ($1): $(find "$OUT" -type f | wc -l) files"
