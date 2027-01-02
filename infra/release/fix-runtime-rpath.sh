#!/usr/bin/env bash
# AppImage packaging adds $ORIGIN to the search path of a library that lacks
# it. That changes the file, and Skippy then refuses its runtime because a
# checksum in manifest.json no longer matches. Set the same search path before
# packaging and record the new checksums, so packaging leaves the files alone.
# Usage: fix-runtime-rpath.sh RUNTIME_DIR...
set -euo pipefail
[ "$#" -gt 0 ] || { echo "usage: fix-runtime-rpath.sh RUNTIME_DIR..." >&2; exit 2; }
command -v patchelf >/dev/null || { echo "patchelf is required" >&2; exit 1; }
for dir in "$@"; do
  manifest=$dir/manifest.json
  test -f "$manifest" || { echo "no manifest in $dir" >&2; exit 1; }
  count=0
  for lib in "$dir"/lib/glibc-hwcaps/*/*.so*; do
    test -f "$lib" || { echo "no processor libraries in $dir" >&2; exit 1; }
    rpath=$(patchelf --print-rpath "$lib")
    case ":$rpath:" in *':$ORIGIN:'*) continue ;; esac
    old=$(sha256sum "$lib" | cut -d' ' -f1)
    patchelf --set-rpath "${rpath:+$rpath:}\$ORIGIN" "$lib"
    new=$(sha256sum "$lib" | cut -d' ' -f1)
    # Copies of one library share a checksum, so the first copy replaces all.
    grep -qE "$old|$new" "$manifest" || { echo "$lib is not in $manifest" >&2; exit 1; }
    sed -i "s/$old/$new/g" "$manifest"
    count=$((count + 1))
  done
  echo "$count libraries given \$ORIGIN in $dir"
done
