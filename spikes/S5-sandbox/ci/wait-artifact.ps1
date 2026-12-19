# wait-artifact.ps1 NAME DIR — wait for an artifact of this workflow run
# (uploaded by the other job) and unpack it into DIR. Needs GH_TOKEN.
param([string]$Name, [string]$Dir)
$ErrorActionPreference = "Stop"
for ($i = 0; $i -lt 180; $i++) {
  $id = gh api "repos/$env:GITHUB_REPOSITORY/actions/runs/$env:GITHUB_RUN_ID/artifacts" --jq ".artifacts[] | select(.name==`"$Name`") | .id"
  if ($id) {
    $zip = Join-Path $env:RUNNER_TEMP "$Name.zip"
    Invoke-WebRequest -Headers @{ Authorization = "Bearer $env:GH_TOKEN" } -Uri "https://api.github.com/repos/$env:GITHUB_REPOSITORY/actions/artifacts/$id/zip" -OutFile $zip
    Expand-Archive -Force $zip $Dir
    "got $Name"
    exit 0
  }
  Start-Sleep 5
}
throw "timed out waiting for $Name"
