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
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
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
	Pipe      string    `json:"pipe,omitempty"`
	Token     string    `json:"token"`
	PID       int       `json:"pid"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

func writeDaemonConfig(stateDir, url, pipe, token string) error {
	cfg := daemonConfig{
		URL:       url,
		Pipe:      pipe,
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
	apiPipe := flag.String("api-pipe", os.Getenv("QUILTMESH_API_PIPE"), "Windows named-pipe API name (set by the AppContainer supervisor; empty uses -addr TCP)")
	llamaPath := flag.String("llama-server", "", "path to llama-server (default: QUILTMESH_LLAMA_SERVER or PATH)")
	sidecarPath := flag.String("sidecar", "", "path to qm-transfer sidecar (default: QUILTMESH_SIDECAR, beside daemon, or PATH)")
	requestsURL := flag.String("requests-url", defaultRequestsURL(), "base URL of qm-requests board (/v0) to proxy under /api/requests (empty disables)")
	governorConfig := flag.String("governor-config", os.Getenv("QUILTMESH_GOVERNOR_CONFIG"), "0600 config for the separate qm-governor watchdog (default: <governor-state-dir>/governor.json; Shared mode fails closed to Local-only when absent)")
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
	if err := run(*stateDir, *addr, *apiPipe, *llamaPath, *sidecarPath, *signedCatalog, *trustRoots, *uplinkMbit, *contextSize, *gpu, *watchStdin, extraOrigins, trackerURLs, relayURLs, *p2pPort, *assumeIdle, *requestsURL, *governorConfig); err != nil {
		log.Fatal(err)
	}
}

func defaultRequestsURL() string {
	if v := strings.TrimSpace(os.Getenv("QUILTMESH_REQUESTS_URL")); v != "" {
		return v
	}
	return "http://127.0.0.1:8788"
}

type localOnlyGovernorBackend struct {
	gov *governor.Governor
}

func newLocalOnlyGovernorBackend() (*localOnlyGovernorBackend, error) {
	gov, err := governor.New(governor.DefaultEnvelope(), time.Now())
	if err != nil {
		return nil, err
	}
	return &localOnlyGovernorBackend{gov: gov}, nil
}

func (b *localOnlyGovernorBackend) Envelope() (governor.Envelope, error) {
	return b.gov.Envelope(), nil
}

func (b *localOnlyGovernorBackend) UpdateUI(next governor.Envelope) (governor.Envelope, error) {
	return b.gov.ApplyUIUpdate(next, time.Now())
}

func (b *localOnlyGovernorBackend) UpdateNative(governor.Envelope, string) (governor.Envelope, error) {
	return governor.Envelope{}, fmt.Errorf("%w: Shared mode unavailable without the governor watchdog", governor.ErrGovernorUnavailable)
}

type watchdogGovernorBackend struct {
	client   *watchdog.Client
	stateDir string
}

func (b watchdogGovernorBackend) Envelope() (governor.Envelope, error) {
	env, err := b.client.FetchEnvelope()
	if err == nil {
		return env, nil
	}
	if errors.Is(err, governor.ErrGovernorUnavailable) {
		// Serve the last known mirror so Local inference and the lower-only
		// kill switch remain usable while the watchdog is down. Donor work is
		// already fail-closed (no lease can be renewed).
		return b.client.Envelope(), nil
	}
	return governor.Envelope{}, err
}

const pendingGovernorFile = "pending-governor-envelope.json"

func pendingGovernorPath(stateDir string) string {
	return filepath.Join(stateDir, pendingGovernorFile)
}

func writePendingGovernorEnvelope(stateDir string, env governor.Envelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	env = env.Normalized()
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(stateDir, ".pending-governor-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, pendingGovernorPath(stateDir)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Chmod(pendingGovernorPath(stateDir), 0o600)
}

func readPendingGovernorEnvelope(stateDir string) (governor.Envelope, bool, error) {
	path := pendingGovernorPath(stateDir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return governor.Envelope{}, false, nil
	}
	if err != nil {
		return governor.Envelope{}, false, err
	}
	if !info.Mode().IsRegular() {
		return governor.Envelope{}, false, fmt.Errorf("pending governor envelope %s is not a regular file", path)
	}
	if !securefile.Private(path, info) {
		return governor.Envelope{}, false, fmt.Errorf("pending governor envelope %s is group/world accessible (want 0600)", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return governor.Envelope{}, false, err
	}
	env, err := watchdog.DecodeEnvelopeStrict(raw)
	if err != nil {
		return governor.Envelope{}, false, fmt.Errorf("pending governor envelope %s: %w", path, err)
	}
	return env, true, nil
}

func removePendingGovernorEnvelope(stateDir string) error {
	err := os.Remove(pendingGovernorPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// applyPendingGovernorEnvelope reconciles a lower-only UI/kill-switch update
// made while the watchdog was unavailable. It can only lower/disable/leave
// Shared mode (the watchdog enforces ApplyUIUpdate); if the remote envelope
// changed such that the exact queued update is no longer lower-only, it fails
// closed by leaving Shared mode while preserving the remote lower caps.
func applyPendingGovernorEnvelope(stateDir string, client *watchdog.Client) error {
	env, exists, err := readPendingGovernorEnvelope(stateDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	_, updateErr := client.UpdateUI(env)
	if updateErr == nil {
		return removePendingGovernorEnvelope(stateDir)
	}
	if errors.Is(updateErr, governor.ErrGovernorUnavailable) {
		return updateErr
	}
	if errors.Is(updateErr, governor.ErrNativeApprovalRequired) {
		leave := client.Envelope().Clone()
		leave.SharedMode = false
		leave = leave.Normalized()
		if _, err := client.UpdateUI(leave); err != nil {
			return err
		}
		return removePendingGovernorEnvelope(stateDir)
	}
	return updateErr
}

func (b watchdogGovernorBackend) UpdateUI(next governor.Envelope) (governor.Envelope, error) {
	updated, err := b.client.UpdateUI(next)
	if err == nil {
		return updated, nil
	}
	if !errors.Is(err, governor.ErrGovernorUnavailable) {
		return governor.Envelope{}, err
	}
	// Offline lower-only kill switch: apply against the last known mirror,
	// persist the pending update 0600, and sync the transfer mirror now so
	// leaving Shared mode stops seeds/sidecar immediately.
	out, uiErr := governor.ApplyUIUpdate(b.client.Envelope(), next)
	if uiErr != nil {
		return governor.Envelope{}, uiErr
	}
	if err := writePendingGovernorEnvelope(b.stateDir, out); err != nil {
		return governor.Envelope{}, fmt.Errorf("persist pending governor update: %w", err)
	}
	if err := b.client.SyncEnvelope(out, time.Now()); err != nil {
		return governor.Envelope{}, err
	}
	log.Printf("governor watchdog unavailable; applied lower-only update locally (pending reconciliation)")
	return out, nil
}

func (b watchdogGovernorBackend) UpdateNative(next governor.Envelope, approvalHeader string) (governor.Envelope, error) {
	return b.client.UpdateNative(next, approvalHeader)
}

func run(stateDir, addr, apiPipe, llamaPath, sidecarPath, signedCatalog, trustRoots string, uplinkMbit float64, contextSize int, gpu, watchStdin bool, extraOrigins, trackerURLs, relayURLs []string, p2pPort int, assumeIdle bool, requestsURL, governorConfig string) error {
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
	govConfigPath := strings.TrimSpace(governorConfig)
	govConfigExplicit := govConfigPath != ""
	if !govConfigExplicit {
		govConfigPath = watchdog.DefaultConfigPath()
	}
	var govBackend api.GovernorBackend
	var govController governor.Controller
	var governorClient *watchdog.Client
	if cfg, readErr := watchdog.ReadConfigFile(govConfigPath); readErr == nil {
		client, clientErr := watchdog.NewClient(watchdog.ClientConfig{
			URL:   cfg.URL,
			Pipe:  cfg.Pipe,
			Token: cfg.Token,
		})
		if clientErr != nil {
			if govConfigExplicit {
				return fmt.Errorf("governor watchdog %s: %w", govConfigPath, clientErr)
			}
			log.Printf("governor watchdog unavailable (%v); running Local inference only", clientErr)
		} else if pendingErr := applyPendingGovernorEnvelope(stateDir, client); pendingErr != nil {
			client.Close()
			if errors.Is(pendingErr, governor.ErrGovernorUnavailable) {
				log.Printf("governor watchdog unavailable during pending reconciliation (%v); running Local inference only", pendingErr)
			} else {
				return fmt.Errorf("pending governor update: %w", pendingErr)
			}
		} else {
			governorClient = client
			defer governorClient.Close()
			govBackend = watchdogGovernorBackend{client: client, stateDir: stateDir}
			govController = client
			log.Printf("governor watchdog connected")
		}
	} else if govConfigExplicit {
		return fmt.Errorf("governor watchdog config %s: %w", govConfigPath, readErr)
	} else if !errors.Is(readErr, os.ErrNotExist) {
		log.Printf("governor watchdog unavailable (%v); running Local inference only", readErr)
	} else {
		log.Printf("governor watchdog not running (no %s); running Local inference only", govConfigPath)
	}
	if governorClient == nil {
		local, localErr := newLocalOnlyGovernorBackend()
		if localErr != nil {
			return localErr
		}
		govBackend = local
		govController = local.gov
	}
	initialEnv := govController.Envelope()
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
		Governor:    govController,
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
		StateDir:              stateDir,
		LlamaServerPath:       llamaPath,
		ContextSize:           contextSize,
		GPU:                   gpu,
		LocalCgroupProcs:      os.Getenv("QUILTMESH_LOCAL_CGROUP_PROCS"),
		LocalExecutorEndpoint: os.Getenv("QUILTMESH_LOCAL_EXECUTOR_ENDPOINT"),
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
	apiLn, err := listenDaemonAPI(addr, apiPipe)
	if err != nil {
		return err
	}
	ln := apiLn.ln
	url := apiLn.url
	allowedOrigins := append([]string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"}, extraOrigins...)
	var sandboxReport json.RawMessage
	if raw := strings.TrimSpace(os.Getenv("QUILTMESH_SANDBOX_REPORT")); raw != "" {
		if json.Valid([]byte(raw)) {
			sandboxReport = json.RawMessage(raw)
		} else {
			log.Printf("privacy: ignoring invalid QUILTMESH_SANDBOX_REPORT")
		}
	}
	apiSrv, err := api.New(api.Config{
		Catalog:         entries,
		Store:           st,
		Downloads:       dl,
		Executor:        exec,
		Seeding:         xfer,
		Token:           token,
		AllowedHosts:    apiLn.allowedHosts,
		AllowedOrigins:  allowedOrigins,
		Device:          device,
		Idle:            idle,
		Power:           power,
		Governor:        xfer,
		GovernorBackend: govBackend,
		Sandbox:         sandboxReport,
		RequestsURL:     requestsURL,
	})
	if err != nil {
		ln.Close()
		return err
	}
	if err := writeDaemonConfig(stateDir, url, apiLn.pipe, token); err != nil {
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
	if apiLn.pipe != "" {
		log.Printf("qm-daemon %s ready on named pipe %s (state %s)", version, apiLn.pipe, stateDir)
	} else {
		log.Printf("qm-daemon %s ready at %s (state %s)", version, url, stateDir)
	}
	initialSettings := store.DonationFromEnvelope(initialEnv, st.Donation().Paused)
	xfer.ApplyGovernorEnvelope(initialEnv, initialSettings)
	err = httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
