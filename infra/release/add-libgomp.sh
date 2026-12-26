#!/usr/bin/env bash
# Copy the build system's OpenMP library (libgomp.so.1) next to the bundled
# programs that need it. A minimal Linux install does not have it, and each
# program looks in its own folder first. Its licence goes with it: GPL-3 with
# the GCC Runtime Library Exception.
# Usage: add-libgomp.sh DIR...
set -euo pipefail
[ "$#" -gt 0 ] || { echo "usage: add-libgomp.sh DIR..." >&2; exit 2; }
LIB=$(ldconfig -p | awk '$1 == "libgomp.so.1" && /x86-64/ && !seen++ { print $NF }')
NOTICE=/usr/share/doc/libgomp1/copyright
[ -n "$LIB" ] && [ -f "$NOTICE" ] || { echo "install libgomp1 first" >&2; exit 1; }
for dir in "$@"; do
  test -f "$dir/libggml-base.so.1" || { echo "no llama.cpp libraries in $dir" >&2; exit 1; }
  cp -L "$LIB" "$dir/libgomp.so.1"
  cp -L "$NOTICE" "$dir/LICENSE-libgomp"
done
echo "libgomp.so.1 added to $# folder(s)"
