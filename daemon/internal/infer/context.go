package infer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
)

const (
	defaultContext = 4096
	// longContext is the most a Local chat gets on the processor. Reading more
	// would keep people waiting too long: a processor reads a few dozen tokens
	// a second on an 8B model.
	longContext = 8192
	// cardContext is the most a Local chat gets on a graphics card.
	cardContext = 32768
	// minCardBytes is the least card memory a longer context is tried on. It
	// leaves out graphics built into the processor.
	minCardBytes = 6 << 30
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

// contextPlan is the context to start an executor with. With fitArch, the
// model's architecture, llama-server picks the longest context up to size that
// leaves the whole model on the graphics card.
type contextPlan struct {
	size    int
	fitArch string
}

// modelHeader is what the context choice needs of a GGUF header.
type modelHeader struct {
	arch                        string
	context, tokenBytes, length uint64
}

func (m *Manager) header(modelPath string) (modelHeader, bool) {
	st, err := os.Stat(modelPath)
	if err != nil {
		return modelHeader{}, false
	}
	if v, ok := m.headers.Load(modelPath); ok && v.(modelHeader).length == uint64(st.Size()) {
		return v.(modelHeader), true
	}
	f, err := os.Open(modelPath)
	if err != nil {
		return modelHeader{}, false
	}
	defer f.Close()
	g, err := gguf.Parse(f, uint64(st.Size()))
	if err != nil || g.ContextTokenBytes == 0 || g.ContextLength == 0 {
		return modelHeader{}, false
	}
	h := modelHeader{g.Architecture, g.ContextLength, g.ContextTokenBytes, g.Size}
	m.headers.Store(modelPath, h)
	return h, true
}

// maxContext is the longest context tried for a Local chat on this PC.
func (m *Manager) maxContext(mode offload) int {
	switch {
	case m.cfg.ContextSize < defaultContext:
	case mode == offloadNone:
		return longContext
	case mode == offloadAuto && m.cfg.CardBytes >= minCardBytes:
		return cardContext
	}
	return m.cfg.ContextSize
}

// MaxChatContext is about the longest context a Local chat with a model of
// modelBytes can get on this PC. modelPath is empty while the model is not
// downloaded. It does not wait for a model that is loading.
func (m *Manager) MaxChatContext(modelPath string, modelBytes uint64) int {
	mode := m.offloadFor(true, false)
	size := m.maxContext(mode)
	if size <= defaultContext || mode == offloadNone {
		return size
	}
	tokenBytes := uint64(128 << 10) // as much as most models of the catalogue
	if modelPath != "" {
		if h, ok := m.header(modelPath); ok {
			tokenBytes = h.tokenBytes
		}
	}
	used := modelBytes + gpuFreeMiB<<20 + 512<<20 // work memory
	if m.cfg.CardBytes <= used {
		return defaultContext
	}
	fits := (m.cfg.CardBytes - used) / tokenBytes / 1024 * 1024
	return int(max(defaultContext, min(uint64(size), fits)))
}

// contextFor picks the context a Local chat model is loaded with: the longest
// this PC allows that the model was made for and memory has room for. On the
// processor that is room for the model, the context twice (llama-server keeps
// a copy of the chat before) and freeAfterLoad. On a graphics card only the
// copy needs main memory, and llama-server fits the rest to the card.
func (m *Manager) contextFor(modelPath string, mode offload) contextPlan {
	longest := m.maxContext(mode)
	plan := contextPlan{size: m.cfg.ContextSize}
	if longest <= m.cfg.ContextSize {
		return plan
	}
	h, ok := m.header(modelPath)
	if !ok {
		return plan
	}
	free := m.cfg.FreeMemory()
	for size := longest; size > m.cfg.ContextSize; size /= 2 {
		need := uint64(size)*h.tokenBytes + freeAfterLoad
		if mode == offloadNone {
			need += h.length + uint64(size)*h.tokenBytes
		}
		if h.context < uint64(size) || free < need {
			continue
		}
		plan.size = size
		if mode == offloadAuto {
			plan.fitArch = h.arch
		}
		break
	}
	return plan
}

// cardUsable asks llama-server whether it can use a graphics card. Without a
// working driver it would start anyway and run on the processor.
func (m *Manager) cardUsable() error {
	if runtime.GOOS == "darwin" {
		return nil // Metal is part of llama-server there
	}
	llamaPath, err := m.llamaPath()
	if err != nil {
		return err
	}
	// llama-server exits with an error if there is no such device, and
	// otherwise after the list. The helper reports only how it ended.
	args := []string{"--device", "Vulkan0", "--list-devices"}
	ended := make(chan error, 1)
	var stop func()
	if m.cfg.LocalExecutorEndpoint != "" {
		client, err := m.localExecutorClientLocked()
		if err != nil {
			return err
		}
		pid, err := client.SpawnWith(llamaPath, args, "", localexec.SpawnOptions{GPU: true})
		if err != nil {
			return err
		}
		stop = func() { _ = client.Stop(pid) }
		exit := client.Wait(pid)
		go func() { ended <- localexec.ExitError(<-exit) }()
	} else {
		cmd := exec.Command(llamaPath, args...)
		cmd.Env = localexec.WithGPUBackend(os.Environ(), llamaPath, true)
		setProcAttrs(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		stop = func() { _ = cmd.Process.Kill() }
		go func() { ended <- cmd.Wait() }()
	}
	select {
	case err := <-ended:
		return err
	case <-time.After(15 * time.Second):
		stop()
		return errors.New("no answer")
	}
}

// chosenContext asks llama-server which context it picked.
func (m *Manager) chosenContext(proc *serverProc, longest int) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://llama/props", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+proc.key)
	resp, err := proc.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var props struct {
		Settings struct {
			Context int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&props); err != nil {
		return 0, err
	}
	if size := props.Settings.Context; size >= defaultContext && size <= longest {
		return size, nil
	}
	return 0, fmt.Errorf("llama-server chose a context of %d", props.Settings.Context)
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
