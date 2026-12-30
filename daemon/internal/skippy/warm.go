//go:build linux || windows

package skippy

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// WarmPool keeps one loaded stage alive between chains. A stage is reused only
// for the same model, stage geometry and context; changing any of them reloads
// the worker. The pool is owned by one donor plan and serves one chain at a
// time.
type WarmPool struct {
	mu     sync.Mutex
	idle   time.Duration
	worker *worker
	timer  *time.Timer
	inUse  bool
	closed bool
}

// NewWarmPool creates a stage pool. An idle duration <= 0 keeps the worker
// loaded until Close.
func NewWarmPool(idle time.Duration) *WarmPool {
	return &WarmPool{idle: idle}
}

func sameStageShape(a, b Options, x, y Job) bool {
	return a.Binary == b.Binary && a.RuntimeDir == b.RuntimeDir && a.Selection == b.Selection &&
		a.Model == b.Model && a.ModelID == b.ModelID && a.ModelSHA256 == b.ModelSHA256 && a.GPULayers == b.GPULayers &&
		a.GPU == b.GPU && a.Threads == b.Threads && a.WorkDir == b.WorkDir &&
		a.PortBase == b.PortBase && a.Draft == b.Draft && x.Keep == y.Keep && x.Chain == y.Chain && x.Stage == y.Stage &&
		x.Count == y.Count && x.LayerStart == y.LayerStart && x.LayerEnd == y.LayerEnd &&
		x.Context == y.Context && slices.Equal(x.Splits, y.Splits)
}

// Acquire returns a chain handle backed by a loaded worker, starting one when
// there is none or the stage shape changed. resumed is told the worker PID on
// Ready so the current chain lease records and meters it.
func (p *WarmPool) Acquire(o Options, j Job, resumed func(pid int) error) (sharednode.ChainWorker, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("skippy: warm pool closed")
	}
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if w := p.worker; w != nil && w.alive() && sameStageShape(w.opts, o, w.job, j) {
		p.inUse = true
		p.mu.Unlock()
		return &warmHandle{w: w, job: j, resumed: resumed, pool: p}, nil
	}
	old := p.worker
	p.worker = nil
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
	p.inUse = true
	p.mu.Unlock()
	return &warmHandle{w: w, job: j, resumed: resumed, pool: p, fresh: true}, nil
}

// Discard stops the loaded worker but keeps the pool usable for a fresh load.
func (p *WarmPool) Discard() {
	p.mu.Lock()
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	w := p.worker
	p.worker = nil
	p.inUse = false
	p.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

// Close discards the loaded worker and refuses further Acquire calls.
func (p *WarmPool) Close() {
	p.mu.Lock()
	p.closed = true
	p.inUse = false
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	w := p.worker
	p.worker = nil
	p.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

func (p *WarmPool) release(w *worker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.worker != w {
		return
	}
	p.inUse = false
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if p.idle <= 0 {
		return
	}
	p.timer = time.AfterFunc(p.idle, func() {
		p.mu.Lock()
		if p.closed || p.inUse || p.worker != w {
			p.mu.Unlock()
			return
		}
		p.worker = nil
		p.timer = nil
		p.mu.Unlock()
		w.Close()
	})
}

type warmHandle struct {
	w       *worker
	job     Job
	resumed func(pid int) error
	pool    *WarmPool
	once    sync.Once
	fresh   bool // the worker was started for this chain

	mu   sync.Mutex
	sink *bridgeSink
}

func (h *warmHandle) SendListener(string) net.Listener {
	s := h.w.attachBridge()
	h.mu.Lock()
	old := h.sink
	h.sink = s
	h.mu.Unlock()
	if old != nil {
		old.Close()
	}
	return s
}

func (h *warmHandle) SendFloor() int { return h.w.SendFloor() }

func (h *warmHandle) SendWhole(sent []byte) bool { return h.w.SendWhole(sent) }

func (h *warmHandle) Farewell(sent []byte) []byte { return h.w.Farewell(sent) }

func (h *warmHandle) Pace() *chain.Pacer { return h.w.Pace() }

func (h *warmHandle) Rehearse(ctx context.Context, round, count int) error {
	return h.w.Rehearse(ctx, round, count)
}

func (h *warmHandle) ReceiveAddr(string) string { return h.w.ReceiveAddr("") }

func (h *warmHandle) Ready(ctx context.Context) error {
	if err := h.w.Ready(ctx); err != nil {
		return err
	}
	if h.resumed != nil {
		return h.resumed(h.w.pidValue())
	}
	return nil
}

// LoadTimes is that of the worker. fresh is false for one that was loaded
// already.
func (h *warmHandle) LoadTimes() (load, planning time.Duration, fresh bool) {
	load, planning, _ = h.w.LoadTimes()
	return load, planning, h.fresh
}

func (h *warmHandle) Exited() <-chan struct{} { return h.w.Exited() }

func (h *warmHandle) Run(ctx context.Context, tokens []uint64, emit func([]uint64) error) error {
	return h.w.run(ctx, h.job, tokens, emit)
}

// Close detaches this chain's bridge connections but leaves the loaded stage
// warm for the next chain.
func (h *warmHandle) Close() {
	h.once.Do(func() {
		h.mu.Lock()
		s := h.sink
		h.sink = nil
		h.mu.Unlock()
		if s != nil {
			s.Close()
		}
		h.pool.release(h.w)
	})
}
