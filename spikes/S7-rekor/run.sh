#!/bin/sh
# S7 Rekor spike. Submits one public, permanent DSSE entry unless -submit=false.
set -eu
cd "$(dirname "$0")"
go build -o /tmp/s7rekor .
exec /tmp/s7rekor -work /tmp/s7-rekor "$@"
