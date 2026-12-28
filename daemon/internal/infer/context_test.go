package infer

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
)

// headerModel writes a model file without tensors: 36 layers with 8 heads of
// 128, so 144 KiB of context a token as Qwen3 8B.
func headerModel(t *testing.T, contextLength uint32) string {
	t.Helper()
	b := binary.LittleEndian.AppendUint32([]byte("GGUF"), 3)
	b = binary.LittleEndian.AppendUint64(b, 0)
	b = binary.LittleEndian.AppendUint64(b, 7)
	str := func(s string) { b = append(binary.LittleEndian.AppendUint64(b, uint64(len(s))), s...) }
	str("general.architecture")
	b = binary.LittleEndian.AppendUint32(b, 8)
	str("m")
	for _, kv := range []struct {
		key string
		v   uint32
	}{
		{"m.block_count", 36}, {"m.context_length", contextLength}, {"m.attention.head_count", 32},
		{"m.attention.head_count_kv", 8}, {"m.attention.key_length", 128}, {"m.attention.value_length", 128},
	} {
		str(kv.key)
		b = binary.LittleEndian.AppendUint32(b, 4)
		b = binary.LittleEndian.AppendUint32(b, kv.v)
	}
	if _, err := gguf.Parse(bytes.NewReader(b), uint64(len(b))); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocalChatContext(t *testing.T) {
	const gib = 1 << 30
	long, short := headerModel(t, 32768), headerModel(t, 4096)
	unknown := filepath.Join(t.TempDir(), "x.gguf")
	if err := os.WriteFile(unknown, []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		cfg   Config
		free  uint64
		model string
		want  int
		fit   bool
	}{
		{"processor", Config{GPUAuto: true, NoGPU: true}, 8 * gib, long, 8192, false},
		{"graphics card off", Config{}, 8 * gib, long, 8192, false},
		{"graphics card", Config{GPUAuto: true}, 8 * gib, long, 4096, false},
		{"strict graphics card", Config{GPU: true, NoGPU: true}, 8 * gib, long, 4096, false},
		{"just enough memory", Config{}, 5 * gib, long, 8192, false}, // 2 x 1.125 GiB and 2 GiB
		{"little memory", Config{}, 4 * gib, long, 4096, false},
		{"memory unknown", Config{}, 0, long, 4096, false},
		{"short model", Config{}, 8 * gib, short, 4096, false},
		{"unreadable header", Config{}, 8 * gib, unknown, 4096, false},
		{"smaller context asked for", Config{ContextSize: 2048}, 8 * gib, long, 2048, false},
		{"card", Config{GPUAuto: true, CardBytes: 8 * gib}, 8 * gib, long, 32768, true},
		{"card, main memory for half", Config{GPUAuto: true, CardBytes: 8 * gib}, 5 * gib, long, 16384, true},
		{"card, short of main memory", Config{GPUAuto: true, CardBytes: 8 * gib}, 2 * gib, long, 4096, false},
		{"built-in graphics", Config{GPUAuto: true, CardBytes: 2 * gib}, 8 * gib, long, 4096, false},
		{"card, short model", Config{GPUAuto: true, CardBytes: 8 * gib}, 8 * gib, short, 4096, false},
	} {
		c.cfg.StateDir = t.TempDir()
		c.cfg.FreeMemory = func() uint64 { return c.free }
		m, err := New(c.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.contextFor(c.model, m.offloadFor(true, false)); got.size != c.want || (got.fitArch != "") != c.fit {
			t.Errorf("%s: context %+v, want %d", c.name, got, c.want)
		}
	}
}

// Only the Local chat gets the longer context, and a failed start with it
// falls back to the default.
func TestLongContextIsForLocalChatOnly(t *testing.T) {
	model := headerModel(t, 32768)
	m := newFakeManager(t, Config{FreeMemory: func() uint64 { return 8 << 30 }})
	m.cfg.ContextSize = defaultContext
	size := func(local, embedding bool) int {
		t.Helper()
		m.mu.Lock()
		defer m.mu.Unlock()
		p, err := m.startLocked("m", model, local, embedding)
		if err != nil {
			t.Fatal(err)
		}
		defer stopSlotLocked(&p)
		return p.context
	}
	if chat, embed, shared := size(true, false), size(true, true), size(false, false); chat != 8192 || embed != 4096 || shared != 4096 {
		t.Errorf("chat %d, embedding %d, shared %d", chat, embed, shared)
	}
	t.Setenv("QM_FAKE_LLAMA_MAX_CONTEXT", "4096")
	if got := size(true, false); got != 4096 {
		t.Errorf("after a failed start: context %d, want 4096", got)
	}
}

// A long chat must not start at another message each turn: the model would
// read all of it again every time.
func TestShortenedChatKeepsItsStart(t *testing.T) {
	m := newFakeManager(t, Config{})
	if err := chatOnce(t, m, fakeModel(t)); err != nil {
		t.Fatal(err)
	}
	proc := m.activeForTest()
	proc.context = 8192 // the stand-in counts a token a byte
	var chat []Message
	starts, turns, least := map[string]bool{}, 0, 1<<30
	for turn := range 120 {
		chat = append(chat, Message{Role: "user", Content: strings.Repeat("q", 100) + string(rune('A'+turn))})
		got, err := m.fitMessages(context.Background(), proc, chat)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) < len(chat) {
			turns++
			starts[got[0].Content] = true
			size := 0
			for _, msg := range got {
				size += len(msg.Content) + messageOverheadTokens
			}
			least = min(least, size)
			if size > 6144 {
				t.Fatalf("turn %d keeps %d tokens, more than fit", turn, size)
			}
		}
		chat = append(chat, Message{Role: "assistant", Content: strings.Repeat("a", 300)})
	}
	if turns < 60 || len(starts) > turns/6 {
		t.Errorf("%d different starts in %d shortened turns", len(starts), turns)
	}
	if least < 6144/4 {
		t.Errorf("only %d tokens kept", least)
	}
}

// On a card llama-server picks the context. A PC whose card cannot be used
// gets what the processor allows.
func TestCardContext(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("no card check on macOS")
	}
	model := headerModel(t, 32768)
	for _, c := range []struct {
		name, chosen, noCard string
		card                 uint64
		want                 int
	}{
		{"fits", "21504", "", 12, 21504},
		{"model does not fit", "4096", "", 12, 4096},
		{"unexpected size", "65536", "", 12, 4096},
		{"no driver", "32768", "1", 12, 8192},
		{"unknown card", "32768", "", 0, 4096},
		{"unknown card, no driver", "32768", "1", 0, 8192},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newFakeManager(t, Config{GPUAuto: true, CardBytes: c.card << 30, FreeMemory: func() uint64 { return 16 << 30 }})
			m.cfg.ContextSize = defaultContext
			t.Setenv("QM_FAKE_LLAMA_FIT_CONTEXT", c.chosen)
			t.Setenv("QM_FAKE_LLAMA_NO_CARD", c.noCard)
			m.mu.Lock()
			defer m.mu.Unlock()
			p, err := m.startLocked("m", model, true, false)
			if err != nil {
				t.Fatal(err)
			}
			defer stopSlotLocked(&p)
			if p.context != c.want || m.gpuAutoFailed.Load() != (c.noCard != "") {
				t.Errorf("context %d, card off %v", p.context, m.gpuAutoFailed.Load())
			}
		})
	}
}

func TestMaxChatContextOnACard(t *testing.T) {
	model := headerModel(t, 32768) // 144 KiB a token
	for _, c := range []struct {
		card  uint64
		path  string
		bytes uint64
		want  int
	}{
		{8, model, 5 << 30, 4096},
		{12, model, 5 << 30, 32768},
		{10, model, 5 << 30, 17408},
		{10, "", 5 << 30, 20480},
		{4, "", 1 << 30, 4096},
	} {
		m, err := New(Config{StateDir: t.TempDir(), GPUAuto: true, CardBytes: c.card << 30})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.MaxChatContext(c.path, c.bytes); got != c.want {
			t.Errorf("%d GiB card, %q: %d, want %d", c.card, c.path, got, c.want)
		}
	}
}
