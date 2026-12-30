//go:build !linux && !windows

package skippy

import (
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// WarmPool is Linux-only; other systems cannot donate chain stages.
type WarmPool struct{}

func NewWarmPool(time.Duration) *WarmPool { return &WarmPool{} }

func (p *WarmPool) Acquire(Options, Job, func(int) error) (sharednode.ChainWorker, error) {
	return nil, errNotLinux
}

func (p *WarmPool) Discard() {}

func (p *WarmPool) Retire() {}

func (p *WarmPool) Close() {}
