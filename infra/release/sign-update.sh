#!/usr/bin/env bash
# Signs a release's installers for the in-app updater and writes updates.json.
# The update key never goes to CI: run this on the computer that holds it.
#
#   QUILTMESH_UPDATE_KEY=<key file> infra/release/sign-update.sh <tag> <out.json> [dir]
#
# With [dir] the installers are taken from there; otherwise they are downloaded
# from the release and checked against its SHA256SUMS. Publishing the written
# file is a separate step.
set -euo pipefail

tag=${1:?usage: sign-update.sh <tag> <out.json> [dir]}
out=${2:?usage: sign-update.sh <tag> <out.json> [dir]}
key=${QUILTMESH_UPDATE_KEY:?set QUILTMESH_UPDATE_KEY to the update key file}
repo=kdsmith18542/quiltmesh
root=$(cd "$(dirname "$0")/../.." && pwd)
tauri=$root/app/node_modules/.bin/tauri
[ -x "$tauri" ] || { echo "run npm ci in app/ first" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if [ -n "${3:-}" ]; then
  cp "$3"/Quiltmesh_* "$work"/
else
  gh release download "$tag" -R "$repo" -D "$work"
  (cd "$work" && sha256sum --check --ignore-missing --strict SHA256SUMS)
fi

if [ -z "${TAURI_SIGNING_PRIVATE_KEY_PASSWORD+set}" ]; then
  read -rsp "Update key password: " TAURI_SIGNING_PRIVATE_KEY_PASSWORD
  echo
fi
export TAURI_SIGNING_PRIVATE_KEY_PASSWORD

# updater platform name : installer file name ending
platforms="linux-x86_64-appimage:_amd64.AppImage
linux-x86_64-deb:_amd64.deb
windows-x86_64-nsis:_x64-setup.exe
windows-x86_64-msi:_x64_en-US.msi"

version=
: >"$work/entries"
while IFS=: read -r platform suffix; do
  files=("$work"/Quiltmesh_*"$suffix")
  [ -f "${files[0]}" ] && [ ${#files[@]} = 1 ] || { echo "need exactly one *$suffix" >&2; exit 1; }
  name=$(basename "${files[0]}")
  v=${name#Quiltmesh_}
  v=${v%"$suffix"}
  [ -z "$version" ] || [ "$v" = "$version" ] || { echo "installers differ in version" >&2; exit 1; }
  version=$v
  # The version goes into the signature, so it cannot be offered as another one.
  "$tauri" signer sign --private-key-path "$key" --app-version "$version" "${files[0]}" >/dev/null
  printf '%s\t%s\t%s\n' "$platform" "$name" "$(cat "${files[0]}.sig")" >>"$work/entries"
done <<<"$platforms"

python3 -I - "$work/entries" "$version" "https://github.com/$repo/releases/download/$tag" "$out" <<'PY'
import datetime, json, sys

entries, version, base, out = sys.argv[1:]
platforms = {}
for line in open(entries):
    platform, name, signature = line.rstrip("\n").split("\t")
    platforms[platform] = {"url": f"{base}/{name}", "signature": signature}
now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
with open(out, "w") as f:
    json.dump({"version": version, "pub_date": now, "platforms": platforms}, f, indent=2)
    f.write("\n")
PY
echo "wrote $out for version $version"
