package main

import (
	"context"
	"log"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/linkspeed"
)

const (
	linkTick = 30 * time.Second
	// linkRetry is the wait after a failed measurement.
	linkRetry = time.Hour
)

// linkMeter gives the speeds that sharing limits are a percentage of: those
// set by flag, or else the measured ones.
type linkMeter struct {
	*linkspeed.Meter
	up, down float64
}

func newLinkMeter(base, stateDir string, up, down float64) *linkMeter {
	return &linkMeter{Meter: linkspeed.New(base, stateDir), up: up, down: down}
}

func (l *linkMeter) uplink() float64 {
	if l.up > 0 {
		return l.up
	}
	up, _ := l.Capacity()
	return up
}

func (l *linkMeter) downlink() float64 {
	if l.down > 0 {
		return l.down
	}
	_, down := l.Capacity()
	return down
}

// keepMeasured measures when a measurement is due and may runs now, until ctx
// ends.
func (l *linkMeter) keepMeasured(ctx context.Context, tick time.Duration, may func() bool) {
	if l.up > 0 && l.down > 0 {
		return
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var rest time.Time
	for {
		if now := time.Now(); !now.Before(rest) && l.Due(now) && may() {
			if _, err := l.Measure(ctx); err != nil && ctx.Err() == nil {
				log.Printf("connection speed not measured: %v", err)
				rest = now.Add(linkRetry)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mayMeasureLink reports whether this PC shares something and may do so now.
// A download under way would make the connection look slower.
func mayMeasureLink(gov governor.Controller, guards governor.GuardState, dl *download.Manager) bool {
	env := gov.Envelope()
	if !env.Resources.Network.Enabled && (!env.SharedMode || env.SharePct <= 0) {
		return false
	}
	if ok, _ := gov.GuardsAllowed(guards); !ok {
		return false
	}
	return !downloading(dl)
}

func downloading(dl *download.Manager) bool {
	for _, job := range dl.Jobs() {
		if job.Status == download.StatusDownloading {
			return true
		}
	}
	return false
}
