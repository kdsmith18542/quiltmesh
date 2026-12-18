package main

// qm-s3 selftest --sidecar <qm-s1>: cross-platform smoke test for CI.
// 1. seed a generated test file through one sidecar;
// 2. fetch it through a second, killing that sidecar at 50% (the daemon
//    must restart it and resume);
// 3. run a child daemon, kill it, and check its sidecar exits on its own.

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

func selftest(args []string) {
	fs := flag.NewFlagSet("selftest", flag.ExitOnError)
	side := fs.String("sidecar", "qm-s1", "sidecar binary")
	mib := fs.Int("mib", 256, "test file size")
	_ = fs.Parse(args)
	dir, err := os.MkdirTemp("", "qm-s3-")
	if err != nil {
		fatalf("%v", err)
	}
	defer os.RemoveAll(dir)
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	man := filepath.Join(dir, "src.json")
	if out, err := exec.Command(*side, "test-data", "--out", src, "--mib", strconv.Itoa(*mib)).CombinedOutput(); err != nil {
		fatalf("test-data: %v %s", err, out)
	}
	res := map[string]any{}

	// 1. seeder
	sd := NewSidecar(*side)
	if err := sd.Start(); err != nil {
		fatalf("seeder: %v", err)
	}
	_, _ = sd.Send("seed", map[string]any{"file": src, "manifest": man, "bind": "127.0.0.1:0"})
	var ticket json.RawMessage
	for e := range sd.Events {
		if e.Ev == "seeding" {
			ticket = e.Ticket
			break
		}
		if e.Ev == "error" || e.Ev == "fatal" {
			fatalf("seed: %s", e.Msg)
		}
	}
	go func() {
		for range sd.Events {
		}
	}()
	tf := filepath.Join(dir, "seed.t")
	_ = os.WriteFile(tf, ticket, 0o644)

	// 2. fetch with one crash
	fc := NewSidecar(*side)
	t0 := time.Now()
	if err := fc.Start(); err != nil {
		fatalf("fetcher: %v", err)
	}
	_, _ = fc.Send("fetch", map[string]any{"manifest": man, "out": dst, "peers": []json.RawMessage{ticket}})
	crashed := false
	ok := false
	for e := range fc.Events {
		if e.Ev == "progress" && !crashed && e.Total > 0 && e.Bytes*2 >= e.Total {
			crashed = true
			fc.Kill9()
		}
		if e.Ev == "done" || e.Ev == "error" || e.Ev == "fatal" {
			ok = e.OK
			res["fetch_event"], res["fetch_msg"] = e.Ev, e.Msg
			var st map[string]any
			_ = json.Unmarshal(e.Stats, &st)
			res["resumed_pieces"], res["sha256_ok"] = st["resumed_tiles"], st["sha256_ok"]
			break
		}
	}
	go fc.Stop()
	res["fetch_ok"], res["fetch_seconds"], res["crashed"], res["restarts"] = ok, time.Since(t0).Seconds(), crashed, fc.Restarts
	pass := ok && crashed && fc.Restarts == 1

	// 3. kill a child daemon mid-fetch; its sidecar must exit by itself
	_ = os.Remove(dst)
	_ = os.Remove(filepath.Join(dir, "dst.have"))
	self, _ := os.Executable()
	child := exec.Command(self, "fetch", "--sidecar", *side, "--manifest", man, "--out", dst, "--peer", tf)
	stderr, _ := child.StderrPipe()
	if err := child.Start(); err != nil {
		fatalf("child: %v", err)
	}
	pid := 0
	re := regexp.MustCompile(`sidecar ready pid=(\d+)`)
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		if m := re.FindStringSubmatch(sc.Text()); m != nil {
			pid, _ = strconv.Atoi(m[1])
			break
		}
	}
	go func() {
		for sc.Scan() {
		}
	}()
	time.Sleep(300 * time.Millisecond)
	_ = child.Process.Kill()
	_ = child.Wait()
	tk := time.Now()
	gone := waitGone(pid, 5*time.Second)
	res["orphan_pid"], res["orphan_exited"], res["orphan_exit_ms"] = pid, gone, time.Since(tk).Milliseconds()
	pass = pass && pid > 0 && gone

	sd.Stop()
	res["pass"] = pass
	j, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(j))
	if !pass {
		os.Exit(1)
	}
}
