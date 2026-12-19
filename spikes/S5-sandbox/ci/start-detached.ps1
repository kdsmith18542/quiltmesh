# start-detached.ps1 LOG EXE ARGS... — start a program that outlives this
# CI step. The Windows runner ends each step's processes when the step
# finishes; a process started through WMI is not one of them. The step's
# QUILTMESH_RELAYS is passed on; output goes to LOG. Prints the PID of
# the wrapper (stop it with: taskkill /T /F /PID <pid>).
param([string]$Log, [string]$Exe, [Parameter(ValueFromRemainingArguments = $true)][string[]]$Rest)
$args2 = ($Rest | ForEach-Object { if ($_ -match '\s') { "`"$_`"" } else { $_ } }) -join ' '
$cmd = "cmd /c set QUILTMESH_RELAYS=$env:QUILTMESH_RELAYS&& `"$Exe`" $args2 > `"$Log`" 2>&1"
$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $cmd }
if ($r.ReturnValue -ne 0) { throw "Win32_Process.Create failed: $($r.ReturnValue)" }
$r.ProcessId
