package infer

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRealLongChat runs a chat on the processor past 4,096 tokens and past the
// longer context, with a real llama-server and model.
//
//	QM_LONG_CHAT_LLAMA=<llama-server> QM_LONG_CHAT_MODEL=<gguf> go test ./internal/infer -run RealLongChat -v
func TestRealLongChat(t *testing.T) {
	llama, model := os.Getenv("QM_LONG_CHAT_LLAMA"), os.Getenv("QM_LONG_CHAT_MODEL")
	if llama == "" || model == "" {
		t.Skip("QM_LONG_CHAT_LLAMA and QM_LONG_CHAT_MODEL not set")
	}
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: llama, StartTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var chat []Message
	// ask waits for the whole reply only if told to, and else stops at its
	// first word or thought.
	ask := func(text string, whole bool) (reply string, first time.Duration, shortened bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		chat = append(chat, Message{Role: "user", Content: text})
		begin := time.Now()
		mark := func() error {
			if first == 0 {
				first = time.Since(begin)
			}
			if !whole {
				cancel()
			}
			return nil
		}
		notices := Notices{Thinking: mark, Shortened: func() error { shortened = true; return nil }}
		var b strings.Builder
		if err := m.Chat(ctx, "long", model, chat, nil, notices, func(s string) error {
			b.WriteString(s)
			return mark()
		}); err != nil && ctx.Err() == nil {
			t.Fatal(err)
		}
		if !whole {
			b.Reset()
			b.WriteString("OK")
		}
		chat = append(chat, Message{Role: "assistant", Content: b.String()})
		return b.String(), first, shortened
	}
	notes := func(from, n int) string {
		var b strings.Builder
		for i := from; i < from+n; i++ {
			fmt.Fprintf(&b, "Note %d: shelf %d holds %d boxes of paper.\n", i, i*7%90, i*13%50)
		}
		return b.String()
	}
	_, first, short := ask("The password of the blue door is HERON. Remember it.\n"+notes(1, 330)+"Reply with only: OK", false)
	proc := m.activeForTest()
	t.Logf("context %d; first message: %v to the first word, shortened %v", proc.context, first, short)
	if proc.context != longContext {
		t.Fatalf("context %d, want %d", proc.context, longContext)
	}
	var reply string
	reply, first, short = ask("What is the password of the blue door? Reply with only the password.", true)
	t.Logf("follow-up: %v, shortened %v: %q", first, short, reply)
	if short || !strings.Contains(reply, "HERON") {
		t.Errorf("the start of the chat was forgotten")
	}
	for i := range 5 {
		_, first, short = ask(notes(1000+100*i, 25)+"Reply with only: OK", false)
		t.Logf("turn %d: %v, shortened %v", i+3, first, short)
	}
}
