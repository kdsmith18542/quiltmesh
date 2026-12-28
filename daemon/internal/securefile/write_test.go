package securefile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesAndLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	for _, want := range []string{`{"n":1}`, `{"n":2}`} {
		if err := Write(path, []byte(want)); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("read %q, %v; want %q", got, err, want)
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !Private(path, info) {
		t.Fatalf("not private: %v", err)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Fatalf("%d files left, want 1", len(files))
	}
}

func TestSetAsideIfDamaged(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want bool
	}{
		"empty":            {"", true},
		"zeros":            {"\x00\x00\x00\x00", true},
		"cut short":        {`{"v":1,"a":[`, true},
		"good":             {`{"v":1}` + "\n", false},
		"unexpected value": {`{"v":99}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.json")
			if err := Write(path, []byte(tc.raw)); err != nil {
				t.Fatal(err)
			}
			got, err := SetAsideIfDamaged(path)
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			kept := path
			if tc.want {
				kept += DamagedSuffix
			}
			if raw, err := os.ReadFile(kept); err != nil || string(raw) != tc.raw {
				t.Fatalf("content not kept: %q, %v", raw, err)
			}
		})
	}
	if got, err := SetAsideIfDamaged(filepath.Join(t.TempDir(), "none")); got || err != nil {
		t.Fatalf("missing file: %v, %v", got, err)
	}
}
