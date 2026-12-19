#!/usr/bin/env bash
# wait-artifact.sh NAME DIR — wait for an artifact of this workflow run
# (uploaded by the other job) and unpack it into DIR. Needs GH_TOKEN.
set -euo pipefail
name=$1 dir=$2
for _ in $(seq 1 180); do
  id=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/artifacts" \
    --jq ".artifacts[] | select(.name==\"$name\") | .id" || true)
  if [ -n "$id" ]; then
    gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" > "$RUNNER_TEMP/$name.zip"
    mkdir -p "$dir" && unzip -o -q "$RUNNER_TEMP/$name.zip" -d "$dir"
    echo "got $name"
    exit 0
  fi
  sleep 5
done
echo "timed out waiting for $name" >&2
exit 1
