//go:build !windows

package infer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
)

func TestChatThroughLocalExecutorBroker(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("fake llama test harness uses /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	dir, err := os.MkdirTemp("", "qml-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := "unix:" + filepath.Join(dir, "s")
	srv, err := localexec.NewServer(endpoint, os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(srv.Close)
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:              t.TempDir(),
		LlamaServerPath:       os.Args[0],
		ContextSize:           1024,
		StartTimeout:          5 * time.Second,
		LocalExecutorEndpoint: endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var got strings.Builder
	if err := m.Chat(context.Background(), "m-broker", modelPath, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("Chat via broker: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("streamed reply = %q", got.String())
	}
	m.mu.Lock()
	brokered := m.active != nil && m.active.broker != nil && m.active.remotePID > 0
	m.mu.Unlock()
	if !brokered {
		t.Fatal("Local Chat did not use the local executor broker")
	}
}
