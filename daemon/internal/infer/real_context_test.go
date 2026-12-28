package infer

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRealLongChat fills a chat past 4,096 tokens and then past its context,
// with a real llama-server and model.
//
//	QM_LONG_CHAT_LLAMA=<llama-server> QM_LONG_CHAT_MODEL=<gguf> go test ./internal/infer -run RealLongChat -v
//
// It runs on the processor, or with QM_LONG_CHAT_CARD_GB on a graphics card of
// that size. QM_LONG_CHAT_KEEP_MIB leaves more of the card free, as on a
// smaller one. QM_LONG_CHAT_WANT checks the chosen context.
func TestRealLongChat(t *testing.T) {
	llama, model := os.Getenv("QM_LONG_CHAT_LLAMA"), os.Getenv("QM_LONG_CHAT_MODEL")
	if llama == "" || model == "" {
		t.Skip("QM_LONG_CHAT_LLAMA and QM_LONG_CHAT_MODEL not set")
	}
	cfg := Config{StateDir: t.TempDir(), LlamaServerPath: llama, StartTimeout: 90 * time.Second}
	if card, _ := strconv.Atoi(os.Getenv("QM_LONG_CHAT_CARD_GB")); card > 0 {
		cfg.GPUAuto, cfg.CardBytes = true, uint64(card)<<30
	}
	if keep := os.Getenv("QM_LONG_CHAT_KEEP_MIB"); keep != "" {
		cfg.ExtraArgs = []string{"--fit-target", keep}
	}
	m, err := New(cfg)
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
	begin := time.Now()
	_, first, _ := ask("Reply with only: OK", false)
	chat = nil
	size := m.activeForTest().context
	t.Logf("context %d, mode %s; loaded and answering after %v", size, m.GPUStatus(), time.Since(begin))
	if want := os.Getenv("QM_LONG_CHAT_WANT"); want != "" && want != strconv.Itoa(size) {
		t.Errorf("context %d, want %s", size, want)
	}
	// A note takes about 17 tokens.
	room := (size - replyTokens(size)) / 17
	_, first, short := ask("The password of the blue door is HERON. Remember it.\n"+notes(1, room*8/10)+"Reply with only: OK", false)
	t.Logf("first message of about %d tokens: %v to the first word, shortened %v", room*8/10*17, first, short)
	begin = time.Now()
	reply, first, short := ask("What is the password of the blue door? Reply with only the password.", true)
	t.Logf("follow-up: %v, whole reply %v, shortened %v: %q", first, time.Since(begin), short, reply)
	if short || !strings.Contains(reply, "HERON") {
		t.Errorf("the start of the chat was forgotten")
	}
	for i := range 6 {
		_, first, short = ask(notes(5000+1000*i, room/12)+"Reply with only: OK", false)
		t.Logf("turn %d, about %d new tokens: %v, shortened %v", i+3, room/12*17, first, short)
	}
}
