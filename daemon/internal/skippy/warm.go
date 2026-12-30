//go:build linux || windows

package skippy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// ErrFull reports a loaded stage without room for another chain, or one that the
// chain cannot use while others do.
var ErrFull = errors.New("skippy: the loaded stage has no place for this chain")

// WarmPool keeps one loaded stage alive between chains, which up to its number
// of places use at once. It is reused only for the same model, stage geometry and
// context; changing any of them reloads the worker once no chain uses it. The
// pool is owned by one donor plan.
type WarmPool struct {
	idle time.Duration
	// starting is held while a worker is replaced.
	starting sync.Mutex

	mu      sync.Mutex
	worker  *worker
	timer   *time.Timer
	users   int  // chains using worker
	retired bool // worker takes no more chains
	closed  bool
}

// NewWarmPool creates a stage pool. An idle duration <= 0 keeps the worker
// loaded until Close.
func NewWarmPool(idle time.Duration) *WarmPool {
	return &WarmPool{idle: idle}
}

// sameStage reports whether a worker loaded for a and x can also serve y. What
// only a reload could change, such as the draft or the number of places, is left
// out.
func sameStage(a, b Options, x, y Job) bool {
	return a.Binary == b.Binary && a.RuntimeDir == b.RuntimeDir && a.Selection == b.Selection &&
		a.Model == b.Model && a.ModelID == b.ModelID && a.ModelSHA256 == b.ModelSHA256 && a.GPULayers == b.GPULayers &&
		a.GPU == b.GPU && a.WorkDir == b.WorkDir && a.PortBase == b.PortBase &&
		x.Keep == y.Keep && x.Chain == y.Chain && x.Stage == y.Stage &&
		x.Count == y.Count && x.LayerStart == y.LayerStart && x.LayerEnd == y.LayerEnd &&
		x.Context == y.Context && slices.Equal(x.Splits, y.Splits)
}

// Acquire returns a chain's use of a loaded worker, starting one when there is
// none or the stage shape changed. resumed is told the worker PID on Ready so the
// current chain lease records and meters it.
func (p *WarmPool) Acquire(o Options, j Job, resumed func(pid int) error) (sharednode.ChainWorker, error) {
	p.starting.Lock()
	defer p.starting.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("skippy: warm pool closed")
	}
	if w := p.worker; w != nil && (p.users > 0 || w.alive()) {
		same := w.alive() && !p.retired && sameStage(w.opts, o, w.job, j)
		if p.users > 0 && (!same || p.users >= w.job.places()) {
			p.mu.Unlock()
			return nil, ErrFull
		}
		if p.users > 0 || same && w.opts.Draft == o.Draft && w.opts.Threads == o.Threads && w.job.places() == j.places() {
			c := p.chatLocked(w, j, false, resumed)
			p.mu.Unlock()
			return c, nil
		}
	}
	old := p.takeLocked()
	p.mu.Unlock()
	if old != nil {
		old.Close()
	}
	w, err := newWorker(context.Background(), o, j)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		w.Close()
		return nil, errors.New("skippy: warm pool closed")
	}
	p.worker = w
	c := p.chatLocked(w, j, true, resumed)
	p.mu.Unlock()
	return c, nil
}

func (p *WarmPool) chatLocked(w *worker, j Job, fresh bool, resumed func(pid int) error) *chat {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.users++
	return newChat(w, j, fresh, resumed, func() { p.release(w) })
}

// takeLocked empties the pool and returns the worker it held.
func (p *WarmPool) takeLocked() *worker {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	w := p.worker
	p.worker, p.users, p.retired = nil, 0, false
	return w
}

// Discard stops the loaded worker but keeps the pool usable for a fresh load.
func (p *WarmPool) Discard() {
	p.mu.Lock()
	w := p.takeLocked()
	p.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

// Retire stops the loaded worker as soon as no chain uses it, and gives it no
// more chains until then.
func (p *WarmPool) Retire() {
	p.mu.Lock()
	if p.worker != nil && p.users > 0 {
		p.retired = true
		p.mu.Unlock()
		return
	}
	w := p.takeLocked()
	p.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

// Close discards the loaded worker and refuses further Acquire calls.
func (p *WarmPool) Close() {
	p.mu.Lock()
	p.closed = true
	w := p.takeLocked()
	p.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

func (p *WarmPool) release(w *worker) {
	p.mu.Lock()
	if p.worker != w {
		p.mu.Unlock()
		return
	}
	if p.users--; p.users > 0 {
		p.mu.Unlock()
		return
	}
	if p.retired {
		p.takeLocked()
		p.mu.Unlock()
		w.Close()
		return
	}
	defer p.mu.Unlock()
	if p.idle <= 0 {
		return
	}
	p.timer = time.AfterFunc(p.idle, func() {
		p.mu.Lock()
		if p.worker != w || p.users > 0 {
			p.mu.Unlock()
			return
		}
		p.takeLocked()
		p.mu.Unlock()
		w.Close()
	})
}
