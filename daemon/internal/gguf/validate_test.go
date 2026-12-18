package gguf

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.gguf")
	if err := os.WriteFile(good, build(llamaLike()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateFile(good); err != nil {
		t.Fatalf("valid file rejected: %v", err)
	}
	bad := filepath.Join(dir, "bad.gguf")
	if err := os.WriteFile(bad, build(llamaLike())[:60], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateFile(bad); err == nil {
		t.Fatal("truncated file accepted")
	}
}
