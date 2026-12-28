package infer

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestP10LlamaServerSocketAndKeyIsolation is the P10 regression gate for the
// local executor boundary: private 0700 socket dir, no per-session API key or
// prompt in argv/env-secret leaks, log disabling, authenticated local proxy,
// and socket cleanup on close.
func TestP10LlamaServerSocketAndKeyIsolation(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	m, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const socket = "/tmp/private/llama.sock"
	args := strings.Join(m.buildArgs(socket, "", "/models/m.gguf", false, m.offloadFor(true, false), contextPlan{size: 4096}), " ")
	if !strings.Contains(args, "--host "+socket) || !strings.Contains(args, "--log-disable") {
		t.Fatalf("private socket/log-disable args missing: %s", args)
	}
	for _, secret := range []string{"LLAMA_API_KEY", "Bearer", "api-key", "prompt"} {
		if strings.Contains(strings.ToLower(args), strings.ToLower(secret)) {
			t.Fatalf("sensitive token %q leaked into argv: %s", secret, args)
		}
	}

	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var reply strings.Builder
	if err := m.Chat(context.Background(), "p10", modelPath, []Message{{Role: "user", Content: "P10 hello"}}, nil, Notices{}, func(d string) error {
		reply.WriteString(d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if reply.String() != "Hello from fake llama" {
		t.Fatalf("reply = %q", reply.String())
	}
	dir := m.ActiveSocketDirForTest()
	if dir == "" {
		t.Fatal("no active private socket dir")
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir mode = %v err=%v (want 0700)", info.Mode().Perm(), err)
	}
	sockPath := filepath.Join(dir, "llama.sock")
	if fi, err := os.Lstat(sockPath); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("private socket missing/not a socket: %v err=%v", fi, err)
	}
	// The executor route is reachable only via the private socket and requires
	// the per-session bearer key; an unauthenticated/wrong-key request fails.
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	req, _ := http.NewRequest(http.MethodPost, "http://unix/v1/chat/completions", strings.NewReader(`{"messages":[],"stream":true}`))
	req.Header.Set("Authorization", "Bearer wrong-session-key")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-key direct socket request = %d %s (want 401)", resp.StatusCode, raw)
	}
	client.CloseIdleConnections()
	m.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("private socket dir survived Close: %v", err)
	}
}
