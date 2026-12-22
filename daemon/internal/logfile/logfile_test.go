package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriterAppendsAndRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "daemon.log")
	w, err := Open(path, 32)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("first line of twenty\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("second line rotates\n")); err != nil {
		t.Fatal(err)
	}
	cur, _ := os.ReadFile(path)
	old, _ := os.ReadFile(path + ".1")
	if string(cur) != "second line rotates\n" || string(old) != "first line of twenty\n" {
		t.Fatalf("current=%q rotated=%q", cur, old)
	}
	if _, err := w.Write([]byte("third line rotates again\n")); err != nil {
		t.Fatal(err)
	}
	old, _ = os.ReadFile(path + ".1")
	if !strings.HasPrefix(string(old), "second") {
		t.Fatalf("rotated copy = %q, want the second line", old)
	}
	if st, err := os.Stat(filepath.Dir(path)); err != nil || !st.IsDir() {
		t.Fatalf("log dir missing: %v", err)
	}
}

func TestWriterReopensAppending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	w, err := Open(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("a\n"))
	w.Close()
	_, _ = w.Write([]byte("b\n"))
	w.Close()
	got, _ := os.ReadFile(path)
	if string(got) != "a\nb\n" {
		t.Fatalf("log = %q", got)
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open("", 0); err == nil {
		t.Fatal("empty path accepted")
	}
}
