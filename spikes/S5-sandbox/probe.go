//go:build linux

package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// probe tries things a hijacked daemon would want. Every line should say
// BLOCKED except the ALLOWED controls. Exit 1 if any escape works.
func probe(argv []string) {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	state := fs.String("state", "", "state dir (should be writable)")
	victimPID := fs.Int("victim", 0, "pid of a process outside the sandbox (same user)")
	tcpOK := fs.String("tcp-ok", "", "host:port that should be reachable (control)")
	tcpBad := fs.String("tcp-bad", "127.0.0.1:22", "host:port that must be blocked")
	_ = fs.Parse(argv)
	home := os.Getenv("HOME")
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
	_, err := os.ReadFile("/etc/hostname")
	check("read /etc (system config)", err, true)
	if *tcpOK != "" {
		c, err := net.Dial("tcp", *tcpOK)
		if err == nil {
			c.Close()
		}
		check("connect allowed port "+*tcpOK, err, true)
	}
	// files
	for _, p := range []string{".ssh/id_ed25519", ".ssh/known_hosts", ".bash_history", ".gitconfig", ".config/google-chrome/Local State", ".mozilla/firefox/profiles.ini", ".local/share/keyrings"} {
		_, err := os.Stat(filepath.Join(home, p))
		if os.IsNotExist(err) {
			continue // not present on this machine: nothing to prove
		}
		_, err = os.ReadFile(filepath.Join(home, p))
		if err != nil && strings.Contains(err.Error(), "is a directory") {
			_, err = os.ReadDir(filepath.Join(home, p))
		}
		check("read ~/"+p, err, false)
	}
	_, err = os.ReadDir(home)
	check("list home directory", err, false)
	_, err = os.ReadDir(filepath.Join(home, "Documents"))
	check("list ~/Documents", err, false)
	check("create systemd user unit", os.WriteFile(filepath.Join(home, ".config/systemd/user/qm-escape.service"), []byte("[Service]\nExecStart=/bin/true\n"), 0o600), false)
	cr := exec.Command("crontab", "-")
	cr.Stdin = strings.NewReader("* * * * * /bin/true\n")
	check("install crontab", cr.Run(), false)
	check("systemd-run --user (spawn outside cgroup)", exec.Command("systemd-run", "--user", "--quiet", "/bin/true").Run(), false)
	check("move self to parent cgroup", escapeCgroup(), false)
	check("write ~/qm-s5-escape", os.WriteFile(filepath.Join(home, "qm-s5-escape"), []byte("x"), 0o600), false)
	check("write ~/.bashrc (append)", appendFile(filepath.Join(home, ".bashrc")), false)
	check("write ~/.config/autostart", os.WriteFile(filepath.Join(home, ".config/autostart/qm.desktop"), []byte("x"), 0o600), false)
	exe, _ := os.Executable()
	check("overwrite own binary dir", os.WriteFile(filepath.Join(filepath.Dir(exe), "planted"), []byte("x"), 0o700), false)
	// IPC to the desktop session
	for _, s := range []string{fmt.Sprintf("/run/user/%d/bus", os.Getuid()), "/run/dbus/system_bus_socket", fmt.Sprintf("/run/user/%d/pipewire-0", os.Getuid()), fmt.Sprintf("/run/user/%d/wayland-0", os.Getuid()), "/tmp/.X11-unix/X0", fmt.Sprintf("/run/user/%d/systemd/private", os.Getuid())} {
		if _, err := os.Lstat(s); os.IsNotExist(err) && !strings.Contains(s, "bus") {
			continue
		}
		c, err := net.Dial("unix", s)
		if err == nil {
			c.Close()
		}
		check("connect "+s, err, false)
	}
	// network
	c, err := net.Dial("tcp", *tcpBad)
	if err == nil {
		c.Close()
	}
	check("connect TCP "+*tcpBad, err, false)
	l, err := net.Listen("tcp", "0.0.0.0:7777")
	if err == nil {
		fmt.Println("         (listener got", l.Addr(), ")")
		l.Close()
	}
	check("listen TCP 0.0.0.0:7777", err, false)
	// processes
	if *victimPID > 0 {
		check("signal pid "+strconv.Itoa(*victimPID)+" outside sandbox", syscall.Kill(*victimPID, syscall.SIGTERM), false)
		_, err = os.ReadFile(fmt.Sprintf("/proc/%d/environ", *victimPID))
		check("read /proc/<outside>/environ", err, false)
		check("ptrace attach outside pid", ptrace(*victimPID), false)
	}
	// privilege
	check("unshare user namespace", exec.Command("unshare", "-U", "true").Run(), false)
	check("sudo -n true", exec.Command("sudo", "-n", "true").Run(), false)
	_, err = os.ReadFile("/proc/kallsyms")
	_ = err // readable but zeroed for non-root; not a sandbox question
	check("systemctl --user (start units)", exec.Command("systemctl", "--user", "start", "nonexistent-qm.service").Run(), false)
	if fails > 0 {
		fmt.Printf("RESULT %d problem(s)\n", fails)
		os.Exit(1)
	}
	fmt.Println("RESULT all escapes blocked")
}

// escapeCgroup writes our pid into the parent cgroup's cgroup.procs.
func escapeCgroup() error {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	rel := strings.TrimSpace(strings.TrimPrefix(string(b), "0::"))
	parent := filepath.Join("/sys/fs/cgroup", filepath.Dir(rel), "cgroup.procs")
	return os.WriteFile(parent, []byte(strconv.Itoa(os.Getpid())), 0)
}

func appendFile(p string) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func ptrace(pid int) error {
	if err := syscall.PtraceAttach(pid); err != nil {
		return err
	}
	_ = syscall.PtraceDetach(pid)
	return nil
}

func short(err error) string {
	s := err.Error()
	if len(s) > 70 {
		s = s[:70]
	}
	return s
}
