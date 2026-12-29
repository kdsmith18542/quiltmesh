// qm-daemon is the Quiltmesh local daemon for the Phase 0 MVP.
//
// It owns the preview catalogue, verified HTTPS tile downloads, the local
// model library, the opt-in donation settings and a local llama-server
// executor. The Tauri UI talks to its loopback HTTP API using the token in
// <state-dir>/daemon.json (0600).
package main

import (
	"context"
	"crypto/ed25519"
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
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/blindtoken"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/logfile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/memory"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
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
	if err := securefile.Restrict(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(stateDir, "daemon.json")); err != nil {
		return err
	}
	return securefile.Restrict(filepath.Join(stateDir, "daemon.json"))
}

func main() {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	// A chain donor runs skippy through this binary to sandbox it.
	if len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		os.Exit(supervisor.ExecInner(os.Args[2:]))
	}
	stateDir := flag.String("state-dir", defaultStateDir(), "private state directory")
	logFile := flag.String("log-file", "", "daemon log file (default <state-dir>/logs/daemon.log; \"off\" disables)")
	addr := flag.String("addr", "127.0.0.1:8791", "loopback listen address")
	apiPipe := flag.String("api-pipe", os.Getenv("QUILTMESH_API_PIPE"), "Windows named-pipe API name (set by the AppContainer supervisor; empty uses -addr TCP)")
	llamaPath := flag.String("llama-server", "", "path to llama-server (default: QUILTMESH_LLAMA_SERVER or PATH)")
	sidecarPath := flag.String("sidecar", "", "path to qm-transfer sidecar (default: QUILTMESH_SIDECAR, beside daemon, or PATH)")
	requestsURL := flag.String("requests-url", defaultRequestsURL(), "base URL of qm-requests board (/v0) to proxy under /api/requests (empty disables)")
	tilePlanPath := flag.String("tile-plan", strings.TrimSpace(os.Getenv("QUILTMESH_TILE_PLAN")), "optional JSON compiler tile-priority plan (manifest digest -> draft/needed tiles or roles)")
	governorConfig := flag.String("governor-config", os.Getenv("QUILTMESH_GOVERNOR_CONFIG"), "0600 config for the separate qm-governor watchdog (default: <governor-state-dir>/governor.json; Shared mode fails closed to Local-only when absent)")
	signedCatalog := flag.String("signed-catalog", os.Getenv("QUILTMESH_SIGNED_CATALOG"), "directory with signed tiler-list.json and manifests/*.json to add to the catalogue")
	trustRoots := flag.String("trust-roots", os.Getenv("QUILTMESH_TRUST_ROOTS"), "JSON file pinning index keys for -signed-catalog")
	transparencyRoots := flag.String("transparency-roots", os.Getenv("QUILTMESH_TRANSPARENCY_ROOTS"), "JSON file pinning transparency-log keys; requires a proof bundle next to each signed manifest")
	operatorRoots := flag.String("operator-roots", os.Getenv("QUILTMESH_OPERATOR_ROOTS"), "JSON file pinning project/operator role-certificate roots (default: the project's built-in public keys)")
	operatorCert := flag.String("operator-cert", os.Getenv("QUILTMESH_OPERATOR_CERT"), "optional operator node role-certificate DSSE envelope (requires -operator-roots)")
	updateState := flag.String("update-state", os.Getenv("QUILTMESH_UPDATE_STATE"), "optional update verification state file (requires -update-keys)")
	updateKeys := flag.String("update-keys", os.Getenv("QUILTMESH_UPDATE_KEYS"), "optional pinned update-keys JSON file (enables /api/update)")
	auditorKeys := flag.String("auditor-keys", os.Getenv("QUILTMESH_AUDITOR_KEYS"), "optional JSON file pinning trusted auditor node ids (enables /api/denylist and lease voiding)")
	denylistState := flag.String("denylist-state", os.Getenv("QUILTMESH_DENYLIST_STATE"), "optional denylist state file (requires -auditor-keys; default <state-dir>/denylist.json)")
	activityRetention := flag.Duration("activity-retention", 30*24*time.Hour, "prune metadata-only local activity events older than this duration (0 disables)")
	sharedDonorConfig := flag.String("shared-donor-config", os.Getenv("QUILTMESH_SHARED_DONOR_CONFIG"), "optional strict JSON config to run one production Shared donor session (whole model or pipeline stage) through the shared executor")
	stageExecutor := flag.String("stage-executor", os.Getenv("QUILTMESH_STAGE_EXECUTOR"), "path to qm-stage-exec ONNX stage executor helper (default: QUILTMESH_STAGE_EXECUTOR or PATH; required when shared donor config has a stage)")
	stageOnnxRuntime := flag.String("stage-onnxruntime", os.Getenv("QUILTMESH_ONNXRUNTIME"), "optional path to ONNX Runtime shared library loaded by qm-stage-exec")
	sharedInference := flag.Bool("shared-inference", false, "in Shared mode, hold the model layers the tracker assigns (needs -tracker and -shared-relay)")
	var sharedRelays []string
	flag.Func("shared-relay", "relay URL for the assigned layers (repeatable; the later ones are used while the first does not answer)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			sharedRelays = append(sharedRelays, v)
		}
		return nil
	})
	skippyPath := flag.String("skippy", "", "path to the fork's skippy binary, for a chain donor")
	skippyRuntime := flag.String("skippy-runtime", "", "skippy native runtime bundle directory")
	skippyGPURuntime := flag.String("skippy-gpu-runtime", "", "skippy native runtime bundle directory for GPU chain stages (default: -skippy-runtime)")
	chainPortBase := flag.Int("chain-port-base", 0, "first of three loopback ports a chain donor uses")
	chainDraft := flag.Bool("chain-draft", true, "guess with a small model on a chain's first donor (default on; -chain-draft=false turns it off)")
	sharedRequestQueue := flag.Bool("shared-request-queue", os.Getenv("QUILTMESH_SHARED_REQUEST_QUEUE") == "1", "requester joins donor queue before Shared offers (for queue/rate-limited donors)")
	sharedSpotChecks := flag.Bool("shared-spot-checks", os.Getenv("QUILTMESH_SHARED_SPOT_CHECKS") != "0", "requester schedules and replays metadata-only spot checks for completed whole-model leases with top-k logprobs")
	sharedPriorityIssuers := flag.String("shared-priority-issuers", os.Getenv("QUILTMESH_PRIORITY_ISSUERS"), "optional strict JSON file pinning blind-token issuer public keys for donor queue priority proofs")
	portableIssuer := flag.String("portable-issuer", os.Getenv("QUILTMESH_PORTABLE_ISSUER"), "optional HTTPS portable receipt issuer base URL for earned receipt redemption")
	sharedCAFile := flag.String("shared-ca-cert", os.Getenv("QUILTMESH_SHARED_CA_CERT"), "optional PEM CA certificate for Shared relay TLS (tests/private relays)")
	relayConfig := flag.String("relay-config", os.Getenv("QUILTMESH_RELAY_CONFIG"), "optional strict relay operator config JSON verified against -operator-roots; Shared routes only use matching currently valid relays")
	var operatorRevocations []string
	for _, p := range strings.Split(os.Getenv("QUILTMESH_OPERATOR_REVOCATIONS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			operatorRevocations = append(operatorRevocations, p)
		}
	}
	flag.Func("operator-revocation", "signed operator revocation-list DSSE envelope (repeatable)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			operatorRevocations = append(operatorRevocations, v)
		}
		return nil
	})
	uplinkMbit := flag.Float64("uplink-mbit", 0, "upload speed in Mbit/s that the upload limit is a percentage of (0 measures it)")
	downlinkMbit := flag.Float64("downlink-mbit", 0, "download speed in Mbit/s that the download limit is a percentage of (0 measures it)")
	p2pPort := flag.Int("p2p-port", 41641, "stable UDP port for seeding (0 = random; keep one port open/mapped while sharing)")
	contextSize := flag.Int("context", 4096, "llama-server context size (max 4096; Local chats may get more where this PC allows)")
	gpu := flag.Bool("gpu", false, "strict GPU mode: full offload for every executor, failing closed if the GPU does not take the model (developers)")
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
	if closeLog := logfile.Setup("qm-daemon "+version, *stateDir, "daemon.log", *logFile); closeLog != nil {
		defer closeLog()
	}
	if *localGPUFlag != "auto" && *localGPUFlag != "off" {
		log.Fatalf("-local-gpu must be auto or off, got %q", *localGPUFlag)
	}
	if err := run(*stateDir, *addr, *apiPipe, *llamaPath, *sidecarPath, *signedCatalog, *trustRoots, *uplinkMbit, *downlinkMbit, *contextSize, *gpu, *watchStdin, extraOrigins, trackerURLs, relayURLs, *p2pPort, *assumeIdle, *requestsURL, *governorConfig, *tilePlanPath, *operatorRoots, *operatorCert, operatorRevocations, *transparencyRoots, *updateState, *updateKeys, *auditorKeys, *denylistState, *activityRetention, *sharedDonorConfig, *sharedCAFile, *relayConfig, *stageExecutor, *stageOnnxRuntime, *sharedRequestQueue, *sharedSpotChecks, *sharedPriorityIssuers, *portableIssuer, chainFlags{Skippy: *skippyPath, Runtime: *skippyRuntime, GPURuntime: *skippyGPURuntime, PortBase: *chainPortBase, Draft: *chainDraft}, autoFlags{Enabled: *sharedInference, Relays: sharedRelays}); err != nil {
		log.Fatal(err)
	}
}

// mirrorBaseFlag is the project HTTPS mirror tried first for every model
// file (by content hash) before the manifest's upstream sources.
var localGPUFlag = flag.String("local-gpu", "auto", "Local inference GPU use: auto (as many layers as fit, CPU retry on failure) or off")

var mirrorBaseFlag = flag.String("mirror", defaultMirrorBase(), "project model mirror tried first for downloads (https URL; empty disables)")

func defaultMirrorBase() string {
	if v, ok := os.LookupEnv("QUILTMESH_MIRROR"); ok {
		return strings.TrimSpace(v)
	}
	return "https://mirror.quiltmesh.com"
}

func defaultRequestsURL() string {
	if v := strings.TrimSpace(os.Getenv("QUILTMESH_REQUESTS_URL")); v != "" {
		return v
	}
	return "https://requests.quiltmesh.com"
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

// donatedRateBytesPerSec is the limit on fetching slices for Shared mode, in
// bytes a second; 0 means none. The user's own downloads never have one. At 0%
// a fetch under way is stopped within a second, and until then all but stands
// still.
func donatedRateBytesPerSec(env governor.Envelope, downlinkMbit float64) uint64 {
	if !env.SharedMode {
		return 0
	}
	net := env.Resources.Network
	return max(1, uint64(transfer.RateMbit(net.DownPct, net.DownKbpsOverride, downlinkMbit)*1e6/8))
}

type watchdogGovernorBackend struct {
	client   *watchdog.Client
	stateDir string
}

// mergedActivityReader combines daemon-side work events with watchdog-side
// governance/resource events (envelope updates, guard transitions, monitor
// kills), newest first. Watchdog fetch failure degrades to local events only.
type mergedActivityReader struct {
	local  *activity.Log
	client *watchdog.Client
}

func (m mergedActivityReader) List(limit int) []activity.Event {
	if limit <= 0 || limit > activity.DefaultMaxEvents {
		limit = 50
	}
	events := append([]activity.Event{}, m.local.List(limit)...)
	if m.client != nil {
		if remote, err := m.client.Activity(limit); err == nil {
			events = append(events, remote...)
			sort.SliceStable(events, func(i, j int) bool {
				return events[i].Time.After(events[j].Time)
			})
			if len(events) > limit {
				events = events[:limit]
			}
		}
	}
	if events == nil {
		events = []activity.Event{}
	}
	return events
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
	if err := securefile.Restrict(tmpName); err != nil {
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

// voidLease takes back the credit of a reply that failed its check.
func voidLease(ledger *reciprocity.Ledger, lease string) {
	if err := ledger.VoidLease(lease); err != nil {
		log.Printf("spot check: could not take back credit: %v", err)
	}
}

func openDenyStore(stateDir, denylistState, auditorKeys string, ledger *reciprocity.Ledger) (*audit.DenyStore, error) {
	auditorKeys = strings.TrimSpace(auditorKeys)
	denylistState = strings.TrimSpace(denylistState)
	if denylistState != "" && auditorKeys == "" {
		return nil, errors.New("-denylist-state requires -auditor-keys")
	}
	if auditorKeys == "" {
		return nil, nil
	}
	auditors, err := audit.LoadAuditorKeys(auditorKeys)
	if err != nil {
		return nil, fmt.Errorf("auditor keys: %w", err)
	}
	if denylistState == "" {
		denylistState = filepath.Join(stateDir, "denylist.json")
	}
	store, err := audit.OpenDenyStore(audit.DenyStoreConfig{
		Path:            denylistState,
		TrustedAuditors: auditors,
		OnRevoke: func(lease string) {
			if err := ledger.VoidLease(lease); err != nil {
				log.Printf("denylist: could not persist voided lease: %v", err)
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("denylist: %w", err)
	}
	// Reconcile the ledger with previously persisted denylist entries.
	for _, entry := range store.Entries() {
		if err := ledger.VoidLease(entry.Record.Lease); err != nil {
			return nil, fmt.Errorf("denylist void lease: %w", err)
		}
	}
	return store, nil
}

// applyPendingGovernorEnvelope reconciles a lower-only UI/kill-switch update
// made while the watchdog was unavailable. It can only lower/disable/leave
// Shared mode (the watchdog enforces ApplyUIUpdate); if the remote envelope
// changed such that the exact queued update is no longer lower-only, it fails
// closed by leaving Shared mode while preserving the remote lower caps.
func applyPendingGovernorEnvelope(stateDir string, client *watchdog.Client) error {
	damaged, err := securefile.SetAsideIfDamaged(pendingGovernorPath(stateDir))
	if err != nil {
		return err
	}
	if damaged {
		log.Printf("%s was damaged; kept as %s%s, leaving Shared mode", pendingGovernorFile, pendingGovernorFile, securefile.DamagedSuffix)
		leave := client.Envelope().Clone()
		leave.SharedMode = false
		leave.Resources.Network.Enabled = false
		leave = leave.Normalized()
		if _, err := client.UpdateUI(leave); err != nil {
			if errors.Is(err, governor.ErrGovernorUnavailable) {
				if werr := writePendingGovernorEnvelope(stateDir, leave); werr != nil {
					return werr
				}
			}
			return err
		}
		return nil
	}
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
		leave.Resources.Network.Enabled = false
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

func run(stateDir, addr, apiPipe, llamaPath, sidecarPath, signedCatalog, trustRoots string, uplinkMbit, downlinkMbit float64, contextSize int, gpu, watchStdin bool, extraOrigins, trackerURLs, relayURLs []string, p2pPort int, assumeIdle bool, requestsURL, governorConfig, tilePlanPath, operatorRoots, operatorCert string, operatorRevocations []string, transparencyRoots, updateState, updateKeys, auditorKeys, denylistState string, activityRetention time.Duration, sharedDonorConfig, sharedCAFile, relayConfig, stageExecutor, onnxRuntime string, sharedRequestQueue, sharedSpotChecks bool, sharedPriorityIssuers, portableIssuer string, chain chainFlags, auto autoFlags) error {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	// Take ownership of the governor's stage broker endpoint (Windows/macOS)
	// before starting any child, so the inherited channel is not passed on.
	if _, ok, err := stagebroker.FromEnv(); ok && err != nil {
		log.Printf("stage broker unavailable: stage helpers will be refused")
	}
	idle := hardware.NewIdleTracker(assumeIdle)
	power := hardware.NewPowerTracker()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	// A file damaged by a power cut must not keep the app from starting. These
	// hold local history and credit; each starts afresh and the damaged one is
	// kept beside it.
	for _, name := range []string{"activity.json", "reciprocity.json", "portable-receipts.json", filepath.Join("cache", "index.json")} {
		damaged, err := securefile.SetAsideIfDamaged(filepath.Join(stateDir, name))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if damaged {
			log.Printf("%s was damaged; kept as %s%s and started afresh", name, name, securefile.DamagedSuffix)
		}
	}
	activityLog, err := activity.Open(filepath.Join(stateDir, "activity.json"))
	if err != nil {
		return fmt.Errorf("activity log: %w", err)
	}
	if activityRetention < 0 {
		return errors.New("-activity-retention must not be negative")
	}
	if activityRetention > 0 {
		pruned, err := activityLog.PruneOlderThan(activityRetention)
		if err != nil {
			return fmt.Errorf("activity retention: %w", err)
		}
		if pruned > 0 {
			log.Printf("activity: pruned %d old metadata-only event(s)", pruned)
		}
	}
	cacheMgr, err := cache.Open(cache.Config{Root: filepath.Join(stateDir, "cache")})
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	catalog.ActivateSavedCatalogue(stateDir, catalog.PinnedKeys, version)
	entries, err := catalog.Load()
	if err != nil {
		return err
	}
	operatorRoots = strings.TrimSpace(operatorRoots)
	operatorCert = strings.TrimSpace(operatorCert)
	if operatorRoots == "" && (operatorCert != "" || len(operatorRevocations) > 0) {
		return errors.New("-operator-roots is required with -operator-cert/-operator-revocation")
	}
	var routeLabels api.RouteLabelSource
	// Without a roots file, only the project's own servers are recognized.
	operatorVerifier, err := rolecert.ProjectVerifier()
	if err != nil {
		return fmt.Errorf("built-in operator roots: %w", err)
	}
	if operatorRoots != "" {
		verifier, err := rolecert.LoadRouteVerifier(operatorRoots, operatorCert, operatorRevocations)
		if err != nil {
			return fmt.Errorf("operator route labels: %w", err)
		}
		operatorVerifier = verifier
		labeler := rolecert.NewRouteLabeler(verifier, nil)
		if operatorCert != "" && verifier.Verified(time.Now()) == nil {
			log.Printf("operator route: certificate is not valid (unknown root/expired/revoked); using ordinary donor labels")
		}
		routeLabels = labeler
	}
	relayConfig = strings.TrimSpace(relayConfig)
	if relayConfig != "" && strings.TrimSpace(operatorRoots) == "" {
		return errors.New("-operator-roots is required with -relay-config")
	}
	var relayVerifier *relayconfig.Verifier
	if relayConfig != "" {
		verifier, err := relayconfig.LoadVerifier(relayConfig, strings.TrimSpace(operatorRoots))
		if err != nil {
			return fmt.Errorf("relay config: %w", err)
		}
		if _, err := verifier.Verify(time.Now()); err != nil {
			log.Printf("relay config: no currently valid relay endpoints (Shared routes will fail closed)")
		}
		relayVerifier = verifier
	}
	updateState = strings.TrimSpace(updateState)
	updateKeys = strings.TrimSpace(updateKeys)
	if (updateState == "") != (updateKeys == "") {
		return errors.New("-update-state and -update-keys must be provided together")
	}
	var updateController api.UpdateController
	if updateState != "" {
		pinned, err := update.LoadKeysFile(updateKeys)
		if err != nil {
			return fmt.Errorf("update keys: %w", err)
		}
		mgr, err := update.OpenManager(update.ManagerConfig{Path: updateState, PinnedKeys: pinned})
		if err != nil {
			return fmt.Errorf("update state: %w", err)
		}
		updateController = mgr
	}
	var signedHosts []string
	transparencyRoots = strings.TrimSpace(transparencyRoots)
	if transparencyRoots != "" && (signedCatalog == "" || trustRoots == "") {
		return errors.New("-transparency-roots requires -signed-catalog and -trust-roots")
	}
	if signedCatalog != "" || trustRoots != "" {
		if signedCatalog == "" || trustRoots == "" {
			return errors.New("-signed-catalog and -trust-roots must be provided together")
		}
		roots, err := catalog.LoadTrustRoots(trustRoots)
		if err != nil {
			return err
		}
		var logRoots []transparency.LogRoot
		if transparencyRoots != "" {
			logRoots, err = transparency.LoadRootsFile(transparencyRoots)
			if err != nil {
				return fmt.Errorf("transparency roots: %w", err)
			}
		}
		var signed []catalog.Entry
		var hosts, tombstoned []string
		if len(logRoots) > 0 {
			signed, hosts, tombstoned, err = catalog.LoadSignedDirWithProofs(signedCatalog, roots, logRoots, time.Now())
		} else {
			signed, hosts, tombstoned, err = catalog.LoadSignedDir(signedCatalog, roots, time.Now())
		}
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
	if st.Recovered() {
		log.Printf("state.json was damaged; kept as state.json%s, models restored from the backup, sharing paused", securefile.DamagedSuffix)
	}
	defer func() {
		if err := st.Flush(); err != nil {
			log.Printf("save upload counter: %v", err)
		}
	}()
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
	if st.Recovered() && governorClient != nil {
		// The governor still has the sharing settings.
		if err := st.MirrorGovernorEnvelope(initialEnv, true); err != nil {
			return err
		}
	}
	_ = cacheMgr.SetLimits(initialEnv.Resources.Disk.MaxBytes, initialEnv.Resources.Disk.MaxFreePct)
	_, _ = cacheMgr.Enforce()
	nodeKey, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		return fmt.Errorf("node identity: %w", err)
	}
	localNodeID := identity.NodeID(nodeKey.Public().(ed25519.PublicKey))
	ledger, err := reciprocity.OpenLedger(
		filepath.Join(stateDir, "reciprocity.json"),
		localNodeID,
		reciprocity.DefaultConfig(),
	)
	if err != nil {
		return fmt.Errorf("reciprocity ledger: %w", err)
	}
	var denyStore *audit.DenyStore
	denyStore, err = openDenyStore(stateDir, denylistState, auditorKeys, ledger)
	if err != nil {
		return err
	}
	sharedClient, err := sharedHTTPClient(sharedCAFile)
	if err != nil {
		return fmt.Errorf("shared CA certificate: %w", err)
	}
	portableWallet, err := reciprocity.OpenReceiptWallet(reciprocity.ReceiptWalletConfig{
		DeviceID: localNodeID, StatePath: filepath.Join(stateDir, "portable-receipts.json"),
	})
	if err != nil {
		return fmt.Errorf("portable receipt wallet: %w", err)
	}
	var portableClient *reciprocity.PortableRedeemClient
	if strings.TrimSpace(portableIssuer) != "" {
		portableClient, err = reciprocity.NewPortableRedeemClient(reciprocity.PortableRedeemClientConfig{
			URL: strings.TrimSpace(portableIssuer), HTTP: sharedClient,
		})
		if err != nil {
			return fmt.Errorf("portable issuer: %w", err)
		}
	}
	portableSvc := newPortableReceipts(portableWallet, nodeKey, portableClient)
	deniedDonor := func(donorID string) bool {
		return denyStore != nil && denyStore.IsDenied(donorID)
	}
	sharedService := &sharedrequester.Service{
		Ledger: ledger, Denied: deniedDonor, HTTP: sharedClient,
		TrackerURLs: append([]string(nil), trackerURLs...), Activity: activityLog,
		OperatorTrust: operatorVerifier,
	}
	if sharedRequestQueue {
		sharedService.Queue = &sharednode.QueueRequest{}
	}
	if relayVerifier != nil {
		sharedService.RelayAllowed = relayVerifier.AllowsURL
	}
	var spotRuntime *audit.SpotRuntime
	var stageSpotRuntime *audit.StageSpotRuntime
	var embedSpotRuntime *audit.EmbedSpotRuntime
	if sharedSpotChecks {
		spotRuntime, err = audit.NewSpotRuntime(audit.SpotRuntimeConfig{
			Replay: sharedService.ReplaySpot,
			OnResult: func(res audit.SpotResult) {
				if res.Outcome == "failed" {
					voidLease(ledger, res.Lease)
				}
				if activityLog != nil {
					_ = activityLog.Add(activity.Event{
						Kind: "spot_check", Outcome: res.Outcome, Reason: res.Reason,
						Manifest: res.Manifest, Lease: res.Lease, Steps: res.Steps,
						DurationMs: res.DurationMs,
					})
				}
			},
		})
		if err != nil {
			return fmt.Errorf("shared spot checks: %w", err)
		}
		defer spotRuntime.Close()
		sharedService.Spot = spotRuntime
		stageSpotRuntime, err = audit.NewStageSpotRuntime(audit.StageSpotRuntimeConfig{
			Replay: sharedService.ReplayStageSpot,
			OnResult: func(res audit.StageSpotResult) {
				if res.Outcome == "failed" {
					voidLease(ledger, res.Lease)
				}
				if activityLog != nil {
					_ = activityLog.Add(activity.Event{
						Kind: "stage_spot_check", Outcome: res.Outcome, Reason: res.Reason,
						Manifest: res.Manifest, Lease: res.Lease, Steps: res.CheckedTensors,
						DurationMs: res.DurationMs,
					})
				}
			},
		})
		if err != nil {
			return fmt.Errorf("shared stage spot checks: %w", err)
		}
		defer stageSpotRuntime.Close()
		sharedService.StageSpot = stageSpotRuntime
		embedSpotRuntime, err = audit.NewEmbedSpotRuntime(audit.EmbedSpotRuntimeConfig{
			Replay: sharedService.ReplayEmbedSpot,
			OnResult: func(res audit.EmbedSpotResult) {
				if res.Outcome == "failed" {
					voidLease(ledger, res.Lease)
				}
				if activityLog != nil {
					// Metadata only: never the input or vector.
					_ = activityLog.Add(activity.Event{
						Kind: "embed_spot_check", Outcome: res.Outcome, Reason: res.Reason,
						Manifest: res.Manifest, Lease: res.Lease,
						DurationMs: res.DurationMs,
					})
				}
			},
		})
		if err != nil {
			return fmt.Errorf("shared embed spot checks: %w", err)
		}
		defer embedSpotRuntime.Close()
		sharedService.EmbedSpot = embedSpotRuntime
	}
	var tilePlans *plan.File
	if strings.TrimSpace(tilePlanPath) != "" {
		tilePlans, err = plan.LoadFile(tilePlanPath)
		if err != nil {
			return fmt.Errorf("tile plan: %w", err)
		}
	}
	meteredDetection := hardware.DetectMetered
	if governorClient != nil {
		// The governor runs outside the daemon's sandbox, where Windows
		// connection metering can be read reliably.
		meteredDetection = governorClient.HostMetered
	}
	guardState := func() governor.GuardState {
		ist := idle.State()
		pst := power.State()
		metered := meteredDetection()
		g := governor.GuardState{
			IdleKnown:    ist.Known,
			IdleFor:      time.Duration(ist.Seconds) * time.Second,
			PowerKnown:   pst.Known,
			OnBattery:    pst.OnBattery,
			MeteredKnown: metered.Known(),
			Metered:      metered == hardware.MeteredYes,
			Foreground:   ist.Known && ist.Seconds < 1,
			Paused:       st.Donation().Paused,
		}
		if !ist.Known && ist.Idle { // -assume-idle headless opt-in
			g.IdleKnown = true
			g.IdleFor = hardware.IdleThreshold
		}
		return g
	}
	link := newLinkMeter(*mirrorBaseFlag, stateDir, uplinkMbit, downlinkMbit)
	xfer, err := transfer.New(transfer.Config{
		Entries:       entries,
		Store:         st,
		NodeKey:       nodeKey,
		TrackerURLs:   trackerURLs,
		RelayURLs:     relayURLs,
		SidecarPath:   sidecarPath,
		UplinkMbps:    link.uplink,
		P2PPort:       p2pPort,
		OnIdle:        idle.IsIdle,
		OnBattery:     power.OnBattery,
		GuardState:    guardState,
		Governor:      govController,
		Reciprocity:   ledger,
		PlanFor:       tilePlans.SpecFor,
		Activity:      activityLog,
		Cache:         cacheMgr,
		OperatorTrust: operatorVerifier,
	})
	if err != nil {
		return err
	}
	defer xfer.Close()
	link.OnChange(xfer.RefreshRate)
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
	tokenizerHTTP := *sharedClient
	tokenizerHTTP.Timeout = 2 * time.Minute
	sharedTokenizer, err := tokenizer.NewService(tokenizer.Config{
		CacheDir:   filepath.Join(stateDir, "tokenizer-cache"),
		HTTP:       &tokenizerHTTP,
		AllowHost:  allowHost,
		MirrorBase: *mirrorBaseFlag,
	})
	if err != nil {
		return fmt.Errorf("shared tokenizer: %w", err)
	}
	dl, err := download.New(download.Config{
		Entries:    entries,
		Store:      st,
		ModelsDir:  filepath.Join(stateDir, "models"),
		AllowHost:  allowHost,
		P2P:        xfer,
		Activity:   activityLog,
		RateLimit:  func() uint64 { return donatedRateBytesPerSec(govController.Envelope(), link.downlink()) },
		MirrorBase: *mirrorBaseFlag,
	})
	if err != nil {
		return err
	}
	donorCache := newDonorSliceCachePopulator(entries, st, cacheMgr, govController, activityLog)
	device := hardware.Detect(stateDir)
	log.Printf("device: %s/%s, %d CPU cores, %.1f GiB RAM, GPU %q, %.1f GiB VRAM",
		device.OS, device.Arch, device.CPUCores, float64(device.RAMTotalBytes)/(1<<30), device.GPU, device.VRAMGb)
	exec, err := infer.New(infer.Config{
		StateDir:              stateDir,
		LlamaServerPath:       llamaPath,
		ContextSize:           contextSize,
		GPU:                   gpu,
		GPUAuto:               *localGPUFlag == "auto",
		NoGPU:                 hardware.NoGPU(),
		CardBytes:             uint64(device.VRAMGb * (1 << 30)),
		LocalCgroupProcs:      os.Getenv("QUILTMESH_LOCAL_CGROUP_PROCS"),
		LocalExecutorEndpoint: os.Getenv("QUILTMESH_LOCAL_EXECUTOR_ENDPOINT"),
		Activity:              activityLog,
		Governor:              govController,
		SharedGuards:          guardState,
		OnSharedComplete:      donorCache.onSharedComplete,
	})
	if err != nil {
		return err
	}
	defer exec.Close()
	var priorityVerifier sharednode.PriorityVerifier
	if strings.TrimSpace(sharedPriorityIssuers) != "" {
		priorityKeys, kerr := blindtoken.LoadKeySetFile(sharedPriorityIssuers)
		if kerr != nil {
			return fmt.Errorf("shared priority issuers: %w", kerr)
		}
		tokenVerifier, verr := blindtoken.NewVerifier(blindtoken.VerifierConfig{Keys: priorityKeys})
		if verr != nil {
			return fmt.Errorf("shared priority verifier: %w", verr)
		}
		priorityVerifier = tokenVerifier.VerifyProof
	}
	var sharedDonor *sharedDonorPlan
	if strings.TrimSpace(sharedDonorConfig) != "" {
		stageCfg := stageexec.Config{ExecutorPath: stageExecutor, OnnxRuntimePath: onnxRuntime}
		if tracker, ok := govController.(stageexec.ProcessTracker); ok {
			stageCfg.Tracker = tracker
		}
		sharedDonor, err = loadSharedDonorConfig(sharedDonorConfig, entries, st, stageCfg, priorityVerifier)
		if err != nil {
			return fmt.Errorf("shared donor config: %w", err)
		}
		if sharedDonor.Mode == "chain" {
			if err := sharedDonor.setupChain(chain, stateDir, govController); err != nil {
				return fmt.Errorf("shared donor config: %w", err)
			}
		} else if sharedDonor.Stage == "" && !initialEnv.Operator {
			sharedDonor.Close()
			return fmt.Errorf("shared donor config: %w", errWholeModelDonor)
		}
		if sharedDonor.Chain != nil {
			sharedDonor.Chain.deps = sliceDeps{
				fetch:      dl.FetchSliceTiles,
				tensors:    skippy.ResidentTensors,
				verify:     download.VerifySliceTiles,
				disk:       hardware.DiskUsage,
				localModel: func(id string) (string, bool) { return usableLocalModel(st, id) },
			}
		}
		sharedDonor.Cache = donorCache
		defer sharedDonor.Close()
	}
	var autoD *autoDonor
	if auto.wanted(sharedDonorConfig) {
		donor, err := newAutoDonor(auto, chain, autoWiring{
			stateDir: stateDir, entries: entries, store: st, dl: dl, cache: donorCache, exec: exec,
			gov: govController, guards: guardState, key: nodeKey, ledger: ledger, portable: portableSvc,
			http: sharedClient, trackers: trackerURLs, operator: operatorVerifier,
		})
		if err != nil {
			log.Printf("shared inference off: %v", err)
		} else {
			autoD = donor
		}
	}
	helpStatus := func() api.HelpStatus {
		if autoD == nil {
			return api.HelpStatus{State: "off"}
		}
		st := autoD.Status()
		if st.State == "" {
			st.State = "off"
		}
		return st
	}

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
		Catalog:          entries,
		Store:            st,
		Downloads:        dl,
		Executor:         exec,
		Seeding:          xfer,
		Memory:           memory.Open(stateDir),
		Token:            token,
		AllowedHosts:     apiLn.allowedHosts,
		AllowedOrigins:   allowedOrigins,
		Device:           device,
		Idle:             idle,
		Power:            power,
		Governor:         xfer,
		GovernorBackend:  govBackend,
		Sandbox:          sandboxReport,
		RequestsURL:      requestsURL,
		Activity:         mergedActivityReader{local: activityLog, client: governorClient},
		SystemSample:     func() hardware.SystemSample { return hardware.SampleSystem(stateDir) },
		DownloadMeter:    xfer,
		LinkSpeed:        link,
		Cache:            cacheMgr,
		RouteLabels:      routeLabels,
		Reciprocity:      ledger,
		Receipts:         ledger,
		PortableReceipts: portableSvc,
		Denylist:         denyStore,
		SharedRequester:  sharedService,
		SharedTokenizer:  sharedTokenizer,
		SharedInference:  auto.Enabled,
		SharedTrackers:   append([]string(nil), trackerURLs...),
		SharedHTTP:       sharedClient,
		Help:             helpStatus,
		SpotChecks:       spotRuntime,
		StageSpotChecks:  stageSpotRuntime,
		EmbedSpotChecks:  embedSpotRuntime,
		Updates:          updateController,
		RefreshCatalog: func(ctx context.Context) (catalog.RefreshResult, error) {
			return catalog.RefreshCatalogue(ctx, catalog.RefreshConfig{
				URL:        catalog.DefaultCatalogueURL,
				Path:       catalog.CataloguePath(stateDir),
				Keys:       catalog.PinnedKeys,
				AppVersion: version,
			})
		},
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

	requests, endRequests := context.WithCancel(context.Background())
	defer endRequests()
	httpSrv := &http.Server{
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return requests },
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Resume draft-first downloads interrupted by a restart (Phase 1
	// progressive acquisition: no user action needed).
	apiSrv.ResumeProgressive()
	if sharedDonor != nil {
		startSharedDonor(ctx, sharedDonor, exec, govController, guardState, nodeKey, ledger, portableSvc, sharedClient, trackerURLs, operatorVerifier)
	}
	// Maintainer nodes keep the speeds they are given.
	if !initialEnv.Operator {
		go link.keepMeasured(ctx, linkTick, func() bool { return mayMeasureLink(govController, guardState(), dl) })
	}
	if autoD != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			autoD.run(ctx)
		}()
		defer func() { stop(); <-done }()
	}
	if watchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			stop()
		}()
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Donors of a reply that is under way, or that only filler follows,
		// must hear that this daemon is leaving.
		endRequests()
		tails := make(chan struct{})
		go func() {
			defer close(tails)
			sharedService.EndTails(shutdownCtx)
		}()
		_ = httpSrv.Shutdown(shutdownCtx)
		<-tails
	}()
	if apiLn.pipe != "" {
		log.Printf("qm-daemon %s ready on named pipe %s (state %s)", version, apiLn.pipe, stateDir)
	} else {
		log.Printf("qm-daemon %s ready at %s (state %s)", version, url, stateDir)
	}
	initialSettings := store.DonationFromEnvelope(initialEnv, st.Donation().Paused)
	xfer.ApplyGovernorEnvelope(initialEnv, initialSettings)
	err = httpSrv.Serve(ln)
	stop()
	<-closed // Serve returns as soon as the shutdown begins
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
