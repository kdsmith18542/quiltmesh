package main

// p2p drives the product transfer sidecar (qm-transfer) directly, to test
// peer transfer with one side inside the sandbox:
//
//	qm-s5 mkdata -out F -mib 64                  test file + F.tiles.json
//	qm-s5 p2p seed  -sidecar S -file F -ticket-out P [-bind ADDR] [-secs N]
//	qm-s5 p2p fetch -sidecar S -file F -ticket P -out O

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"lukechampine.com/blake3"
)

type tileDef struct {
	ID     string `json:"id"`
	Offset uint64 `json:"offset"`
	Length uint64 `json:"length"`
}

func mkdata(argv []string) {
	fs := flag.NewFlagSet("mkdata", flag.ExitOnError)
	out := fs.String("out", "", "file to write")
	mib := fs.Int("mib", 64, "size in MiB (8 MiB tiles)")
	_ = fs.Parse(argv)
	const tile = 8 << 20
	f, err := os.Create(*out)
	if err != nil {
		die(err.Error())
	}
	var tiles []tileDef
	buf := make([]byte, tile)
	x := uint64(0x9e3779b97f4a7c15)
	for off := 0; off < *mib<<20; off += tile {
		for i := 0; i < tile; i += 8 {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			for j := 0; j < 8; j++ {
				buf[i+j] = byte(x >> (8 * j))
			}
		}
		if _, err := f.Write(buf); err != nil {
			die(err.Error())
		}
		h := blake3.Sum256(buf)
		tiles = append(tiles, tileDef{ID: "tile:" + hex.EncodeToString(h[:]), Offset: uint64(off), Length: tile})
	}
	f.Close()
	b, _ := json.Marshal(tiles)
	if err := os.WriteFile(*out+".tiles.json", b, 0o644); err != nil {
		die(err.Error())
	}
	fmt.Printf("wrote %s (%d tiles)\n", *out, len(tiles))
}

type sidecarProc struct {
	in  io.WriteCloser
	ev  chan map[string]any
	cmd *exec.Cmd
}

func startSidecar(path string) *sidecarProc {
	cmd := exec.Command(path)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		die("start sidecar: " + err.Error())
	}
	p := &sidecarProc{in: in, ev: make(chan map[string]any, 64), cmd: cmd}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<16), 1<<22)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				p.ev <- m
			}
		}
		close(p.ev)
	}()
	return p
}

func (p *sidecarProc) send(v any) {
	b, _ := json.Marshal(v)
	if _, err := p.in.Write(append(b, '\n')); err != nil {
		die("sidecar write: " + err.Error())
	}
}

// wait returns the first event with one of the given names for request id.
func (p *sidecarProc) wait(id float64, timeout time.Duration, names ...string) map[string]any {
	deadline := time.After(timeout)
	for {
		select {
		case m, ok := <-p.ev:
			if !ok {
				die("sidecar exited")
			}
			if m["id"] != id && m["ev"] != "ready" {
				continue
			}
			for _, n := range names {
				if m["ev"] == n {
					return m
				}
			}
			if m["ev"] == "error" {
				die(fmt.Sprintf("sidecar error: %v", m["msg"]))
			}
		case <-deadline:
			die("timed out waiting for sidecar")
		}
	}
}

func p2p(argv []string) {
	if len(argv) < 1 {
		die("p2p seed|fetch ...")
	}
	fs := flag.NewFlagSet("p2p", flag.ExitOnError)
	sidecar := fs.String("sidecar", "", "qm-transfer path")
	file := fs.String("file", "", "data file (tiles from FILE.tiles.json)")
	ticketPath := fs.String("ticket", "", "seeder ticket file (fetch)")
	ticketOut := fs.String("ticket-out", "", "write the seeder ticket here (seed)")
	bind := fs.String("bind", "0.0.0.0:0", "UDP bind address")
	out := fs.String("out", "", "output file (fetch)")
	secs := fs.Int("secs", 120, "seed for this long")
	_ = fs.Parse(argv[1:])
	raw, err := os.ReadFile(*file + ".tiles.json")
	if err != nil {
		die(err.Error())
	}
	var tiles []tileDef
	if err := json.Unmarshal(raw, &tiles); err != nil {
		die(err.Error())
	}
	sc := startSidecar(*sidecar)
	sc.wait(0, 20*time.Second, "ready")
	switch argv[0] {
	case "seed":
		sc.send(map[string]any{"cmd": "seed", "id": 1, "file": *file, "tiles": tiles, "man": "s5-test", "bind": *bind})
		m := sc.wait(1, 60*time.Second, "seeding")
		t, _ := json.Marshal(m["ticket"])
		if err := os.WriteFile(*ticketOut, t, 0o644); err != nil {
			die(err.Error())
		}
		fmt.Printf("seeding; ticket %s\n", t)
		time.Sleep(time.Duration(*secs) * time.Second)
	case "fetch":
		tk, err := os.ReadFile(*ticketPath)
		if err != nil {
			die(err.Error())
		}
		var size uint64
		for _, t := range tiles {
			size += t.Length
		}
		f, err := os.Create(*out)
		if err != nil {
			die(err.Error())
		}
		_ = f.Truncate(int64(size))
		f.Close()
		start := time.Now()
		sc.send(map[string]any{"cmd": "fetch", "id": 2, "out": *out, "tiles": tiles, "peers": []json.RawMessage{tk}, "bind": *bind})
		m := sc.wait(2, 5*time.Minute, "done")
		el := time.Since(start)
		fmt.Printf("fetch ok=%v missing=%v bytes=%v in %.1fs (%.0f Mbit/s)\n", m["ok"], m["missing"], m["bytes"], el.Seconds(), float64(size)*8/el.Seconds()/1e6)
		if m["ok"] != true {
			os.Exit(1)
		}
	default:
		die("p2p seed|fetch")
	}
	_ = sc.in.Close()
	_ = sc.cmd.Wait()
}
