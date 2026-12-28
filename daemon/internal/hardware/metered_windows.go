//go:build windows

package hardware

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func detectMetered() MeteredState {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	script := `$p=[Windows.Networking.Connectivity.NetworkInformation,Windows.Networking.Connectivity,ContentType=WindowsRuntime]::GetInternetConnectionProfile(); if ($p -ne $null) { $c=$p.GetConnectionCost(); if ($c -ne $null) { $c.NetworkCostType.ToString() } }`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return MeteredUnknown
	}
	return parseWindowsMetered(string(out))
}

func parseWindowsMetered(out string) MeteredState {
	v := strings.ToLower(strings.TrimSpace(out))
	switch {
	case strings.Contains(v, "fixed") || strings.Contains(v, "variable") || v == "1" || v == "2":
		return MeteredYes
	case strings.Contains(v, "unrestricted") || v == "0":
		return MeteredNo
	default:
		return MeteredUnknown
	}
}
