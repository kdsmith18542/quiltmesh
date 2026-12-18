//go:build windows

package hardware

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func detectMetered() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	script := `$p=[Windows.Networking.Connectivity.NetworkInformation,Windows.Networking.Connectivity,ContentType=WindowsRuntime]::GetInternetConnectionProfile(); if ($p -ne $null) { $c=$p.GetConnectionCost(); if ($c -ne $null) { $c.NetworkCostType.ToString() } }`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(string(out)))
	return strings.Contains(v, "fixed") || strings.Contains(v, "variable") || v == "1" || v == "2"
}
