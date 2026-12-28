package infer

import (
	"crypto/sha256"
	"os"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
)

const (
	defaultContext = 4096
	// longContext is the most a Local chat gets on the processor. Reading more
	// would keep people waiting too long: a processor reads a few dozen tokens
	// a second on an 8B model.
	longContext = 8192
	// chatCacheMiB bounds llama-server's cache of earlier chats. It always
	// keeps the latest one, however large.
	chatCacheMiB = 1024
	// chatCheckpoints is how many earlier states of a chat are kept for models
	// that cannot step back in it, like Qwen3.5 at about 100 MiB each. A turn
	// needs the latest ones; llama-server's default is 32.
	chatCheckpoints = 8
	// freeAfterLoad is the memory a longer context must leave to others.
	freeAfterLoad = 2 << 30
)

// MaxChatContext is the longest context a Local chat can get on this PC. A
// model may get less when memory is short. It does not wait for a model that
// is loading.
func (m *Manager) MaxChatContext() int {
	return m.maxContext(m.offloadFor(true, false))
}

// maxContext keeps the default context on a graphics card: a longer one
// can push layers of the model off it.
func (m *Manager) maxContext(mode offload) int {
	if m.cfg.ContextSize < defaultContext || mode != offloadNone {
		return m.cfg.ContextSize
	}
	return longContext
}

// contextFor picks the context a Local chat model is loaded with: the longest
// this PC allows, if the model was made for it and memory has room for the
// model, that context twice (llama-server keeps a copy of the chat before)
// and freeAfterLoad.
func (m *Manager) contextFor(modelPath string, mode offload) int {
	size := m.maxContext(mode)
	if size <= m.cfg.ContextSize {
		return m.cfg.ContextSize
	}
	f, err := os.Open(modelPath)
	if err != nil {
		return m.cfg.ContextSize
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return m.cfg.ContextSize
	}
	header, err := gguf.Parse(f, uint64(st.Size()))
	if err != nil || header.ContextTokenBytes == 0 || header.ContextLength < uint64(size) {
		return m.cfg.ContextSize
	}
	need := header.Size + 2*uint64(size)*header.ContextTokenBytes + freeAfterLoad
	if m.cfg.FreeMemory() < need {
		return m.cfg.ContextSize
	}
	return size
}

// keptHistory is a possible start of a shortened conversation and the tokens
// from there up to the newest message.
type keptHistory struct{ start, tokens int }

// steadyStart picks where a shortened conversation starts. fits holds the
// starts that fit, latest first, and room is what they may take. The model has
// read what follows the start, so while that stays the same it reads only the
// new messages, and everything again once it moves. So the start of the turn
// before is kept while it fits, and otherwise moves on to leave about half of
// room free for the next turns, or less if that would drop nearly everything.
func (m *Manager) steadyStart(proc *serverProc, messages []Message, system, room int, fits []keptHistory) int {
	if len(fits) == 0 {
		return len(messages) - 1
	}
	chat := sha256.Sum256([]byte(messages[system].Content))
	m.mu.Lock()
	defer m.mu.Unlock()
	start := fits[len(fits)-1].start
	for _, f := range fits {
		if f.tokens <= room/2 && f.tokens >= room/4 {
			start = f.start
		}
	}
	if before, ok := proc.starts[chat]; ok {
		for _, f := range fits {
			if f.start == before && f.tokens >= room/4 {
				start = before
			}
		}
	}
	if proc.starts == nil || len(proc.starts) >= 64 {
		proc.starts = map[[sha256.Size]byte]int{}
	}
	proc.starts[chat] = start
	return start
}
