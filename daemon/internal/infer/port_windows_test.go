//go:build windows

package infer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecutorPortRaceRetriesWithNewPort(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA", "1")
	marker := filepath.Join(t.TempDir(), "bind-failed-once")
	t.Setenv("QM_FAKE_LLAMA_BIND_FAIL_ONCE", marker)
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var got strings.Builder
	err = m.Chat(context.Background(), "m-port", modelPath, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(delta string) error {
		got.WriteString(delta)
		return nil
	})
	if err != nil {
		t.Fatalf("chat after one port race: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("reply = %q", got.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("first attempt did not hit the simulated port race: %v", err)
	}
}
