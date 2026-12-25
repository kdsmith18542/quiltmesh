package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func add(t *testing.T, s *Store, text string) Memory {
	t.Helper()
	m, err := s.Add(text)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func texts(list []Memory) string {
	var out []string
	for _, m := range list {
		out = append(out, m.Text)
	}
	return strings.Join(out, "|")
}

func TestFilesArePlainMarkdown(t *testing.T) {
	s := Open(t.TempDir())
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("new store: %v %v", list, err)
	}
	m := add(t, s, "  Prefers short answers.\r\n")
	if m.ID != "prefers-short-answers.md" {
		t.Errorf("id %q", m.ID)
	}
	b, err := os.ReadFile(filepath.Join(s.Dir(), m.ID))
	if err != nil || string(b) != "Prefers short answers.\n" {
		t.Fatalf("%q %v", b, err)
	}
	if again := add(t, s, "prefers short answers."); again.ID != m.ID {
		t.Errorf("duplicate saved as %q", again.ID)
	}
	if other := add(t, s, "Prefers short answers!"); other.ID != "prefers-short-answers-2.md" {
		t.Errorf("clashing name: %q", other.ID)
	}
	if con := add(t, s, "con"); con.ID != "memory-con.md" {
		t.Errorf("device name: %q", con.ID)
	}
	if jp := add(t, s, "日本語を勉強しています"); jp.ID != "日本語を勉強しています.md" {
		t.Errorf("unicode name: %q", jp.ID)
	}
	if _, err := s.Update(m.ID, "Prefers long answers."); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("memory-con.md"); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil || len(list) != 3 || !strings.Contains(texts(list), "Prefers long answers.") {
		t.Fatalf("%v %v", list, err)
	}
	for _, bad := range []string{"", " \n", strings.Repeat("a", MaxChars+1), "a\x00b", "\xff"} {
		if _, err := s.Add(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Add(%.10q) = %v", bad, err)
		}
	}
}

func TestReadsFilesEditedElsewhere(t *testing.T) {
	s := Open(t.TempDir())
	if err := os.MkdirAll(filepath.Join(s.Dir(), "folder.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"note.md": "---\r\ntags: [me]\r\n---\r\nLives in Leeds.\r\n", "long.md": strings.Repeat("x", 9000),
		"empty.md": " \n", ".hidden.md": "no", "photo.png": "no",
	} {
		if err := os.WriteFile(filepath.Join(s.Dir(), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("%v %v", list, err)
	}
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	got, err := s.Pick(context.Background(), "hi", nil, nil)
	if err != nil || texts(got) != "Lives in Leeds." {
		t.Fatalf("%v %v", got, err)
	}
}

func TestStaysInItsFolder(t *testing.T) {
	root := t.TempDir()
	s := Open(root)
	add(t, s, "Has a cat.")
	outside := filepath.Join(root, "outside.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids := []string{"../outside.md", "..\\outside.md", outside, "", ".md", "missing.md", "c:x.md", "outside"}
	if err := os.Symlink(outside, filepath.Join(s.Dir(), "link.md")); err == nil {
		ids = append(ids, "link.md")
	}
	for _, id := range ids {
		if _, err := s.Update(id, "changed"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Update(%q) = %v", id, err)
		}
		if err := s.Delete(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Delete(%q) = %v", id, err)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "secret" {
		t.Errorf("outside file now %q", b)
	}
	if list, _ := s.List(); texts(list) != "Has a cat." {
		t.Errorf("listed %v", list)
	}
}

func TestPick(t *testing.T) {
	ctx := context.Background()
	s := Open(t.TempDir())
	add(t, s, "Has a cat called Miso.")
	add(t, s, "Prefers short answers.")
	if _, err := s.Pick(ctx, "hi", nil, nil); !errors.Is(err, ErrOff) {
		t.Fatalf("off by default: %v", err)
	}
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Pick(ctx, "hi", []string{"Prefers short answers."}, nil); err != nil || texts(got) != "Has a cat called Miso." {
		t.Fatalf("a short list goes whole, less what was sent: %v %v", got, err)
	}
	for i := range 60 {
		add(t, s, fmt.Sprintf("The project number %d is about gardens and paint.", i))
	}
	first := func(message string, embed Embedder) string {
		t.Helper()
		got, err := s.Pick(ctx, message, nil, embed)
		if n := utf8.RuneCountInString(strings.ReplaceAll(texts(got), "|", "")); err != nil || n > PickChars || n < PickChars-60 {
			t.Fatalf("picked %d characters: %v", n, err)
		}
		return got[0].Text
	}
	const cat = "Has a cat called Miso."
	if got := first("What should I feed my cat?", nil); got != cat {
		t.Errorf("by words: %v", got)
	}
	embedded := 0
	embed := func(_ context.Context, query bool, in []string) ([][]float32, error) {
		var out [][]float32
		for _, x := range in {
			if !query {
				embedded++
			}
			if query || strings.Contains(x, "Miso") {
				out = append(out, []float32{1, 0})
			} else {
				out = append(out, []float32{0, 1})
			}
		}
		return out, nil
	}
	for range 2 {
		if got := first("my pet", embed); got != cat {
			t.Errorf("by meaning: %v", got)
		}
	}
	if embedded != 62 {
		t.Errorf("%d memories embedded, want each of 62 once", embedded)
	}
	add(t, s, "Is new here.")
	first("my pet", embed)
	if embedded != 63 {
		t.Errorf("%d memories embedded after adding one", embedded)
	}
	if got, _ := s.Pick(ctx, "my pet", []string{cat}, embed); len(got) != laterCount-1 || strings.Contains(texts(got), "Miso") {
		t.Errorf("a later message adds %d", len(got))
	}
	if got, _ := s.Pick(ctx, "my pet", []string{strings.Repeat("b", ChatChars)}, embed); len(got) != 0 {
		t.Errorf("a full conversation gets %d more", len(got))
	}
	broken := func(context.Context, bool, []string) ([][]float32, error) { return nil, errors.New("no model") }
	s.vectors = nil
	if got := first("cat food", broken); got != cat {
		t.Errorf("falls back to words: %v", got)
	}
	long := Open(t.TempDir())
	for i := range 8 {
		add(t, long, fmt.Sprintf("%d%s", i, strings.Repeat("a", MaxChars-1)))
	}
	if err := long.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if got, _ := long.Pick(ctx, "hi", nil, nil); len(got) != PickChars/MaxChars {
		t.Errorf("picked %d long ones", len(got))
	}
}
