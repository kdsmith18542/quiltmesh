package identity

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadOrCreatePersists(t *testing.T) {
	dir := t.TempDir()
	k1, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != ed25519.PrivateKeySize {
		t.Fatalf("key length = %d", len(k1))
	}
	path := filepath.Join(dir, "node.key")
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("node key mode = %v err=%v", st, err)
		}
	}
	k2, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k1, k2) {
		t.Fatal("node key changed across reload")
	}
	pub := k1.Public().(ed25519.PublicKey)
	id := NodeID(pub)
	parsed, err := ParseNodeID(id)
	if err != nil || !bytes.Equal(parsed, pub) {
		t.Fatalf("ParseNodeID = %v err=%v", parsed, err)
	}
	if _, err := ParseNodeID("bad"); err == nil {
		t.Fatal("accepted bad node id")
	}
	if err := os.WriteFile(path, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil {
		t.Fatal("accepted corrupt node key")
	}
}
