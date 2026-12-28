package infer

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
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
	}{
		{"processor", Config{GPUAuto: true, NoGPU: true}, 8 * gib, long, 8192},
		{"graphics card off", Config{}, 8 * gib, long, 8192},
		{"graphics card", Config{GPUAuto: true}, 8 * gib, long, 4096},
		{"strict graphics card", Config{GPU: true, NoGPU: true}, 8 * gib, long, 4096},
		{"just enough memory", Config{}, 5 * gib, long, 8192}, // 2 x 1.125 GiB and 2 GiB
		{"little memory", Config{}, 4 * gib, long, 4096},
		{"memory unknown", Config{}, 0, long, 4096},
		{"short model", Config{}, 8 * gib, short, 4096},
		{"unreadable header", Config{}, 8 * gib, unknown, 4096},
		{"smaller context asked for", Config{ContextSize: 2048}, 8 * gib, long, 2048},
	} {
		c.cfg.StateDir = t.TempDir()
		c.cfg.FreeMemory = func() uint64 { return c.free }
		m, err := New(c.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.contextFor(c.model, m.offloadFor(true, false)); got != c.want {
			t.Errorf("%s: context %d, want %d", c.name, got, c.want)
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
