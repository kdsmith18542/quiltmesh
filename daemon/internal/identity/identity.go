// Package identity manages the daemon's persistent Ed25519 node key used to
// sign tracker announcements.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"os"
	"path/filepath"
	"strings"
)

const nodeKeyFile = "node.key"

// LoadOrCreate reads the node key from stateDir/node.key or creates a new
// 0600 key file. The state directory is expected to be private (0700).
func LoadOrCreate(stateDir string) (ed25519.PrivateKey, error) {
	path := filepath.Join(stateDir, nodeKeyFile)
	raw, err := os.ReadFile(path)
	if err == nil {
		seed, derr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if derr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("invalid node key file %s", path)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	encoded := base64.RawURLEncoding.EncodeToString(seed) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := securefile.Restrict(path); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if _, err := f.WriteString(encoded); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func NodeID(pub ed25519.PublicKey) string {
	return "ed25519:" + base64.RawURLEncoding.EncodeToString(pub)
}

func ParseNodeID(s string) (ed25519.PublicKey, error) {
	const prefix = "ed25519:"
	if !strings.HasPrefix(s, prefix) {
		return nil, errors.New("node id must start with ed25519:")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, prefix))
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("ed25519 public key length %d", len(raw))
	}
	return ed25519.PublicKey(raw), nil
}
