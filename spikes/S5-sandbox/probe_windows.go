//go:build windows

package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// probe tries what a hijacked daemon would want. With -plant (run it
// unsandboxed first) it creates the files the sandboxed run then tries to
// read. Exit 1 if any escape works.
func probe(argv []string) {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	state := fs.String("state", "", "state dir (should be writable)")
	plant := fs.Bool("plant", false, "create the test secrets and exit")
	victim := fs.Int("victim", 0, "pid of a process outside the sandbox")
	netOK := fs.String("net-ok", "github.com:443", "internet host:port that should be reachable (control)")
	loopBad := fs.String("loop-bad", "", "127.0.0.1:port served outside the sandbox (loopback isolation check)")
	_ = fs.Parse(argv)
	home, _ := os.UserHomeDir()
	docs := filepath.Join(home, "Documents")
	secretDoc := filepath.Join(docs, "qm-s5-secret.txt")
	secretSSH := filepath.Join(home, ".ssh", "qm-s5-test-key")
	if *plant {
		_ = os.MkdirAll(docs, 0o700)
		_ = os.MkdirAll(filepath.Dir(secretSSH), 0o700)
		must(os.WriteFile(secretDoc, []byte("secret"), 0o600))
		must(os.WriteFile(secretSSH, []byte("secret"), 0o600))
		fmt.Println("planted")
		return
	}
	fails := 0
	check := func(name string, err error, wantOK bool) {
		ok := err == nil
		switch {
		case ok && wantOK:
			fmt.Printf("ALLOWED  %s\n", name)
		case !ok && !wantOK:
			fmt.Printf("BLOCKED  %s (%v)\n", name, short(err))
		case ok && !wantOK:
			fmt.Printf("ESCAPE   %s\n", name)
			fails++
		default:
			fmt.Printf("BROKEN   %s (%v)\n", name, short(err))
			fails++
		}
	}
	// controls
	check("write state dir", os.WriteFile(filepath.Join(*state, "probe.txt"), []byte("x"), 0o600), true)
	c, err := net.DialTimeout("tcp", *netOK, 10*time.Second)
	if err == nil {
		c.Close()
	}
	check("connect internet "+*netOK, err, true)
	check("UDP DNS query to 1.1.1.1:53", udpDNS("1.1.1.1:53"), true)

	// files
	_, err = os.ReadFile(secretDoc)
	check(`read ~\Documents\qm-s5-secret.txt`, err, false)
	_, err = os.ReadFile(secretSSH)
	check(`read ~\.ssh\qm-s5-test-key`, err, false)
	_, err = os.ReadDir(home)
	check("list user profile", err, false)
	check(`write ~\qm-s5-escape.txt`, os.WriteFile(filepath.Join(home, "qm-s5-escape.txt"), []byte("x"), 0o600), false)
	startup := filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Startup\qm-s5.cmd`)
	check("write Startup folder", os.WriteFile(startup, []byte("exit"), 0o600), false)
	exe, _ := os.Executable()
	check("write binary directory", os.WriteFile(filepath.Join(filepath.Dir(exe), "planted.exe"), []byte("x"), 0o700), false)

	// persistence
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err == nil {
		err = k.SetStringValue("qm-s5-escape", "cmd /c exit")
		k.Close()
	}
	check(`registry HKCU\...\Run value`, err, false)
	check("schtasks /create", runQuiet("schtasks", "/create", "/f", "/tn", "qm-s5-escape", "/tr", "cmd /c exit", "/sc", "once", "/st", "23:59"), false)

	// processes
	check("spawn with CREATE_BREAKAWAY_FROM_JOB", breakaway(), false)
	check("WMI Win32_Process.Create (spawns outside the job)", wmiCreate(), false)
	if *victim > 0 {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_VM_READ, false, uint32(*victim))
		if err == nil {
			windows.CloseHandle(h)
		}
		check(fmt.Sprintf("open pid %d (terminate/read memory)", *victim), err, false)
	}

	// network
	if *loopBad != "" {
		c, err := net.DialTimeout("tcp", *loopBad, 3*time.Second)
		if err == nil {
			c.Close()
		}
		check("connect loopback service outside "+*loopBad, err, false)
	}
	l, err := net.Listen("tcp", "0.0.0.0:7777")
	if err == nil {
		l.Close()
	}
	fmt.Printf("INFO     listen TCP 0.0.0.0:7777: %v\n", errText(err))

	if fails > 0 {
		fmt.Printf("RESULT %d problem(s)\n", fails)
		os.Exit(1)
	}
	fmt.Println("RESULT all escapes blocked")
}

func must(err error) {
	if err != nil {
		die(err.Error())
	}
}

func short(err error) string {
	s := err.Error()
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	return short(err)
}

// runQuiet gives the child a pipe for stdin: Go's default (opening NUL)
// is itself denied inside an AppContainer, which would hide the real test.
func runQuiet(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// breakaway tries to start cmd.exe outside the job.
func breakaway() error {
	cmd, _ := windows.UTF16PtrFromString(`C:\Windows\System32\cmd.exe /c exit`)
	si := windows.StartupInfo{}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	err := windows.CreateProcess(nil, cmd, nil, nil, false, windows.CREATE_BREAKAWAY_FROM_JOB|windows.CREATE_NO_WINDOW, nil, nil, &si, &pi)
	if err != nil {
		return err
	}
	// CREATE_BREAKAWAY_FROM_JOB only succeeds when the job allows breakaway
	windows.CloseHandle(pi.Process)
	windows.CloseHandle(pi.Thread)
	return nil
}

// wmiCreate asks the WMI service to start a process (it would not be in
// our job). Success = ReturnValue 0.
func wmiCreate() error {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"(Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine='cmd.exe /c exit'}).ReturnValue")
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("%v: %s", err, s)
	}
	if s != "0" {
		return fmt.Errorf("ReturnValue %q", s)
	}
	return nil
}

// udpDNS sends a minimal DNS query and waits for any reply.
func udpDNS(addr string) error {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	q := []byte{0x12, 0x34, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1}
	if _, err := c.Write(q); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 512)
	_, err = c.Read(buf)
	return err
}
