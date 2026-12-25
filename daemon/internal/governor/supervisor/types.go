// Package supervisor launches the Quiltmesh daemon under OS resource limits
// and a sandbox where the platform adapter supports them, and reports which
// layers are actually enforced or degraded. Linux uses cgroup v2 + Landlock +
// seccomp; Windows uses Job Object limits + a memory-limit watchdog +
// AppContainer isolation with named-pipe APIs and a separate uncapped
// local-executor helper Job; macOS uses Seatbelt + background QoS + a
// libproc/cgo process watchdog with a watchdog-excluded local-executor helper.
package supervisor

import (
	"fmt"
	"strings"
)

// LayerStatus is the honest enforcement state of one supervisor layer.
type LayerStatus string

const (
	StatusEnforced    LayerStatus = "enforced"
	StatusDegraded    LayerStatus = "degraded"
	StatusUnavailable LayerStatus = "unavailable"
)

// Layer reports one supervisor mechanism.
type Layer struct {
	Name   string      `json:"name"`
	Status LayerStatus `json:"status"`
	Reason string      `json:"reason,omitempty"`
}

// Report is metadata-only supervisor state exported in logs, watchdog status
// and the daemon API status. It contains no prompts, keys or user data.
type Report struct {
	Platform         string   `json:"platform"`
	Mode             string   `json:"mode"` // enforced | degraded | unavailable
	Layers           []Layer  `json:"layers"`
	LandlockABI      int      `json:"landlockAbi,omitempty"`
	CPULimitPct      float64  `json:"cpuLimitPct,omitempty"`
	MemoryLimitMiB   uint64   `json:"memoryLimitMiB,omitempty"`
	MemoryLimitBytes uint64   `json:"memoryLimitBytes,omitempty"`
	TasksMax         int      `json:"tasksMax,omitempty"`
	BindPort         uint16   `json:"bindPort,omitempty"`
	ExtraBindPorts   []uint16 `json:"extraBindPorts,omitempty"`
	ConnectPorts     []uint16 `json:"connectPorts,omitempty"`
	GPU              bool     `json:"gpu,omitempty"`
	Supervised       bool     `json:"supervised"`
}

// LayerStatusOf returns the status of a named layer, or unavailable if absent.
func (r Report) LayerStatusOf(name string) (Layer, bool) {
	for _, l := range r.Layers {
		if l.Name == name {
			return l, true
		}
	}
	return Layer{}, false
}

// Unconfined names the layer that is missing if this process can reach any file
// or open any kind of socket, or returns "". Such a process must not compute
// for strangers. An older kernel that enforces only part of a layer passes.
func (r Report) Unconfined() string {
	if r.Platform != "linux" {
		return ""
	}
	for _, name := range []string{"landlock", "seccomp"} {
		if l, ok := r.LayerStatusOf(name); !ok || l.Status == StatusUnavailable {
			return name
		}
	}
	return ""
}

// FinalizeReport computes the overall mode honestly: all layers enforced ->
// enforced; at least one layer enforced -> degraded; none -> unavailable.
func FinalizeReport(r Report) Report {
	enforced := 0
	for _, l := range r.Layers {
		if l.Status == StatusEnforced {
			enforced++
		}
	}
	switch {
	case len(r.Layers) > 0 && enforced == len(r.Layers):
		r.Mode = "enforced"
	case enforced > 0:
		r.Mode = "degraded"
	default:
		r.Mode = "unavailable"
	}
	return r
}

// Summary returns a compact log/UI-safe line describing layer status.
func (r Report) Summary() string {
	parts := make([]string, 0, len(r.Layers))
	for _, l := range r.Layers {
		part := l.Name + "=" + string(l.Status)
		if l.Name == "landlock" && r.LandlockABI > 0 {
			part += fmt.Sprintf("(abi=%d)", r.LandlockABI)
		}
		if l.Reason != "" {
			part += "[" + l.Reason + "]"
		}
		parts = append(parts, part)
	}
	return fmt.Sprintf("mode=%s %s", r.Mode, strings.Join(parts, " "))
}

// LaunchOptions are the resource/sandbox limits for a supervised launch.
type LaunchOptions struct {
	// CPUPct is the cgroup CPU quota as percent of total CPU time across all
	// cores (S5 convention: 10 = 10% of the machine; zero disables CPUQuota).
	CPUPct float64
	// MemoryMiB is the cgroup hard memory limit in MiB (zero disables).
	MemoryMiB uint64
	// MemoryBytes optionally specifies the memory limit in bytes (preferred
	// when derived from the governor envelope; overrides MemoryMiB).
	MemoryBytes uint64
	// TasksMax caps processes+threads (zero disables).
	TasksMax int
	// ExtraConnectPorts/ExtraReadOnly augment values derived from daemon args.
	ExtraConnectPorts []uint16
	ExtraReadOnly     []string
}

// Limits are live cgroup limits for the daemon/background process cgroup.
type Limits struct {
	CPUPct      float64 // percent of total CPU time across all CPUs
	MemoryBytes uint64
	TasksMax    int
}
