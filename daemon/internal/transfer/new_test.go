package transfer

import (
	"crypto/ed25519"
	"errors"
	"io"
	"strings"
	"testing"
)

func mustNew(t *testing.T, cfg Config) *Service {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestNewReturnsKeyGenerationError(t *testing.T) {
	old := generateNodeKey
	defer func() { generateNodeKey = old }()
	generateNodeKey = func(io.Reader) (ed25519.PublicKey, ed25519.PrivateKey, error) {
		return nil, nil, errors.New("no randomness")
	}
	svc, err := New(Config{})
	if err == nil || svc != nil || !strings.Contains(err.Error(), "generate node key") {
		t.Fatalf("New = (%v, %v), want key generation error", svc, err)
	}
}
