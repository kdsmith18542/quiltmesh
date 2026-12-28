package main

import (
	"context"
	"fmt"
	"io"
)

// lowDiskBytes is less than most models need.
const lowDiskBytes = 5e9

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// runDoctor looks for common problems. It starts no model and turns nothing
// on; in Shared mode it asks the daemon whether a tracker answers.
func runDoctor(ctx context.Context, stateDir string) (*result, int) {
	var checks []check
	code := 0
	add := func(name string, ok bool, detail string) {
		checks = append(checks, check{name, ok, detail})
		if !ok && code == 0 {
			code = exitFailed
		}
	}
	var s status
	c, err := connect(stateDir)
	if err == nil {
		err = c.get(ctx, "/api/status", &s)
	}
	if err != nil {
		code = exitCode(err)
		add("Daemon", false, err.Error())
	} else {
		add("Daemon", true, "running, version "+s.Version)
		add("Disk", s.Device.DiskFreeBytes >= lowDiskBytes, size(float64(s.Device.DiskFreeBytes))+" free")
		if s.Mode != "shared" {
			add("Shared mode", true, "off")
		} else {
			if _, err := runCapacity(ctx, c, nil); err != nil {
				add("Shared mode", false, err.Error())
			} else {
				add("Shared mode", true, "on, and a tracker answers")
			}
			if text := describeHelp(s.Help); text != "" {
				add("Helping", !helpProblem(s.Help), text)
			}
		}
	}
	return &result{map[string]any{"checks": checks}, func(w io.Writer) {
		table(w, func(row func(...string)) {
			for _, c := range checks {
				mark := "ok"
				if !c.OK {
					mark = "PROBLEM"
				}
				row(mark, c.Name, c.Detail)
			}
		})
		if code == 0 {
			fmt.Fprintln(w, "\nNo problems found.")
		}
	}}, code
}

// helpProblem reports whether a donor needs attention, unlike one that waits or
// pauses as it should.
func helpProblem(h *help) bool {
	switch h.State {
	case "waiting", "helping":
		return h.Reason != ""
	case "unseen", "too_small", "no_disk":
		return true
	}
	return false
}
