// Package fakesidecar is a small Go stand-in for qm-transfer used by tests on
// every platform. Tests copy the current test binary to a file named
// fake-sidecar(.exe); its TestMain calls RunAsHelper first, so the same binary
// acts as the sidecar process without a shell script.
package fakesidecar

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// EnvConfig names the JSON Config file read by the fake sidecar process.
const EnvConfig = "QM_FAKE_SIDECAR_CONFIG"

// Config controls the fake sidecar's responses and optional logs.
type Config struct {
	StartLog       string            `json:"startLog,omitempty"`
	StartText      string            `json:"startText,omitempty"`
	ExitLog        string            `json:"exitLog,omitempty"`
	ExitText       string            `json:"exitText,omitempty"`
	CmdLog         string            `json:"cmdLog,omitempty"`
	CmdLogOnly     []string          `json:"cmdLogOnly,omitempty"`
	NameLog        string            `json:"nameLog,omitempty"`
	NameLogOnly    []string          `json:"nameLogOnly,omitempty"`
	EnvOut         map[string]string `json:"envOut,omitempty"`
	SeedTicket     string            `json:"seedTicket,omitempty"`
	SeedIDFromID   bool              `json:"seedIdFromId,omitempty"`
	AckSeed        bool              `json:"ackSeed,omitempty"`
	CrashMarker    string            `json:"crashMarker,omitempty"`
	CrashDelayMs   int               `json:"crashDelayMs,omitempty"`
	UploadOnRate   bool              `json:"uploadOnRate,omitempty"`
	UploadBytes    uint64            `json:"uploadBytes,omitempty"`
	DownloadBytes  uint64            `json:"downloadBytes,omitempty"`
	DiscoverPeers  string            `json:"discoverPeers,omitempty"`
	PeersExchange  string            `json:"peersExchange,omitempty"`
	OutboardBase64 string            `json:"outboardBase64,omitempty"`
}

// WriteConfig writes cfg under dir and returns the file path.
func WriteConfig(dir string, cfg Config) (string, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("fake-sidecar-config-%d.json", time.Now().UnixNano()))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

var (
	mu      sync.Mutex
	exePath string
	tempDir string
)

// Setup copies the running test binary to a fake-sidecar executable that
// TestMain can recognize by its basename. Call once in each test package's
// TestMain before m.Run, and Cleanup after.
func Setup() error {
	mu.Lock()
	defer mu.Unlock()
	if exePath != "" {
		return nil
	}
	dir, err := os.MkdirTemp("", "qm-fake-sidecar-")
	if err != nil {
		return err
	}
	name := "fake-sidecar"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	srcPath, err := os.Executable()
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		_ = os.RemoveAll(dir)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	tempDir, exePath = dir, dst
	return nil
}

// Path returns the copied fake-sidecar executable path.
func Path() string {
	mu.Lock()
	defer mu.Unlock()
	if exePath == "" {
		log.Fatal("fakesidecar: Setup was not called in TestMain")
	}
	return exePath
}

// Cleanup removes the copied test binary.
func Cleanup() {
	mu.Lock()
	defer mu.Unlock()
	if tempDir != "" {
		_ = os.RemoveAll(tempDir)
	}
	tempDir, exePath = "", ""
}

// RunAsHelper runs the fake sidecar loop if this process is the copied
// fake-sidecar executable, and exits. Call at the very start of TestMain.
func RunAsHelper() {
	base := filepath.Base(os.Args[0])
	if base != "fake-sidecar" && base != "fake-sidecar.exe" {
		return
	}
	run()
	os.Exit(0)
}

func appendFile(path, text string) {
	if path == "" || text == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = io.WriteString(f, text)
		_ = f.Close()
	}
}

func allowed(list []string, name string) bool {
	if len(list) == 0 {
		return true
	}
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}

func run() {
	var cfg Config
	if path := os.Getenv(EnvConfig); path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &cfg)
		}
	}
	appendFile(cfg.StartLog, cfg.StartText)
	for env, out := range cfg.EnvOut {
		_ = os.WriteFile(out, []byte(os.Getenv(env)), 0o600)
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		var cmd struct {
			Cmd string `json:"cmd"`
			ID  uint64 `json:"id"`
		}
		_ = json.Unmarshal([]byte(line), &cmd)
		if allowed(cfg.CmdLogOnly, cmd.Cmd) {
			appendFile(cfg.CmdLog, line+"\n")
		}
		if allowed(cfg.NameLogOnly, cmd.Cmd) {
			appendFile(cfg.NameLog, cmd.Cmd+"\n")
		}
		ack := func() { fmt.Printf("{\"ev\":\"ack\",\"id\":%d}\n", cmd.ID) }
		switch cmd.Cmd {
		case "seed":
			if cfg.AckSeed {
				ack()
				continue
			}
			ticket := cfg.SeedTicket
			if ticket == "" {
				ticket = `{"id":"fake","addrs":[]}`
			}
			seedID := uint64(1)
			if cfg.SeedIDFromID {
				seedID = cmd.ID
			}
			fmt.Printf("{\"ev\":\"seeding\",\"id\":%d,\"seed_id\":%d,\"ticket\":%s}\n", cmd.ID, seedID, ticket)
			if cfg.CrashMarker != "" {
				if _, err := os.Stat(cfg.CrashMarker); os.IsNotExist(err) {
					_ = os.WriteFile(cfg.CrashMarker, []byte("1"), 0o600)
					delay := cfg.CrashDelayMs
					if delay <= 0 {
						delay = 1000
					}
					time.Sleep(time.Duration(delay) * time.Millisecond)
					os.Exit(1)
				}
			}
		case "stop_seed":
			ack()
		case "set_rate":
			ack()
			if cfg.UploadOnRate {
				up, down := cfg.UploadBytes, cfg.DownloadBytes
				if up == 0 {
					up = 12345
				}
				if down == 0 {
					down = 4321
				}
				fmt.Printf("{\"ev\":\"upload\",\"bytes\":%d}\n", up)
				fmt.Printf("{\"ev\":\"download\",\"bytes\":%d}\n", down)
			}
		case "discover":
			peers := cfg.DiscoverPeers
			if peers == "" {
				peers = "[]"
			}
			fmt.Printf("{\"ev\":\"peers\",\"id\":%d,\"peers\":%s}\n", cmd.ID, peers)
		case "peers":
			peers := cfg.PeersExchange
			if peers == "" {
				peers = "[]"
			}
			fmt.Printf("{\"ev\":\"peers\",\"id\":%d,\"peers\":%s}\n", cmd.ID, peers)
		case "outboard":
			outboard := cfg.OutboardBase64
			if outboard == "" {
				outboard = "AQID"
			}
			fmt.Printf("{\"ev\":\"outboard\",\"id\":%d,\"outboard\":%q}\n", cmd.ID, outboard)
		case "fetch":
			fmt.Printf("{\"ev\":\"done\",\"id\":%d,\"ok\":true,\"missing\":[]}\n", cmd.ID)
		default:
			ack()
		}
	}
	appendFile(cfg.ExitLog, cfg.ExitText)
}
