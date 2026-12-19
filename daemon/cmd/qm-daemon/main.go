// qm-daemon is the Quiltmesh local daemon for the Phase 0 MVP.
//
// It owns the preview catalogue, verified HTTPS tile downloads, the local
// model library, the opt-in donation settings and a local llama-server
// executor. The Tauri UI talks to its loopback HTTP API using the token in
// <state-dir>/daemon.json (0600).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
)

const version = "0.1.0"

func defaultStateDir() string {
	if v := os.Getenv("QUILTMESH_STATE_DIR"); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "quiltmesh")
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type daemonConfig struct {
	URL       string    `json:"url"`
	Token     string    `json:"token"`
	PID       int       `json:"pid"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

func writeDaemonConfig(stateDir, url, token string) error {
	cfg := daemonConfig{
		URL:       url,
		Token:     token,
		PID:       os.Getpid(),
		Version:   version,
		StartedAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, "daemon.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(stateDir, "daemon.json")); err != nil {
		return err
	}
	return os.Chmod(filepath.Join(stateDir, "daemon.json"), 0o600)
}

func main() {
	stateDir := flag.String("state-dir", defaultStateDir(), "private state directory")
	addr := flag.String("addr", "127.0.0.1:8791", "loopback listen address")
	llamaPath := flag.String("llama-server", "", "path to llama-server (default: QUILTMESH_LLAMA_SERVER or PATH)")
	sidecarPath := flag.String("sidecar", "", "path to qm-transfer sidecar (default: QUILTMESH_SIDECAR, beside daemon, or PATH)")
	requestsURL := flag.String("requests-url", defaultRequestsURL(), "base URL of qm-requests board (/v0) to proxy under /api/requests (empty disables)")
	nativeTokenFile := flag.String("native-approval-token-file", os.Getenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE"), "0600 file holding the native approval token for PUT /api/governor/native (created in state dir if empty)")
	signedCatalog := flag.String("signed-catalog", os.Getenv("QUILTMESH_SIGNED_CATALOG"), "directory with signed tiler-list.json and manifests/*.json to add to the catalogue")
	trustRoots := flag.String("trust-roots", os.Getenv("QUILTMESH_TRUST_ROOTS"), "JSON file pinning index keys for -signed-catalog")
	uplinkMbit := flag.Float64("uplink-mbit", 20, "assumed/measured uplink capacity Mbit/s (upload cap = pct% of this)")
	p2pPort := flag.Int("p2p-port", 41641, "stable UDP port for seeding (0 = random; keep one port open/mapped while sharing)")
	contextSize := flag.Int("context", 4096, "llama-server context size (max 4096 in this MVP)")
	gpu := flag.Bool("gpu", false, "allow llama-server to use GPU offload (off by default for 8 GB safety)")
	watchStdin := flag.Bool("watch-stdin", false, "exit when stdin closes (for the Tauri supervisor)")
	var trackerURLs []string
	flag.Func("tracker", "tracker base URL (repeatable)", func(v string) error {
		if v != "" {
			trackerURLs = append(trackerURLs, v)
		}
		return nil
	})
	var relayURLs []string
	for _, u := range strings.Split(os.Getenv("QUILTMESH_RELAYS"), ",") {
		if u = strings.TrimSpace(u); u != "" {
			relayURLs = append(relayURLs, u)
		}
	}
	flag.Func("relay-url", "iroh relay URL for hole punching/connection setup (repeatable; relayed bulk is refused)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			relayURLs = append(relayURLs, v)
		}
		return nil
	})
	assumeIdle := flag.Bool("assume-idle", false, "headless donor: when user idle time can't be determined, count the machine as idle (default: not idle, so idle-only seeding waits)")
	showVersion := flag.Bool("version", false, "print version and exit")
	var extraOrigins []string
	flag.Func("allow-origin", "additional allowed browser Origin (repeatable; dev shells only)", func(v string) error {
		if v != "" {
			extraOrigins = append(extraOrigins, v)
		}
		return nil
	})
	flag.Parse()

	if *showVersion {
		fmt.Println("qm-daemon", version)
		return
	}
	if err := run(*stateDir, *addr, *llamaPath, *sidecarPath, *signedCatalog, *trustRoots, *uplinkMbit, *contextSize, *gpu, *watchStdin, extraOrigins, trackerURLs, relayURLs, *p2pPort, *assumeIdle, *requestsURL, *nativeTokenFile); err != nil {
		log.Fatal(err)
	}
}

func defaultRequestsURL() string {
	if v := strings.TrimSpace(os.Getenv("QUILTMESH_REQUESTS_URL")); v != "" {
		return v
	}
	return "http://127.0.0.1:8788"
}

func loadOrCreateNativeToken(stateDir, explicitPath string) (string, error) {
	path := strings.TrimSpace(explicitPath)
	if path == "" {
		path = filepath.Join(stateDir, "native-approval.token")
	}
	if raw, err := os.ReadFile(path); err == nil {
		st, statErr := os.Stat(path)
		if statErr != nil {
			return "", statErr
		}
		if st.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("native approval token file %s is group/world accessible (want 0600)", path)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("native approval token file %s is empty", path)
		}
		return tok, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return tok, nil
}

func run(stateDir, addr, llamaPath, sidecarPath, signedCatalog, trustRoots string, uplinkMbit float64, contextSize int, gpu, watchStdin bool, extraOrigins, trackerURLs, relayURLs []string, p2pPort int, assumeIdle bool, requestsURL, nativeTokenFile string) error {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	idle := hardware.NewIdleTracker(assumeIdle)
	power := hardware.NewPowerTracker()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	nativeToken, err := loadOrCreateNativeToken(stateDir, nativeTokenFile)
	if err != nil {
		return fmt.Errorf("native approval token: %w", err)
	}
	entries, err := catalog.Load()
	if err != nil {
		return err
	}
	var signedHosts []string
	if signedCatalog != "" || trustRoots != "" {
		if signedCatalog == "" || trustRoots == "" {
			return errors.New("-signed-catalog and -trust-roots must be provided together")
		}
		roots, err := catalog.LoadTrustRoots(trustRoots)
		if err != nil {
			return err
		}
		signed, hosts, tombstoned, err := catalog.LoadSignedDir(signedCatalog, roots, time.Now())
		if err != nil {
			return fmt.Errorf("signed catalog: %w", err)
		}
		known := map[string]bool{}
		for _, e := range entries {
			known[e.ID] = true
		}
		for _, e := range signed {
			if known[e.ID] {
				return fmt.Errorf("signed catalog entry %s collides with another catalogue entry", e.ID)
			}
			known[e.ID] = true
			entries = append(entries, e)
		}
		signedHosts = hosts
		log.Printf("signed catalog: %d verified entries, %d mirror host(s), %d tombstoned", len(signed), len(hosts), len(tombstoned))
	}
	st, err := store.Open(stateDir)
	if err != nil {
		return err
	}
	nodeKey, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		return fmt.Errorf("node identity: %w", err)
	}
	guardState := func() governor.GuardState {
		ist := idle.State()
		pst := power.State()
		g := governor.GuardState{
			IdleKnown:  ist.Known,
			IdleFor:    time.Duration(ist.Seconds) * time.Second,
			PowerKnown: pst.Known,
			OnBattery:  pst.OnBattery,
			Metered:    hardware.IsMetered(),
			Foreground: ist.Known && ist.Seconds < 1,
		}
		if !ist.Known && ist.Idle { // -assume-idle headless opt-in
			g.IdleKnown = true
			g.IdleFor = hardware.IdleThreshold
		}
		return g
	}
	xfer := transfer.New(transfer.Config{
		Entries:     entries,
		Store:       st,
		NodeKey:     nodeKey,
		TrackerURLs: trackerURLs,
		RelayURLs:   relayURLs,
		SidecarPath: sidecarPath,
		UplinkMbps:  uplinkMbit,
		P2PPort:     p2pPort,
		OnIdle:      idle.IsIdle,
		OnBattery:   power.OnBattery,
		GuardState:  guardState,
	})
	defer xfer.Close()
	if xfer.Enabled() {
		log.Printf("transfer sidecar: %s", xfer.SidecarPath())
	} else {
		log.Printf("transfer sidecar unavailable: downloads use HTTPS only")
	}
	allowHost := download.AllowHost
	if len(signedHosts) > 0 {
		allowed := map[string]bool{}
		for _, h := range signedHosts {
			allowed[strings.ToLower(h)] = true
		}
		allowHost = func(host string) bool {
			h := strings.ToLower(host)
			return download.AllowHost(h) || allowed[h]
		}
	}
	dl, err := download.New(download.Config{
		Entries:   entries,
		Store:     st,
		ModelsDir: filepath.Join(stateDir, "models"),
		AllowHost: allowHost,
		P2P:       xfer,
	})
	if err != nil {
		return err
	}
	exec, err := infer.New(infer.Config{
		StateDir:        stateDir,
		LlamaServerPath: llamaPath,
		ContextSize:     contextSize,
		GPU:             gpu,
	})
	if err != nil {
		return err
	}
	defer exec.Close()
	device := hardware.Detect(stateDir)

	token, err := randomToken()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	allowedOrigins := append([]string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"}, extraOrigins...)
	apiSrv, err := api.New(api.Config{
		Catalog:             entries,
		Store:               st,
		Downloads:           dl,
		Executor:            exec,
		Seeding:             xfer,
		Token:               token,
		AllowedHosts:        []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("localhost:%d", port)},
		AllowedOrigins:      allowedOrigins,
		Device:              device,
		Idle:                idle,
		Power:               power,
		Governor:            xfer,
		RequestsURL:         requestsURL,
		NativeApprovalToken: nativeToken,
	})
	if err != nil {
		ln.Close()
		return err
	}
	if err := writeDaemonConfig(stateDir, url, token); err != nil {
		ln.Close()
		return err
	}
	configPath := filepath.Join(stateDir, "daemon.json")
	defer os.Remove(configPath)

	httpSrv := &http.Server{
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if watchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			stop()
		}()
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	log.Printf("qm-daemon %s ready at %s (state %s)", version, url, stateDir)
	xfer.ApplyGovernorEnvelope(st.GovernorEnvelope(), st.Donation())
	err = httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
