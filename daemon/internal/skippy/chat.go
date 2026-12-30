package skippy

import (
	"context"
	"crypto/rand"
	"net"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
)

// chat is one chain's use of a loaded stage. It implements
// sharednode.ChainWorker.
type chat struct {
	w       *worker
	job     Job
	fresh   bool // the worker was started for this chain
	resumed func(pid int) error
	sink    *bridgeSink
	pace    *chain.Pacer
	release func()
	once    sync.Once
}

func newChat(w *worker, j Job, fresh bool, resumed func(pid int) error, release func()) *chat {
	return &chat{w: w, job: j, fresh: fresh, resumed: resumed, sink: w.lanes.open(), pace: w.takePace(), release: release}
}

func (c *chat) SendListener(string) net.Listener { return c.sink }

func (c *chat) SendFloor() int { return c.w.SendFloor() }

func (c *chat) SendWhole(sent []byte) bool { return c.w.SendWhole(sent) }

func (c *chat) Farewell(sent []byte) []byte { return c.w.Farewell(sent) }

func (c *chat) ReceiveAddr(string) string { return loopback(c.w.opts.PortBase, stagePort) }

// ReceiveConn notes which sessions come in over conn.
func (c *chat) ReceiveConn(conn net.Conn) net.Conn { return &receiveConn{Conn: conn, s: c.sink} }

func (c *chat) Pace() *chain.Pacer { return c.pace }

func (c *chat) Ready(ctx context.Context) error {
	if err := c.w.Ready(ctx); err != nil {
		return err
	}
	if c.resumed != nil {
		return c.resumed(c.w.pidValue())
	}
	return nil
}

// LoadTimes says how long the stage took to load after it was started, and how
// much of that was planning. fresh is false for one that was loaded already. Call
// it once Ready has returned nil.
func (c *chat) LoadTimes() (load, planning time.Duration, fresh bool) {
	return c.w.loadedIn, c.w.planned, c.fresh
}

func (c *chat) Exited() <-chan struct{} { return c.w.Exited() }

// Rehearse runs a short, fixed list of token IDs that every model has. It is
// shorter than any prompt that is kept, so it leaves nothing behind.
func (c *chat) Rehearse(ctx context.Context, round, count int) error {
	tokens := make([]uint64, 8)
	for i := range tokens {
		tokens[i] = uint64(300 + 100*round + 7*i)
	}
	job := c.job
	job.ChatKey = nil
	job.MaxTokens, job.TemperatureMilli, job.TopPMilli, job.TopK, job.Seed = uint64(count), 0, 0, 0, 1
	return c.run(ctx, job, tokens, func([]uint64) error { return nil })
}

func (c *chat) Run(ctx context.Context, tokens []uint64, emit func([]uint64) error) error {
	return c.run(ctx, c.job, tokens, emit)
}

func (c *chat) run(ctx context.Context, job Job, tokens []uint64, emit func([]uint64) error) error {
	session := rand.Text()
	if err := c.w.lanes.claim(c.sink, wireSession(session)); err != nil {
		return err
	}
	return c.w.run(ctx, job, session, tokens, emit)
}

// Close ends the chain's connections. Its part of the stage is then free.
func (c *chat) Close() {
	c.once.Do(func() {
		c.sink.Close()
		c.w.returnPace(c.pace)
		c.release()
	})
}
