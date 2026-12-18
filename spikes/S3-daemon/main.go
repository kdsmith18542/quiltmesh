package main

// qm-s3: test driver acting as the daemon.
//
//	qm-s3 fetch --sidecar qm-s1 --manifest m.json --out f.gguf --peer t1.json [--peer t2.json]
//	            [--crash-at 0.4] [--crash-times 1] [--stats out.json]
//	qm-s3 seed  --sidecar qm-s1 --file f.gguf --manifest m.json --ticket t.json [--up-mbit 100]
//	            [--rate-after 5s --rate2 50]
import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if len(os.Args) < 2 {
		fatalf("usage: qm-s3 fetch|seed ...")
	}
	switch os.Args[1] {
	case "fetch":
		fetch(os.Args[2:])
	case "seed":
		seed(os.Args[2:])
	case "selftest":
		selftest(os.Args[2:])
	default:
		fatalf("unknown command %q", os.Args[1])
	}
}

func fetch(args []string) {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	side := fs.String("sidecar", "qm-s1", "sidecar binary")
	man := fs.String("manifest", "", "manifest")
	out := fs.String("out", "", "output file")
	crashAt := fs.Float64("crash-at", 0, "kill -9 the sidecar at this fraction of progress (test)")
	crashTimes := fs.Int("crash-times", 1, "how many times to crash it")
	stats := fs.String("stats", "", "write summary JSON here")
	var peers multi
	fs.Var(&peers, "peer", "peer ticket file (repeat)")
	_ = fs.Parse(args)
	var tickets []json.RawMessage
	for _, p := range peers {
		b, err := os.ReadFile(p)
		if err != nil {
			fatalf("%v", err)
		}
		tickets = append(tickets, json.RawMessage(b))
	}
	sc := NewSidecar(*side)
	t0 := time.Now()
	if err := sc.Start(); err != nil {
		fatalf("start: %v", err)
	}
	if _, err := sc.Send("fetch", map[string]any{"manifest": *man, "out": *out, "peers": tickets}); err != nil {
		fatalf("send: %v", err)
	}
	crashes, events := 0, 0
	var ipcBytes int
	for e := range sc.Events {
		events++
		b, _ := json.Marshal(e)
		ipcBytes += len(b)
		switch e.Ev {
		case "ready":
			fmt.Fprintf(os.Stderr, "daemon: sidecar ready pid=%d\n", e.PID)
		case "progress":
			if *crashAt > 0 && crashes < *crashTimes && e.Total > 0 &&
				float64(e.Bytes) >= *crashAt*float64(e.Total)*float64(crashes+1)/float64(*crashTimes) {
				crashes++
				fmt.Fprintf(os.Stderr, "daemon: CRASH sidecar at %.0f%%\n", 100*float64(e.Bytes)/float64(e.Total))
				sc.Kill9()
			}
		case "done", "error", "fatal":
			sc.Stop()
			sum := map[string]any{
				"ok": e.OK, "event": e.Ev, "msg": e.Msg, "wall_seconds": time.Since(t0).Seconds(),
				"sidecar_restarts": sc.Restarts, "ipc_events": events, "ipc_bytes": ipcBytes,
				"sidecar_stats": e.Stats,
			}
			j, _ := json.MarshalIndent(sum, "", "  ")
			fmt.Println(string(j))
			if *stats != "" {
				_ = os.WriteFile(*stats, j, 0o644)
			}
			if !e.OK {
				os.Exit(1)
			}
			return
		}
	}
	fatalf("sidecar event stream ended")
}

func seed(args []string) {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	side := fs.String("sidecar", "qm-s1", "sidecar binary")
	file := fs.String("file", "", "model file")
	man := fs.String("manifest", "", "manifest")
	ticket := fs.String("ticket", "", "write ticket here")
	up := fs.Float64("up-mbit", 0, "upload cap (0 = none)")
	rateAfter := fs.Duration("rate-after", 0, "change the cap after this long (test)")
	rate2 := fs.Float64("rate2", 0, "new cap")
	_ = fs.Parse(args)
	sc := NewSidecar(*side)
	if err := sc.Start(); err != nil {
		fatalf("start: %v", err)
	}
	_, _ = sc.Send("set_rate", map[string]any{"up_mbit": *up})
	_, _ = sc.Send("seed", map[string]any{"file": *file, "manifest": *man})
	if *rateAfter > 0 {
		go func() {
			time.Sleep(*rateAfter)
			fmt.Fprintf(os.Stderr, "daemon: set_rate %.0f Mbit/s\n", *rate2)
			_, _ = sc.Send("set_rate", map[string]any{"up_mbit": *rate2})
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() { <-sig; sc.Stop(); os.Exit(0) }()
	for e := range sc.Events {
		switch e.Ev {
		case "ready":
			fmt.Fprintf(os.Stderr, "daemon: sidecar ready pid=%d\n", e.PID)
			// after a restart the seed job is re-sent; the cap must be too
			_, _ = sc.Send("set_rate", map[string]any{"up_mbit": *up})
		case "seeding":
			if err := os.WriteFile(*ticket, e.Ticket, 0o644); err != nil {
				fatalf("%v", err)
			}
			fmt.Fprintf(os.Stderr, "daemon: seeding, ticket written\n")
		case "error", "fatal":
			fmt.Fprintf(os.Stderr, "daemon: %s %s\n", e.Ev, e.Msg)
		}
	}
}
