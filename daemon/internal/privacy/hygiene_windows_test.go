//go:build windows

package privacy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	testCrashModeEnv = "QM_PRIVACY_CRASH_HELPER"
	testModeEnv      = "QM_PRIVACY_MODE_HELPER"
)

var procRaiseException = windows.NewLazySystemDLL("kernel32.dll").NewProc("RaiseException")

func TestDisableCoreDumpsSetsWindowsErrorModeAndWERFlags(t *testing.T) {
	if err := DisableCoreDumps(); err != nil {
		t.Fatalf("DisableCoreDumps: %v", err)
	}
	const requiredMode = windows.SEM_FAILCRITICALERRORS | windows.SEM_NOGPFAULTERRORBOX | windows.SEM_NOOPENFILEERRORBOX
	if got := windowsErrorMode(); got&requiredMode != requiredMode {
		t.Fatalf("GetErrorMode = %#x, want at least %#x", got, requiredMode)
	}
	flags, err := windowsWERFlags()
	if err != nil {
		t.Fatalf("WerGetFlags: %v", err)
	}
	const requiredWER = werFaultReportingFlagNoHeap | werFaultReportingFlagDisableThreadSuspension |
		werFaultReportingNoUI | werFaultReportingDisableSnapshotCrash | werFaultReportingDisableSnapshotHang
	if flags&requiredWER != requiredWER {
		t.Fatalf("WerGetFlags = %#x, want at least %#x", flags, requiredWER)
	}
	if flags&0x0010 != 0 {
		t.Fatalf("WerGetFlags still has ALWAYS_SHOW_UI: %#x", flags)
	}
}

func TestDisableCoreDumpsChildInheritsErrorMode(t *testing.T) {
	// A sentinel unrelated to WER checks inheritance across CreateProcess.
	const sentinel = uint32(windows.SEM_NOALIGNMENTFAULTEXCEPT)
	old := windows.SetErrorMode(sentinel)
	defer windows.SetErrorMode(old)
	if err := DisableCoreDumps(); err != nil {
		t.Fatal(err)
	}
	if got := windowsErrorMode(); got&sentinel == 0 {
		t.Fatalf("DisableCoreDumps did not preserve existing error mode: %#x", got)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWindowsHelperProcess$")
	cmd.Env = append(os.Environ(), testModeEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	var mode uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%x", &mode); err != nil {
		t.Fatalf("helper output %q: %v", out, err)
	}
	const required = windows.SEM_FAILCRITICALERRORS | windows.SEM_NOGPFAULTERRORBOX | windows.SEM_NOOPENFILEERRORBOX
	if mode&sentinel == 0 || mode&required != required {
		t.Fatalf("child GetErrorMode = %#x, want sentinel %#x and %#x", mode, sentinel, required)
	}
}

func TestWindowsHelperProcess(t *testing.T) {
	if os.Getenv(testModeEnv) == "1" {
		fmt.Printf("%x\n", windowsErrorMode())
		os.Exit(0)
	}
	mode := os.Getenv(testCrashModeEnv)
	if mode == "" {
		t.Skip("helper process only")
	}
	// Simulate a process that has not been hardened by the Go runtime, so the
	// test fails if DisableCoreDumps does not suppress WER dumps.
	_ = windows.SetErrorMode(0)
	_ = setWindowsWERFlags(0)
	if mode == "hardened" {
		if err := DisableCoreDumps(); err != nil {
			os.Exit(3)
		}
	}
	const exceptionNonContinuable = 1
	procRaiseException.Call(0xc0000005, exceptionNonContinuable, 0, 0)
	os.Exit(4)
}

func configureLocalDumps(t *testing.T, exeName, dumpDir string) func() {
	t.Helper()
	keyPath := `SOFTWARE\Microsoft\Windows\Windows Error Reporting\LocalDumps\` + exeName
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE|registry.CREATE_SUB_KEY)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Skipf("cannot configure WER LocalDumps (need administrator): %v", err)
		}
		t.Fatalf("create LocalDumps key: %v", err)
	}
	set := func(name string, fn func() error) {
		if err := fn(); err != nil {
			_ = k.Close()
			_ = registry.DeleteKey(registry.LOCAL_MACHINE, keyPath)
			t.Fatalf("set %s: %v", name, err)
		}
	}
	set("DumpFolder", func() error { return k.SetExpandStringValue("DumpFolder", dumpDir) })
	set("DumpCount", func() error { return k.SetDWordValue("DumpCount", 4) })
	set("DumpType", func() error { return k.SetDWordValue("DumpType", 2) })
	_ = k.Close()
	return func() { _ = registry.DeleteKey(registry.LOCAL_MACHINE, keyPath) }
}

func dumpFiles(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".dmp") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func waitForDumps(dir string, present bool, d time.Duration) []string {
	deadline := time.Now().Add(d)
	for {
		files := dumpFiles(dir)
		if present == (len(files) > 0) || time.Now().After(deadline) {
			return files
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestWindowsCrashLeavesNoDumpAfterDisableCoreDumps(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	childExe := filepath.Join(dir, fmt.Sprintf("qm-privacy-crash-%d.exe", os.Getpid()))
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(childExe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		_ = src.Close()
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	dumpDir := filepath.Join(dir, "dumps")
	if err := os.MkdirAll(dumpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cleanup := configureLocalDumps(t, filepath.Base(childExe), dumpDir)
	defer cleanup()

	run := func(mode string) error {
		cmd := exec.Command(childExe, "-test.run=^TestWindowsHelperProcess$")
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(kv), "GOTRACEBACK=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		// The Go runtime only routes a fatal exception to WER when asked;
		// otherwise the control child would not exercise LocalDumps at all.
		cmd.Env = append(cmd.Env, testCrashModeEnv+"="+mode, "GOTRACEBACK=wer")
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		return cmd.Run()
	}

	// Control: an unhardened child must produce a dump, proving the test
	// setup actually asks WER to collect one.
	if err := run("control"); err == nil {
		t.Fatal("control crash child exited successfully")
	}
	control := waitForDumps(dumpDir, true, 15*time.Second)
	if len(control) == 0 {
		t.Skip("Windows Error Reporting did not write a LocalDump in this environment")
	}
	for _, f := range control {
		_ = os.Remove(f)
	}

	if err := run("hardened"); err == nil {
		t.Fatal("hardened crash child exited successfully")
	}
	if files := waitForDumps(dumpDir, true, 3*time.Second); len(files) != 0 {
		t.Fatalf("hardened child left a crash dump: %v", files)
	}
}
