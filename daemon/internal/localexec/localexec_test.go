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
