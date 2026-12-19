package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadAdminToken(t *testing.T) {
	tok, err := readAdminToken("")
	if err != nil || tok != "" {
		t.Fatalf("empty path = %q err=%v", tok, err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "admin.token")
	if err := os.WriteFile(path, []byte("  secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err = readAdminToken(path)
	if err != nil || tok != "secret-token" {
		t.Fatalf("token = %q err=%v", tok, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readAdminToken(path); err == nil {
		t.Fatal("accepted group/world-readable admin token file")
	}
	if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAdminToken(path); err == nil {
		t.Fatal("accepted empty admin token file")
	}
}
