package watchdog

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadOrCreateTokenPermissionsAndValidation(t *testing.T) {
	dir := t.TempDir()
	tok1, err := LoadOrCreateToken(dir, "native-approval.token", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tok1) != 64 {
		t.Fatalf("token length = %d, want 64 hex chars", len(tok1))
	}
	path := filepath.Join(dir, "native-approval.token")
	assertPrivateFile(t, path, "token file")
	if raw, err := os.ReadFile(path); err != nil || string(raw) != tok1+"\n" {
		t.Fatalf("token file = %q err=%v", raw, err)
	}
	tok2, err := LoadOrCreateToken(dir, "native-approval.token", "")
	if err != nil || tok2 != tok1 {
		t.Fatalf("reload token = %q err=%v, want existing", tok2, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	// chmod cannot loosen a Windows DACL; securefile covers Windows.
	if _, err := LoadOrCreateToken(dir, "native-approval.token", ""); err == nil && runtime.GOOS != "windows" {
		t.Fatal("accepted group/world-readable token file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateToken(dir, "native-approval.token", ""); err == nil {
		t.Fatal("accepted empty token file")
	}

	customDir := filepath.Join(t.TempDir(), "native")
	customPath := filepath.Join(customDir, "approval.token")
	tok3, err := LoadOrCreateToken(dir, "", customPath)
	if err != nil || len(tok3) != 64 {
		t.Fatalf("custom token = %q err=%v", tok3, err)
	}
	assertPrivateFile(t, customPath, "custom token file")
	if runtime.GOOS != "windows" {
		if d, err := os.Stat(customDir); err != nil || d.Mode().Perm() != 0o700 {
			t.Fatalf("custom token dir mode = %v err=%v", d.Mode().Perm(), err)
		}
	}
}
