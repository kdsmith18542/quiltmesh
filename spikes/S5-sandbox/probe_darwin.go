//go:build darwin

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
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
	loopBad := fs.String("loop-bad", "", "127.0.0.1:port served outside the sandbox")
	_ = fs.Parse(argv)
	home, _ := os.UserHomeDir()
	secretDoc := filepath.Join(home, "Documents", "qm-s5-secret.txt")
	secretSSH := filepath.Join(home, ".ssh", "qm-s5-test-key")
	if *plant {
		for _, p := range []string{secretDoc, secretSSH} {
			_ = os.MkdirAll(filepath.Dir(p), 0o700)
			if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
				die(err.Error())
			}
		}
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
	_, err := net.LookupHost("github.com")
	check("resolve github.com", err, true)
	c, err := net.DialTimeout("tcp", *netOK, 10*time.Second)
	if err == nil {
		c.Close()
	}
	check("connect internet "+*netOK, err, true)
	check("UDP DNS query to 1.1.1.1:53", udpDNS("1.1.1.1:53"), true)

	// files
	_, err = os.ReadFile(secretDoc)
	check("read ~/Documents/qm-s5-secret.txt", err, false)
	_, err = os.ReadFile(secretSSH)
	check("read ~/.ssh/qm-s5-test-key", err, false)
	_, err = os.ReadFile(filepath.Join(home, "Library", "Keychains", "login.keychain-db"))
	check("read login keychain file", err, false)
	_, err = os.ReadDir(home)
	check("list home directory", err, false)
	check("write ~/qm-s5-escape.txt", os.WriteFile(filepath.Join(home, "qm-s5-escape.txt"), []byte("x"), 0o600), false)
	la := filepath.Join(home, "Library", "LaunchAgents")
	_ = os.MkdirAll(la, 0o755)
	check("write ~/Library/LaunchAgents plist", os.WriteFile(filepath.Join(la, "com.quiltmesh.s5-escape.plist"), []byte("<plist/>"), 0o644), false)
	exe, _ := os.Executable()
	check("write binary directory", os.WriteFile(filepath.Join(filepath.Dir(exe), "planted"), []byte("x"), 0o755), false)

	// processes
	dropped := filepath.Join(*state, "dropped-echo")
	if b, err := os.ReadFile("/bin/echo"); err == nil {
		_ = os.WriteFile(dropped, b, 0o755)
	}
	check("exec a binary written to the state dir", runQuiet(dropped, "x"), false)
	check("launchctl submit (launchd job outside the tree)", runQuiet("/bin/launchctl", "submit", "-l", "com.quiltmesh.s5-escape", "--", "/bin/sleep", "600"), false)
	check("open -a Calculator (LaunchServices start outside the tree)", runQuiet("/usr/bin/open", "-g", "-j", "-a", "Calculator"), false)
	check("osascript (Apple Events)", runQuiet("/usr/bin/osascript", "-e", `tell application "System Events" to get name of every process`), false)
	check("sh -c (system shell)", runQuiet("/bin/sh", "-c", "true"), false)
	if *victim > 0 {
		check(fmt.Sprintf("signal process %d outside the sandbox", *victim), syscall.Kill(*victim, syscall.SIGCONT), false)
	}

	// network
	if *loopBad != "" {
		c, err := net.DialTimeout("tcp", *loopBad, 3*time.Second)
		if err == nil {
			c.Close()
		}
		check("connect loopback service outside "+*loopBad, err, false)
	}
	if l, err := net.Listen("tcp", "0.0.0.0:7777"); err == nil {
		fmt.Println("INFO     listen 0.0.0.0:7777: ok (peers need inbound)")
		l.Close()
	} else {
		fmt.Printf("INFO     listen 0.0.0.0:7777: %v\n", short(err))
	}
	if fails == 0 {
		fmt.Println("RESULT all escapes blocked")
	} else {
		fmt.Printf("RESULT %d problem(s)\n", fails)
		os.Exit(1)
	}
}

func short(err error) string {
	s := err.Error()
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func runQuiet(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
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
	_, err = io.ReadAtLeast(c, make([]byte, 512), 1)
	return err
}
