package sharedrequester

import (
	"crypto/rand"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	// chatIdle is a little longer than donors keep a chat's state.
	chatIdle = 6 * time.Minute
	maxChats = 32
)

// warmChat is what the next reply of a chat needs to find the state that
// donors kept: the chat's key and the route of its last reply.
type warmChat struct {
	key    []byte
	stages []chainplan.Stage
	used   time.Time
}

// warmChats remembers recent chats, in memory only. Chats are named by whoever
// asks for replies; neither the name nor the key goes to a tracker.
type warmChats struct {
	mu    sync.Mutex
	chats map[string]*warmChat
}

func (c *warmChats) pruneLocked(now time.Time) {
	for id, chat := range c.chats {
		if age := now.Sub(chat.used); age > chatIdle || age < -chatIdle { // or the clock went back
			c.dropLocked(id)
		}
	}
	for len(c.chats) > maxChats {
		c.dropLocked(slices.MinFunc(slices.Collect(maps.Keys(c.chats)), func(x, y string) int {
			return c.chats[x].used.Compare(c.chats[y].used)
		}))
	}
}

func (c *warmChats) dropLocked(id string) {
	clear(c.chats[id].key)
	delete(c.chats, id)
}

// open returns the chat's key and last route, making a key for a new chat. A
// request that names no chat has neither.
func (c *warmChats) open(id string, now time.Time) (key []byte, stages []chainplan.Stage) {
	if id == "" {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	chat := c.chats[id]
	if chat == nil {
		if c.chats == nil {
			c.chats = map[string]*warmChat{}
		}
		chat = &warmChat{key: make([]byte, sharedproto.ChatKeyBytes)}
		_, _ = rand.Read(chat.key) // never fails
		c.chats[id] = chat
	}
	chat.used = now
	c.pruneLocked(now)
	return slices.Clone(chat.key), slices.Clone(chat.stages)
}

// ran notes the route of a chat's last reply, nil if it kept nothing.
func (c *warmChats) ran(id string, stages []chainplan.Stage, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if chat := c.chats[id]; chat != nil {
		chat.stages, chat.used = stages, now
	}
}

// keepsChats reports whether every donor of a route can keep a chat's state.
// One that cannot would take a prompt's labels for its text.
func keepsChats(stages []plannedHop) bool {
	return !slices.ContainsFunc(stages, func(h plannedHop) bool {
		return !strings.HasSuffix(h.ann.Hint.CapsClass, sharedproto.WarmCaps)
	})
}

func plannedStages(hops []plannedHop) []chainplan.Stage {
	out := make([]chainplan.Stage, len(hops))
	for i, h := range hops {
		out[i] = chainplan.Stage{DonorID: h.ann.Hint.DonorID, Start: h.start, End: h.end}
	}
	return out
}
