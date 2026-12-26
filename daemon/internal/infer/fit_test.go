package infer

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLongConversationDropsTheOldestMessages(t *testing.T) {
	m := newFakeManager(t, Config{})
	if err := chatOnce(t, m, fakeModel(t)); err != nil {
		t.Fatal(err)
	}
	proc := m.activeForTest()
	msg := func(role, name string, size int) Message {
		return Message{Role: role, Content: name + strings.Repeat(".", size-len(name))}
	}
	names := func(ms []Message) string {
		var out []string
		for _, x := range ms {
			out = append(out, strings.TrimRight(x.Content, "."))
		}
		return strings.Join(out, " ")
	}
	// The stand-in server counts one token a byte, and the context of 1024
	// leaves 512 for the conversation.
	for _, c := range []struct {
		name string
		in   []Message
		want string
	}{
		{"short", []Message{msg("user", "a", 100), msg("assistant", "b", 100), msg("user", "c", 100)}, "a b c"},
		{"long", []Message{msg("user", "a", 200), msg("assistant", "b", 100), msg("user", "c", 100), msg("assistant", "d", 100), msg("user", "e", 100)}, "c d e"},
		{"starts with a question", []Message{msg("user", "a", 200), msg("assistant", "b", 100), msg("user", "c", 300)}, "c"},
		{"keeps system", []Message{msg("system", "s", 100), msg("user", "a", 300), msg("assistant", "b", 50), msg("user", "c", 100)}, "s c"},
		{"long question", []Message{msg("user", "a", 50), msg("assistant", "b", 50), msg("user", "c", 700)}, "c"},
	} {
		got, err := m.fitMessages(context.Background(), proc, c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if names(got) != c.want {
			t.Errorf("%s: kept %q, want %q", c.name, names(got), c.want)
		}
	}
	for size, want := range map[int]int{100: 0, 400: 1} {
		calls := 0
		notices := Notices{Shortened: func() error { calls++; return nil }}
		in := []Message{msg("user", "a", size), msg("assistant", "b", 100), msg("user", "c", 100)}
		if err := m.Chat(context.Background(), "m1", fakeModel(t), in, nil, notices, func(string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if calls != want {
			t.Errorf("first message of %d tokens: Shortened called %d times, want %d", size, calls, want)
		}
	}
	if _, err := m.fitMessages(context.Background(), proc, []Message{msg("user", "a", 900)}); !errors.Is(err, ErrMessageTooLong) {
		t.Errorf("err = %v, want ErrMessageTooLong", err)
	}
}
