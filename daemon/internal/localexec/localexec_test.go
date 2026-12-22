package localexec

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if out := os.Getenv("QM_LOCALEXEC_TEST_OUT"); out != "" {
		mode := os.Getenv("QM_LOCALEXEC_TEST_MODE")
		if len(os.Args) > 1 && os.Args[1] == "sleep" {
			mode = "sleep"
		}
		if mode == "sleep" {
			time.Sleep(30 * time.Second)
			os.Exit(0)
		}
		if mode == "gpu-env" {
			_ = os.WriteFile(out, []byte(os.Getenv(GPUBackendEnv)), 0o600)
			os.Exit(0)
		}
		_ = os.WriteFile(out, []byte(os.Getenv("LLAMA_API_KEY")), 0o600)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testEndpoint(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("qm-localexec-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	if runtime.GOOS == "windows" {
		return `pipe:\\.\pipe\` + name
	}
	dir, err := os.MkdirTemp("", "qml-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return "unix:" + filepath.Join(dir, "s")
}

func TestServerSpawnStopAndCloseKillsChildren(t *testing.T) {
	endpoint := testEndpoint(t)
	srv, err := NewServer(endpoint, os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	defer srv.Close()
	client, err := Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Disallowed executable is rejected.
	if _, err := client.Spawn(filepath.Join(t.TempDir(), "other"), nil, "k"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("disallowed exec err = %v", err)
	}

	out := filepath.Join(t.TempDir(), "child.out")
	t.Setenv("QM_LOCALEXEC_TEST_OUT", out)
	t.Setenv("QM_LOCALEXEC_TEST_MODE", "write")
	pid, err := client.Spawn(os.Args[0], nil, "secret-key")
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	ev := <-client.Wait(pid)
	if err := ExitError(ev); err != nil {
		t.Fatalf("child exit = %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "secret-key" {
		t.Fatalf("child key = %q", raw)
	}

	// Stop terminates a running child.
	pid, err = client.Spawn(os.Args[0], []string{"sleep"}, "k")
	if err != nil {
		t.Fatalf("Spawn sleep: %v", err)
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- client.Stop(pid) }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop timed out")
	}

	// Closing the connection kills a running child without an explicit stop.
	if _, err := client.Spawn(os.Args[0], []string{"sleep"}, "k"); err != nil {
		t.Fatalf("Spawn sleep2: %v", err)
	}
	client.Close()
	time.Sleep(150 * time.Millisecond)
	srv.Close()
}

func TestGPUBackendBeside(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "llama-server")
	if got := GPUBackendBeside(exe); got != "" {
		t.Fatalf("no backend shipped, got %q", got)
	}
	name := "libggml-vulkan.so"
	if runtime.GOOS == "windows" {
		name = "ggml-vulkan.dll"
	}
	want := filepath.Join(dir, "gpu", name)
	if err := os.MkdirAll(filepath.Dir(want), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := GPUBackendBeside(exe); got != want {
		t.Fatalf("backend = %q, want %q", got, want)
	}
	if GPUBackendBeside("") != "" {
		t.Fatal("empty exec path should give no backend")
	}
}

func TestSpawnGPUSetsBackendFromAllowedExecutable(t *testing.T) {
	backend := GPUBackendBeside(os.Args[0])
	if backend == "" {
		name := "libggml-vulkan.so"
		if runtime.GOOS == "windows" {
			name = "ggml-vulkan.dll"
		}
		backend = filepath.Join(filepath.Dir(os.Args[0]), "gpu", name)
		if err := os.MkdirAll(filepath.Dir(backend), 0o700); err != nil {
			t.Skipf("cannot create backend beside test binary: %v", err)
		}
		if err := os.WriteFile(backend, []byte("x"), 0o600); err != nil {
			t.Skipf("cannot create backend beside test binary: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(backend)) })
	}
	endpoint := testEndpoint(t)
	srv, err := NewServer(endpoint, os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	defer srv.Close()
	client, err := Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	t.Setenv("QM_LOCALEXEC_TEST_MODE", "gpu-env")
	for _, gpu := range []bool{true, false} {
		out := filepath.Join(t.TempDir(), "child.out")
		t.Setenv("QM_LOCALEXEC_TEST_OUT", out)
		t.Setenv(GPUBackendEnv, "/inherited/backend") // the helper must not pass its own value on
		pid, err := client.SpawnWith(os.Args[0], nil, "k", SpawnOptions{GPU: gpu})
		if err != nil {
			t.Fatal(err)
		}
		if err := ExitError(<-client.Wait(pid)); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(out)
		if gpu && string(raw) != backend {
			t.Fatalf("GPU spawn backend = %q, want %q", raw, backend)
		}
		if !gpu && string(raw) != "" {
			t.Fatalf("CPU spawn backend = %q, want none", raw)
		}
	}
}
