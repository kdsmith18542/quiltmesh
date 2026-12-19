package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadOrCreateNativeToken(t *testing.T) {
	dir := t.TempDir()
	tok1, err := loadOrCreateNativeToken(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tok1) != 64 {
		t.Fatalf("token length = %d, want 64 hex chars", len(tok1))
	}
	path := filepath.Join(dir, "native-approval.token")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v", st.Mode().Perm())
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != tok1+"\n" {
		t.Fatalf("token file = %q err=%v", raw, err)
	}
	tok2, err := loadOrCreateNativeToken(dir, "")
	if err != nil || tok2 != tok1 {
		t.Fatalf("reload token = %q err=%v, want existing", tok2, err)
	}
	// Group/world-readable token files fail closed.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateNativeToken(dir, ""); err == nil {
		t.Fatal("accepted group/world-readable native token file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateNativeToken(dir, ""); err == nil {
		t.Fatal("accepted empty native token file")
	}

	// Explicit path is created 0600 (creating a private parent directory).
	customDir := filepath.Join(t.TempDir(), "native")
	customPath := filepath.Join(customDir, "approval.token")
	tok3, err := loadOrCreateNativeToken(dir, customPath)
	if err != nil || len(tok3) != 64 {
		t.Fatalf("custom token = %q err=%v", tok3, err)
	}
	st, err = os.Stat(customPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("custom token mode = %v err=%v", st, err)
	}
	if d, err := os.Stat(customDir); err != nil || d.Mode().Perm() != 0o700 {
		t.Fatalf("custom token dir mode = %v err=%v", d, err)
	}
}
