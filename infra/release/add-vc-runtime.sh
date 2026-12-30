#!/usr/bin/env bash
# Copy the Visual C++ runtime DLLs next to Windows binaries that link them.
# A clean Windows install does not have these DLLs, and the loader looks in
# the executable's own directory first.
# Usage: add-vc-runtime.sh DIR...
set -euo pipefail
[ "$#" -gt 0 ] || { echo "usage: add-vc-runtime.sh DIR..." >&2; exit 2; }

vc_dirs=()
shopt -s nullglob
vc_dirs+=("/c/Program Files/Microsoft Visual Studio/2022/"*"/VC/Redist/MSVC/"*"/x64/Microsoft.VC143.CRT")
vc_dirs+=("/c/Program Files/Microsoft Visual Studio/2022/"*"/VC/Redist/MSVC/"*"/x64/Microsoft.VC143.OpenMP")
vc_dirs+=("/c/Windows/System32")
shopt -u nullglob
[ "${#vc_dirs[@]}" -gt 0 ] || { echo "no Visual C++ runtime directories found" >&2; exit 1; }

for dir in "$@"; do
  [ -d "$dir" ] || { echo "not a directory: $dir" >&2; exit 1; }
  for dll in vcruntime140.dll vcruntime140_1.dll msvcp140.dll vcomp140.dll; do
    src=""
    for d in "${vc_dirs[@]}"; do
      if [ -f "$d/$dll" ]; then
        src="$d/$dll"
        break
      fi
    done
    [ -n "$src" ] || { echo "missing Visual C++ runtime DLL $dll" >&2; exit 1; }
    cp "$src" "$dir/$dll"
  done
done
