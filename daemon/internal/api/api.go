// Package api implements the local daemon HTTP API used by the Tauri UI.
// It follows the S6/SPEC §7.1 checks: exact loopback Host allowlist,
// exact Origin allowlist with CORS only for the app's own origins, and a
// per-session bearer token in a 0600 file. It never logs prompts.
package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/linkspeed"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/memory"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

const Version = "0.1.0"

type Downloader interface {
	Start(id string) (download.Job, error)
	Pause(id string) (download.Job, error)
	Cancel(id string) error
	RemoveLocal(id string) error
	HasFiles(id string) bool
	Job(id string) (download.Job, bool)
	Jobs() []download.Job
}

type Executor interface {
	Chat(ctx context.Context, modelID, modelPath string, messages []infer.Message, sampling *catalog.Sampling, notices infer.Notices, onDelta func(string) error) error
	Embed(ctx context.Context, req infer.EmbedRequest) (*infer.EmbedResult, error)
}

type SettingsHook interface {
	ApplySettings(settings store.DonationSettings)
}

// SeedStatusReporter is implemented by services that can report what is
// really being seeded (not just the settings), for the Share & donate screen.
type SeedStatusReporter interface {
	SeedStatus() transfer.SeedStatus
}

// EnvelopeHook is implemented by services that can apply the persisted
// authoritative governor envelope together with its legacy settings view.
type EnvelopeHook interface {
	ApplyGovernorEnvelope(env governor.Envelope, settings store.DonationSettings)
}

// GovernorReporter exposes metadata-only governor status for /api/status.
type GovernorReporter interface {
	GovernorSnapshot(now time.Time) governor.GovernorSnapshot
}

// DownloadReporter exposes session bytes fetched from peers for the live
// network meter (metadata only).
type DownloadReporter interface {
	DownloadBytes() uint64
}

// ActivityReader exposes the metadata-only local activity log. Events carry
// fixed identifiers, counts, durations and cap/error codes only.
type ActivityReader interface {
	List(limit int) []activity.Event
}

// GovernorBackend is the authoritative envelope store used by the API. In
// production this is the separate governor watchdog client; when nil, the
// embedded daemon store path remains for tests/legacy servers.
type GovernorBackend interface {
	Envelope() (governor.Envelope, error)
	UpdateUI(next governor.Envelope) (governor.Envelope, error)
	UpdateNative(next governor.Envelope, approvalHeader string) (governor.Envelope, error)
}

// RouteLabelSource derives daemon trust labels for an actual route rather
// than accepting UI or remote-index label text.
type RouteLabelSource interface {
	Labels(local, manifestSigned, attestationVerified bool, spotCheck string) (rolecert.Labels, error)
}

// ReciprocityReporter exposes metadata-only peer reciprocity ledger stats.
type ReciprocityReporter interface {
	Peers(now time.Time) []reciprocity.PeerStats
}

// ReceiptCollector accepts dual-signed metadata-only receipts into the local
// reciprocity ledger. Receipts for voided leases or other local nodes fail
// closed in the ledger.
type ReceiptCollector interface {
	Apply(sr reciprocity.SignedReceipt, now time.Time) (reciprocity.ApplyResult, error)
}

// DenylistController exposes verified auditor denylist entries and accepts
// newly signed records; the underlying store verifies pinned auditor
// signatures, persists strict 0600 state and invokes lease-voiding hooks.
type DenylistController interface {
	Entries() []audit.Entry
	Add(raw []byte) (audit.Entry, error)
	AddBundle(raw []byte) ([]audit.Entry, error)
}

// PortableCollectionStatus is the metadata-only view of earned portable
// receipts and optional issuer redemption state.
type PortableCollectionStatus struct {
	ReceiptCount     int                        `json:"receiptCount"`
	MaxReceipts      int                        `json:"maxReceipts"`
	ReceiptIDs       []string                   `json:"receiptIds"`
	UnitsByKind      map[string]uint64          `json:"unitsByKind"`
	TotalSignedBytes int                        `json:"totalSignedBytes"`
	Persistent       bool                       `json:"persistent"`
	IssuerConfigured bool                       `json:"issuerConfigured"`
	LastRedemption   *PortableRedemptionSummary `json:"lastRedemption,omitempty"`
}

// PortableRedemptionSummary reports metadata-only counts/flags from the last
// successful portable receipt redemption, never receipt bundles or content.
type PortableRedemptionSummary struct {
	ReceiptCount     int               `json:"receiptCount"`
	UnitsByKind      map[string]uint64 `json:"unitsByKind"`
	Weighted         float64           `json:"weighted"`
	Credited         float64           `json:"credited"`
	CapReached       bool              `json:"capReached"`
	RequesterLimited bool              `json:"requesterLimited,omitempty"`
}

// PortableRedeemOutcome reports one wallet redemption attempt's metadata.
type PortableRedeemOutcome struct {
	RedeemedCount int                             `json:"redeemedCount"`
	Remaining     int                             `json:"remaining"`
	Result        reciprocity.ReceiptRedeemResult `json:"result"`
}

// PortableReceiptController exposes the local earned-receipt wallet and
// optional configured issuer redemption. It never returns raw signatures or
// prompt/content data.
type PortableReceiptController interface {
	PortableStatus() PortableCollectionStatus
	RedeemPortable(ctx context.Context) (PortableRedeemOutcome, error)
}

// SpotCheckReporter exposes metadata-only runtime spot-check counts/results
// (never prompts, token values or logprobs).
type SpotCheckReporter interface {
	Stats() audit.SpotStats
	Results(limit int) []audit.SpotResult
}

// StageSpotCheckReporter exposes metadata-only pipeline stage hidden-state
// spot-check counts/results (never inputs, outputs or tensors).
type StageSpotCheckReporter interface {
	Stats() audit.StageSpotStats
	Results(limit int) []audit.StageSpotResult
}

// EmbedSpotCheckReporter exposes metadata-only alternate-donor re-embed
// spot-check outcomes (cosine, never vectors).
type EmbedSpotCheckReporter interface {
	Stats() audit.EmbedSpotStats
	Results(limit int) []audit.EmbedSpotResult
}

// SharedRequester executes a relay-only Shared-mode request through explicit
// route hints or configured tracker discovery and applies the verified
// receipt to the local ledger.
type SharedRequester interface {
	RequestShared(ctx context.Context, req sharedrequester.Request) (*sharedrequester.Response, error)
	RequestPipelineShared(ctx context.Context, req sharedrequester.PipelineRequest) (*sharedrequester.PipelineResponse, error)
	RequestEmbedShared(ctx context.Context, req sharedrequester.EmbedRequest) (*sharedrequester.EmbedResponse, error)
	RequestPlannedChain(ctx context.Context, req sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error)
}

// SharedTokenizer tokenizes prompts (including signed-manifest chat-template
// application) and detokenizes replies locally; content stays in memory.
type SharedTokenizer interface {
	Encode(ctx context.Context, m manifest.Manifest, text string) ([]uint64, error)
	EncodeChat(ctx context.Context, m manifest.Manifest, messages []tokenizer.ChatMessage, opts tokenizer.ChatOptions) ([]uint64, error)
	DecodeReply(ctx context.Context, m manifest.Manifest, prompt, output []uint64) (tokenizer.Reply, error)
}

// UpdateController exposes threshold-signed update observation/installation
// state without executing installers or touching the governor envelope.
type UpdateController interface {
	Observe(env *provenance.Envelope) (update.Decision, error)
	MarkInstalled(env *provenance.Envelope) (update.Decision, error)
	Statuses() []update.ChannelStateInfo
	Status(channel string) update.ChannelStatus
}

type Config struct {
	Catalog         []catalog.Entry
	Store           *store.Store
	Downloads       Downloader
	Executor        Executor
	Seeding         SettingsHook
	Token           string
	AllowedHosts    []string
	AllowedOrigins  []string
	Device          hardware.Profile
	ValidateModel   func(path string) error // defaults to gguf.ValidateFile
	Idle            *hardware.IdleTracker   // optional; enables PUT /api/idle
	Power           *hardware.PowerTracker  // optional; enables PUT /api/power
	Governor        GovernorReporter        // optional; adds metadata-only governor snapshot to status
	GovernorBackend GovernorBackend         // authoritative envelope backend (watchdog); nil uses store
	// Sandbox is the metadata-only OS supervisor report injected by the
	// governor launcher (QUILTMESH_SANDBOX_REPORT); exposed in /api/status.
	Sandbox json.RawMessage
	// NativeApprovalToken gates PUT /api/governor/native (raise/enable
	// actions). It must be held by the native governor/dialog shell, not the
	// webview; empty disables the native endpoint (404).
	NativeApprovalToken string
	// RequestsURL is the base URL of a metadata-only qm-requests service
	// (/v0/requests...). The daemon proxies public request/vote/report routes
	// under /api/requests; admin routes are never proxied and the local API
	// bearer token is never forwarded upstream.
	RequestsURL string
	// Activity exposes the metadata-only local activity log at /api/activity
	// and as the latest entries in /api/status.
	Activity ActivityReader
	// SystemSample optionally refreshes live RAM/disk figures for /api/status
	// instead of the startup device snapshot.
	SystemSample func() hardware.SystemSample
	// DownloadMeter optionally reports session peer-fetch bytes for the live
	// network meter in /api/status.
	DownloadMeter DownloadReporter
	// LinkSpeed optionally measures the connection.
	LinkSpeed LinkSpeedMeter
	// Cache is the optional donor-managed cache manager (quota/eviction
	// primitives) exposed at /api/cache and as metadata-only cache stats.
	Cache *cache.Manager
	// RouteLabels derives operator/readability/verification labels from the
	// verified route configuration; nil yields honest preview/ordinary labels.
	RouteLabels RouteLabelSource
	// Reciprocity is the local metadata-only pairwise ledger reporter.
	Reciprocity ReciprocityReporter
	// Receipts optionally accepts dual-signed receipts into the local ledger.
	Receipts ReceiptCollector
	// PortableReceipts exposes collected donor receipts and issuer redemption.
	PortableReceipts PortableReceiptController
	// Denylist is the optional pinned-auditor denylist store.
	Denylist DenylistController
	// SharedRequester enables POST /api/shared/chat over sharednet.
	SharedRequester SharedRequester
	// SharedTokenizer enables requester-side text tokenization/detokenization
	// for POST /api/models/{id}/shared-chat when signed manifest tokenizer
	// assets are present.
	SharedTokenizer SharedTokenizer
	// SharedInference enables planned Shared-mode chains, their streaming
	// chat API and /api/shared/capacity (the daemon's -shared-inference flag).
	SharedInference bool
	// SharedTrackers are the tracker base URLs used for /api/shared/capacity.
	SharedTrackers []string
	// SharedHTTP is the HTTP client for tracker requests (CA trust).
	SharedHTTP *http.Client
	// Help reports what this PC is doing as a Shared-mode donor; nil means off.
	Help func() HelpStatus
	// SpotChecks is the optional metadata-only runtime spot-check reporter.
	SpotChecks SpotCheckReporter
	// StageSpotChecks is the optional pipeline-stage spot-check reporter.
	StageSpotChecks StageSpotCheckReporter
	// EmbedSpotChecks is the optional embedding re-embed spot-check reporter.
	EmbedSpotChecks EmbedSpotCheckReporter
	// Updates is the optional update verification state controller.
	Updates UpdateController
	// RefreshCatalog downloads and verifies the signed model catalogue for use
	// at the next daemon start. Nil disables POST /api/catalog/refresh.
	RefreshCatalog func(ctx context.Context) (catalog.RefreshResult, error)
	// Memory holds the facts the user wants Local chats to know.
	Memory *memory.Store
}

type Server struct {
	catalog         []catalog.Entry
	entries         map[string]catalog.Entry
	store           *store.Store
	downloads       Downloader
	executor        Executor
	seeding         SettingsHook
	token           string
	allowedHosts    map[string]bool
	allowedOrigin   map[string]bool
	device          hardware.Profile
	validateModel   func(path string) error
	validationMu    sync.Mutex
	modelChecks     map[string]modelCheck
	idle            *hardware.IdleTracker
	power           *hardware.PowerTracker
	governor        GovernorReporter
	governorBackend GovernorBackend
	sandbox         json.RawMessage
	requestsBase    *url.URL
	requestsHTTP    *http.Client
	nativeToken     string
	activity        ActivityReader
	systemSample    func() hardware.SystemSample
	downloadMeter   DownloadReporter
	linkSpeed       LinkSpeedMeter
	cache           *cache.Manager
	routeLabels     RouteLabelSource
	reciprocity     ReciprocityReporter
	receipts        ReceiptCollector
	portable        PortableReceiptController
	denylist        DenylistController
	sharedRequester SharedRequester
	sharedTokenizer SharedTokenizer
	sharedInference bool
	sharedTrackers  []string
	trackerHealth   tracker.Failover
	sharedHTTP      *http.Client
	help            func() HelpStatus
	capacityMu      sync.Mutex
	capacity        tracker.Capacity
	capacityAt      time.Time
	capacityOK      bool
	spotChecks      SpotCheckReporter
	stageSpotChecks StageSpotCheckReporter
	embedSpotChecks EmbedSpotCheckReporter
	updates         UpdateController
	refreshCatalog  func(ctx context.Context) (catalog.RefreshResult, error)
	memory          *memory.Store
	prog            progressiveState
}

func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("api: missing store")
	}
	if cfg.Token == "" {
		return nil, errors.New("api: missing token")
	}
	s := &Server{
		catalog:         append([]catalog.Entry(nil), cfg.Catalog...),
		entries:         map[string]catalog.Entry{},
		store:           cfg.Store,
		downloads:       cfg.Downloads,
		executor:        cfg.Executor,
		seeding:         cfg.Seeding,
		token:           cfg.Token,
		allowedHosts:    map[string]bool{},
		allowedOrigin:   map[string]bool{},
		device:          cfg.Device,
		validateModel:   cfg.ValidateModel,
		idle:            cfg.Idle,
		power:           cfg.Power,
		governor:        cfg.Governor,
		governorBackend: cfg.GovernorBackend,
		sandbox:         append(json.RawMessage(nil), cfg.Sandbox...),
		requestsHTTP:    &http.Client{Timeout: 10 * time.Second},
		nativeToken:     cfg.NativeApprovalToken,
		activity:        cfg.Activity,
		systemSample:    cfg.SystemSample,
		downloadMeter:   cfg.DownloadMeter,
		linkSpeed:       cfg.LinkSpeed,
		cache:           cfg.Cache,
		routeLabels:     cfg.RouteLabels,
		reciprocity:     cfg.Reciprocity,
		receipts:        cfg.Receipts,
		portable:        cfg.PortableReceipts,
		denylist:        cfg.Denylist,
		sharedRequester: cfg.SharedRequester,
		sharedTokenizer: cfg.SharedTokenizer,
		sharedInference: cfg.SharedInference,
		sharedTrackers:  append([]string(nil), cfg.SharedTrackers...),
		sharedHTTP:      cfg.SharedHTTP,
		help:            cfg.Help,
		spotChecks:      cfg.SpotChecks,
		stageSpotChecks: cfg.StageSpotChecks,
		embedSpotChecks: cfg.EmbedSpotChecks,
		updates:         cfg.Updates,
		refreshCatalog:  cfg.RefreshCatalog,
		memory:          cfg.Memory,
	}
	if strings.TrimSpace(cfg.RequestsURL) != "" {
		u, err := url.Parse(strings.TrimSpace(cfg.RequestsURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return nil, errors.New("api: invalid requests URL")
		}
		u.Path = strings.TrimRight(u.Path, "/")
		u.RawQuery, u.Fragment = "", ""
		s.requestsBase = u
	}
	if s.validateModel == nil {
		s.validateModel = gguf.ValidateFile
	}
	for _, e := range cfg.Catalog {
		s.entries[e.ID] = e
	}
	for _, h := range cfg.AllowedHosts {
		if h != "" {
			s.allowedHosts[strings.ToLower(h)] = true
		}
	}
	for _, o := range cfg.AllowedOrigins {
		if o != "" {
			s.allowedOrigin[o] = true
		}
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
	})
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/activity", s.handleActivity)
	mux.HandleFunc("GET /api/cache", s.handleCacheList)
	mux.HandleFunc("DELETE /api/cache/{id}", s.handleCacheDelete)
	mux.HandleFunc("GET /api/reciprocity", s.handleReciprocity)
	mux.HandleFunc("POST /api/reciprocity/receipts", s.handleReciprocityReceipt)
	mux.HandleFunc("GET /api/reciprocity/portable", s.handlePortableStatus)
	mux.HandleFunc("POST /api/reciprocity/portable/redeem", s.handlePortableRedeem)
	mux.HandleFunc("GET /api/spot-checks", s.handleSpotChecks)
	mux.HandleFunc("POST /api/shared/chat", s.handleSharedChat)
	mux.HandleFunc("POST /api/shared/embeddings", s.handleSharedEmbeddings)
	mux.HandleFunc("GET /api/shared/capacity", s.handleSharedCapacity)
	mux.HandleFunc("POST /api/shared/reports", s.handleSharedReport)
	mux.HandleFunc("GET /api/denylist", s.handleDenylistList)
	mux.HandleFunc("POST /api/denylist", s.handleDenylistAdd)
	mux.HandleFunc("POST /api/denylist/bundle", s.handleDenylistAddBundle)
	mux.HandleFunc("GET /api/update", s.handleUpdateStatus)
	mux.HandleFunc("POST /api/update/observe", s.handleUpdateObserve)
	mux.HandleFunc("POST /api/update/install", s.handleUpdateInstall)
	mux.HandleFunc("GET /api/catalog", s.handleCatalog)
	mux.HandleFunc("POST /api/catalog/refresh", s.handleCatalogRefresh)
	mux.HandleFunc("GET /api/models/{id}", s.handleModel)
	mux.HandleFunc("POST /api/models/{id}/download", s.handleDownloadStart)
	mux.HandleFunc("POST /api/models/{id}/pause", s.handleDownloadPause)
	mux.HandleFunc("POST /api/models/{id}/cancel", s.handleDownloadCancel)
	mux.HandleFunc("DELETE /api/models/{id}", s.handleModelDelete)
	mux.HandleFunc("GET /api/downloads", s.handleDownloads)
	mux.HandleFunc("GET /api/settings", s.handleSettingsGet)
	mux.HandleFunc("PUT /api/settings", s.handleSettingsPut)
	mux.HandleFunc("POST /api/link-speed", s.handleMeasureLink)
	mux.HandleFunc("GET /api/governor", s.handleGovernorGet)
	mux.HandleFunc("PUT /api/governor", s.handleGovernorPut)
	mux.HandleFunc("PUT /api/governor/native", s.handleGovernorNativePut)
	mux.HandleFunc("POST /api/models/{id}/chat", s.handleChat)
	mux.HandleFunc("POST /api/models/{id}/embeddings", s.handleEmbeddings)
	mux.HandleFunc("POST /api/models/{id}/shared-chat", s.handleSharedChatText)
	mux.HandleFunc("POST /api/models/{id}/shared-prepare", s.handleSharedPrepare)
	mux.HandleFunc("POST /api/models/{id}/shared-embeddings", s.handleSharedEmbeddingsText)
	mux.HandleFunc("GET /api/memories", s.handleMemoriesGet)
	mux.HandleFunc("PUT /api/memories", s.handleMemoriesPut)
	mux.HandleFunc("POST /api/memories", s.handleMemoryAdd)
	mux.HandleFunc("POST /api/memories/pick", s.handleMemoryPick)
	mux.HandleFunc("PUT /api/memories/{id}", s.handleMemoryUpdate)
	mux.HandleFunc("DELETE /api/memories/{id}", s.handleMemoryDelete)
	mux.HandleFunc("PUT /api/idle", s.handleIdlePut)
	mux.HandleFunc("PUT /api/power", s.handlePowerPut)
	mux.HandleFunc("GET /api/requests", s.handleRequestsList)
	mux.HandleFunc("POST /api/requests", s.handleRequestsCreate)
	mux.HandleFunc("GET /api/requests/{id}", s.handleRequestGet)
	mux.HandleFunc("POST /api/requests/{id}/vote", s.handleRequestVote)
	mux.HandleFunc("POST /api/requests/{id}/report", s.handleRequestReport)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !s.allowedOrigin[origin] {
				writeError(w, http.StatusForbidden, "origin not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			if r.Method == http.MethodOptions {
				if !s.hostAllowed(r.Host) {
					writeError(w, http.StatusMisdirectedRequest, "bad host")
					return
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if !s.hostAllowed(r.Host) {
			writeError(w, http.StatusMisdirectedRequest, "bad host")
			return
		}
		auth := r.Header.Get("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		if !strings.HasPrefix(auth, "Bearer ") ||
			subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// hostAllowed matches exact Host entries and configured loopback wildcards
// such as "127.0.0.1:*" used by the Windows named-pipe bridge (the bridge
// chooses its own ephemeral loopback port while the daemon is still only
// reachable through the pipe).
func (s *Server) hostAllowed(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if s.allowedHosts[h] {
		return true
	}
	for pattern := range s.allowedHosts {
		base, ok := strings.CutSuffix(pattern, ":*")
		if !ok {
			continue
		}
		if h == base {
			return true
		}
		hostPart, _, err := net.SplitHostPort(h)
		if err == nil && strings.EqualFold(hostPart, base) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type ModelView struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Family      string        `json:"family"`
	Variant     string        `json:"variant"`
	Description string        `json:"description"`
	SizeBytes   uint64        `json:"sizeBytes"`
	VRAMGb      float64       `json:"vramGb"`
	RAMGb       float64       `json:"ramGb"`
	Context     string        `json:"context"`
	License     string        `json:"license"`
	Source      string        `json:"source"`
	Trust       string        `json:"trust"`
	Tags        []string      `json:"tags"`
	Downloaded  bool          `json:"downloaded"`
	Job         *download.Job `json:"job,omitempty"`
	SharedReady bool          `json:"sharedReady,omitempty"`
	// Class is "chat" (default) or "embedding" (06 #44). The app must not
	// offer chat on an embedding model or vice versa.
	Class     string `json:"class,omitempty"`
	Pooling   string `json:"pooling,omitempty"`
	OutputDim uint32 `json:"outputDim,omitempty"`
	MaxSeqLen uint32 `json:"maxSeqLen,omitempty"`
	Normalize bool   `json:"normalize,omitempty"`
	// Draft is set while a draft-first download is pending: chat answers on
	// the draft until this model is local.
	Draft *DraftView `json:"draft,omitempty"`
}

// chatContextText words how much of a chat a model reads on this PC. More than
// 4,096 tokens depends on the free memory.
func chatContextText(tokens int) string {
	if tokens > 4096 {
		return fmt.Sprintf("Up to %dK tokens", tokens/1024)
	}
	return fmt.Sprintf("%dK tokens", tokens/1024)
}

func (s *Server) modelView(e catalog.Entry) ModelView {
	size := uint64(0)
	for _, f := range e.Manifest.Files {
		size += f.Size
	}
	// Donors hold only layers of the planned chat models, so no other chat
	// model can be answered in Shared mode.
	sharedReady := s.sharedRequester != nil && s.sharedTokenizer != nil && e.Manifest.Tokenizer != nil
	if e.Manifest.Model.Class != manifest.ClassEmbedding {
		_, planned := s.plannedChainModel(e)
		sharedReady = sharedReady && planned && s.sharedInference
	}
	v := ModelView{
		ID:          e.ID,
		Name:        e.Name,
		Family:      e.Family,
		Variant:     e.Variant,
		Description: e.Description,
		SizeBytes:   size,
		VRAMGb:      e.VRAMGb,
		RAMGb:       e.RAMGb,
		Context:     e.Context,
		License:     e.License,
		Source:      e.Source,
		Trust:       e.Trust,
		Tags:        e.Tags,
		SharedReady: sharedReady,
		Class:       strings.TrimSpace(e.Manifest.Model.Class),
		Pooling:     strings.TrimSpace(e.Manifest.Model.Pooling),
		OutputDim:   e.Manifest.Model.OutputDim,
		MaxSeqLen:   e.Manifest.Model.MaxSeqLen,
		Normalize:   e.Manifest.Model.Normalize,
	}
	if v.Class == "" {
		v.Class = manifest.ClassChat
	}
	if c, ok := s.executor.(interface {
		MaxChatContext(modelPath string, modelBytes uint64) int
	}); ok && v.Class == manifest.ClassChat {
		path := ""
		if local, ok := s.store.LocalModel(e.ID); ok {
			path = local.Path
		}
		v.Context = chatContextText(c.MaxChatContext(path, size))
	}
	if v.Tags == nil {
		v.Tags = []string{}
	}
	if local, ok := s.store.LocalModel(e.ID); ok {
		if _, err := os.Stat(local.Path); err == nil {
			v.Downloaded = true
		}
	}
	if s.downloads != nil {
		if job, ok := s.downloads.Job(e.ID); ok {
			j := job
			v.Job = &j
		}
		if !v.Downloaded {
			v.Draft = s.draftView(e.ID)
			if v.Draft != nil && v.Job == nil {
				v.Job = &download.Job{ModelID: e.ID, Status: StatusQueued}
			}
		}
	}
	return v
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	active := 0
	if s.downloads != nil {
		for _, job := range s.downloads.Jobs() {
			if job.Status == download.StatusDownloading || job.Status == download.StatusPaused {
				active++
			}
		}
	}
	uploadMonth, uploadBytes := s.store.UploadUsage(time.Now())
	settings := s.store.Donation()
	mode := "local"
	if settings.SharedMode {
		mode = "shared"
	}
	device := s.device
	if s.systemSample != nil {
		sample := s.systemSample()
		if sample.RAMTotalBytes > 0 {
			device.RAMTotalBytes = sample.RAMTotalBytes
			device.RAMAvailableBytes = sample.RAMAvailableBytes
		}
		if sample.DiskTotalBytes > 0 {
			device.DiskTotalBytes = sample.DiskTotalBytes
			device.DiskFreeBytes = sample.DiskFreeBytes
		}
	}
	resp := map[string]any{
		"version":         Version,
		"mode":            mode,
		"device":          device,
		"sharing":         settings,
		"activeDownloads": active,
		"downloaded":      len(s.store.LocalModels()),
		"uploadMonth":     uploadMonth,
		"uploadBytes":     uploadBytes,
		"uploadCapBytes":  settings.UploadCapBytes,
		"idle":            s.idleState(),
		"power":           s.powerState(),
		"labels":          s.routeLabelsFor(!settings.SharedMode, false, false, rolecert.SpotCheckNone),
		"help":            s.currentHelpStatus(),
	}
	if s.downloadMeter != nil {
		resp["downloadBytes"] = s.downloadMeter.DownloadBytes()
	}
	if s.linkSpeed != nil {
		resp["linkSpeed"] = s.linkSpeed.Status()
	}
	if r, ok := s.seeding.(SeedStatusReporter); ok && r != nil {
		resp["seedStatus"] = r.SeedStatus()
	}
	if s.governor != nil {
		resp["governor"] = s.governor.GovernorSnapshot(time.Now())
	}
	if s.activity != nil {
		resp["activity"] = s.activity.List(20)
	}
	if s.cache != nil {
		resp["cache"] = s.cache.Stats()
	}
	if s.reciprocity != nil {
		peers := s.reciprocity.Peers(time.Now())
		var total float64
		for _, p := range peers {
			total += p.Balance
		}
		resp["reciprocity"] = map[string]any{"peerCount": len(peers), "totalBalance": total}
	}
	if s.portable != nil {
		resp["portable"] = s.portable.PortableStatus()
	}
	if s.spotChecks != nil {
		resp["spotChecks"] = s.spotChecks.Stats()
	}
	if s.stageSpotChecks != nil {
		resp["stageSpotChecks"] = s.stageSpotChecks.Stats()
	}
	if s.embedSpotChecks != nil {
		resp["embedSpotChecks"] = s.embedSpotChecks.Stats()
	}
	if len(s.sandbox) > 0 && json.Valid(s.sandbox) {
		resp["sandbox"] = s.sandbox
	}
	writeJSON(w, http.StatusOK, resp)
}

// LinkSpeedMeter measures the connection that sharing limits are a percentage
// of.
type LinkSpeedMeter interface {
	Status() linkspeed.Status
	Start(ctx context.Context) error
}

// handleMeasureLink starts a measurement; /api/status shows how it goes. The
// user asked for it, so it does not wait for the PC to be idle.
func (s *Server) handleMeasureLink(w http.ResponseWriter, r *http.Request) {
	if s.linkSpeed == nil {
		writeError(w, http.StatusNotFound, "connection speed cannot be measured")
		return
	}
	if s.downloads != nil {
		for _, job := range s.downloads.Jobs() {
			if job.Status == download.StatusDownloading {
				writeError(w, http.StatusConflict, "Wait until your download is finished.")
				return
			}
		}
	}
	if err := s.linkSpeed.Start(context.WithoutCancel(r.Context())); err != nil && !errors.Is(err, linkspeed.ErrBusy) {
		writeError(w, http.StatusServiceUnavailable, "connection speed cannot be measured")
		return
	}
	writeJSON(w, http.StatusAccepted, s.linkSpeed.Status())
}

// handleCacheList returns donor cache entries and quota/disk stats.
func (s *Server) handleCacheList(w http.ResponseWriter, r *http.Request) {
	if s.cache == nil {
		writeError(w, http.StatusNotFound, "cache not enabled")
		return
	}
	entries := s.cache.List()
	if entries == nil {
		entries = []cache.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"stats":   s.cache.Stats(),
	})
}

// handleCacheDelete explicitly removes one donor-managed cache entry; local
// model files outside the cache root are never reachable here.
func (s *Server) handleCacheDelete(w http.ResponseWriter, r *http.Request) {
	if s.cache == nil {
		writeError(w, http.StatusNotFound, "cache not enabled")
		return
	}
	removed, err := s.cache.Remove(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": removed})
}

// handleSpotChecks returns metadata-only runtime spot-check counts and recent
// replay results; prompts, token values and logprob lists are never exposed.
func (s *Server) handleSpotChecks(w http.ResponseWriter, r *http.Request) {
	if s.spotChecks == nil && s.stageSpotChecks == nil && s.embedSpotChecks == nil {
		writeError(w, http.StatusNotFound, "spot checks not enabled")
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = n
	}
	out := map[string]any{}
	if s.spotChecks != nil {
		results := s.spotChecks.Results(limit)
		if results == nil {
			results = []audit.SpotResult{}
		}
		out["stats"] = s.spotChecks.Stats()
		out["results"] = results
	}
	if s.stageSpotChecks != nil {
		results := s.stageSpotChecks.Results(limit)
		if results == nil {
			results = []audit.StageSpotResult{}
		}
		out["stageStats"] = s.stageSpotChecks.Stats()
		out["stageResults"] = results
	}
	if s.embedSpotChecks != nil {
		results := s.embedSpotChecks.Results(limit)
		if results == nil {
			results = []audit.EmbedSpotResult{}
		}
		out["embedStats"] = s.embedSpotChecks.Stats()
		out["embedResults"] = results
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReciprocity returns metadata-only local reciprocity ledger peers
// (node id, decayed byte-equivalent balance, verified units/timestamps).
// No prompt/answer/usage content exists in this ledger.
func (s *Server) handleReciprocity(w http.ResponseWriter, r *http.Request) {
	if s.reciprocity == nil {
		writeError(w, http.StatusNotFound, "reciprocity ledger not enabled")
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = n
	}
	all := s.reciprocity.Peers(time.Now())
	peerCount := len(all)
	total := 0.0
	for _, p := range all {
		total += p.Balance
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Balance != all[j].Balance {
			return all[i].Balance > all[j].Balance
		}
		return all[i].NodeID < all[j].NodeID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	if all == nil {
		all = []reciprocity.PeerStats{}
	}
	resp := map[string]any{
		"peers": all, "peerCount": peerCount, "totalBalance": total,
	}
	if counter, ok := s.reciprocity.(interface{ VoidedLeaseCount() int }); ok {
		resp["voidedLeaseCount"] = counter.VoidedLeaseCount()
	}
	writeJSON(w, http.StatusOK, resp)
}

func isRawCBORRequest(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct == "application/cbor" || ct == "application/octet-stream"
}

// readBoundedRequestBody reads a request body with a strict size cap. It never
// echoes body content in errors.
func readBoundedRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, "could not read request body")
		}
		return nil, false
	}
	if len(raw) == 0 {
		writeError(w, http.StatusBadRequest, "empty request body")
		return nil, false
	}
	return raw, true
}

// decodeBase64FieldRequest decodes either raw CBOR (Content-Type
// application/cbor/octet-stream) or a strict JSON {"<field>":"<base64>"} body.
func decodeBase64FieldRequest(w http.ResponseWriter, r *http.Request, field string, maxRaw int, maxJSON int64) ([]byte, bool) {
	limit := maxJSON
	if isRawCBORRequest(r) {
		limit = int64(maxRaw)
	}
	body, ok := readBoundedRequestBody(w, r, limit)
	if !ok {
		return nil, false
	}
	if isRawCBORRequest(r) {
		if len(body) == 0 || len(body) > maxRaw {
			writeError(w, http.StatusBadRequest, "invalid signed payload size")
			return nil, false
		}
		return body, true
	}
	var req map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	if len(req) != 1 {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	rawField, exists := req[field]
	if !exists {
		writeError(w, http.StatusBadRequest, "missing payload field")
		return nil, false
	}
	var encoded string
	if err := json.Unmarshal(rawField, &encoded); err != nil || encoded == "" {
		writeError(w, http.StatusBadRequest, "invalid payload field")
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 || len(decoded) > maxRaw {
		writeError(w, http.StatusBadRequest, "invalid signed payload")
		return nil, false
	}
	return decoded, true
}

func (s *Server) handleReciprocityReceipt(w http.ResponseWriter, r *http.Request) {
	if s.receipts == nil {
		writeError(w, http.StatusNotFound, "reciprocity receipt collection not enabled")
		return
	}
	raw, ok := decodeBase64FieldRequest(w, r, "receipt", reciprocity.MaxSignedReceiptBytes, 64<<10)
	if !ok {
		return
	}
	sr, err := reciprocity.UnmarshalSignedReceipt(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid signed receipt")
		return
	}
	res, err := s.receipts.Apply(sr, time.Now())
	if err != nil {
		switch {
		case errors.Is(err, reciprocity.ErrDuplicateReceipt),
			errors.Is(err, reciprocity.ErrReceiptVoided),
			errors.Is(err, reciprocity.ErrLedgerFull):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handlePortableStatus(w http.ResponseWriter, r *http.Request) {
	if s.portable == nil {
		writeError(w, http.StatusNotFound, "portable receipts not enabled")
		return
	}
	writeJSON(w, http.StatusOK, s.portable.PortableStatus())
}

func (s *Server) handlePortableRedeem(w http.ResponseWriter, r *http.Request) {
	if s.portable == nil {
		writeError(w, http.StatusNotFound, "portable receipts not enabled")
		return
	}
	outcome, err := s.portable.RedeemPortable(r.Context())
	if err != nil {
		switch {
		case errors.Is(err, reciprocity.ErrWalletEmpty), errors.Is(err, reciprocity.ErrBundleSpent):
			writeError(w, http.StatusConflict, "no unspent portable receipts to redeem")
		case errors.Is(err, reciprocity.ErrPortableIssuerNotConfigured):
			writeError(w, http.StatusServiceUnavailable, "portable issuer not configured")
		case errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "portable issuer timed out")
		case errors.Is(err, reciprocity.ErrPortableRejected),
			errors.Is(err, reciprocity.ErrPortableSignature),
			errors.Is(err, reciprocity.ErrPortableManifest),
			errors.Is(err, reciprocity.ErrPortableExpired),
			errors.Is(err, reciprocity.ErrReceiptVoided):
			writeError(w, http.StatusForbidden, "portable redemption rejected")
		case errors.Is(err, reciprocity.ErrPortableRequest),
			errors.Is(err, reciprocity.ErrInvalidBundle),
			errors.Is(err, reciprocity.ErrInvalidWalletConfig),
			errors.Is(err, reciprocity.ErrWalletInvalid):
			writeError(w, http.StatusBadRequest, "invalid portable receipt bundle")
		default:
			writeError(w, http.StatusServiceUnavailable, "portable issuer unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, outcome)
}

func (s *Server) manifestSigned(digest string) bool {
	for _, e := range s.catalog {
		if d, err := manifest.Digest(&e.Manifest); err == nil && d == digest {
			return e.Signed
		}
	}
	return false
}

func (s *Server) handleSharedChat(w http.ResponseWriter, r *http.Request) {
	if s.sharedRequester == nil {
		writeError(w, http.StatusNotFound, "shared requester not enabled")
		return
	}
	if !s.store.Donation().SharedMode {
		writeError(w, http.StatusConflict, "Shared mode is not enabled")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 512<<10)
	var req sharedrequester.Request
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad shared request JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad shared request JSON")
		return
	}
	req.ManifestSigned = s.manifestSigned(req.Manifest)
	resp, err := s.sharedRequester.RequestShared(r.Context(), req)
	if err != nil {
		writeSharedRequestError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeSharedRequestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sharednode.ErrNotStarted) &&
		(errors.Is(err, sharednode.ErrDeclined) || errors.Is(err, sharednet.ErrSessionInUse) || errors.Is(err, sharednet.ErrRelayFull)):
		writeError(w, http.StatusConflict, "shared donor is busy")
	case errors.Is(err, sharedrequester.ErrDeadlineTooShort):
		writeError(w, http.StatusBadRequest, "deadlineMs too short to stream output (minimum 8200)")
	case errors.Is(err, sharedrequester.ErrInvalidRequest), errors.Is(err, sharedrequester.ErrNoRoute),
		errors.Is(err, sharedrequester.ErrUnsupportedPipeline), errors.Is(err, sharednode.ErrInvalidConfig):
		writeError(w, http.StatusBadRequest, "no eligible shared route")
	case errors.Is(err, sharedrequester.ErrUnsupportedOutput):
		writeError(w, http.StatusBadGateway, "shared pipeline output unsupported")
	case errors.Is(err, sharedrequester.ErrReceiptRejected),
		errors.Is(err, reciprocity.ErrReceiptVoided),
		errors.Is(err, reciprocity.ErrDuplicateReceipt):
		writeError(w, http.StatusConflict, "shared receipt rejected")
	case errors.Is(err, sharednode.ErrDeclined):
		writeError(w, http.StatusConflict, "shared request declined")
	case errors.Is(err, sharedrequester.ErrDiscoveryUnavailable):
		writeError(w, http.StatusBadGateway, "shared tracker discovery failed")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "shared request timed out")
	default:
		writeError(w, http.StatusBadGateway, "shared relay request failed")
	}
}

// writeSharedEmbedError tells a donor that stayed busy from a failed request.
func writeSharedEmbedError(w http.ResponseWriter, err error) {
	if errors.Is(err, sharednode.ErrNotStarted) && !errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusConflict, "shared donor is busy")
		return
	}
	writeSharedRequestError(w, err)
}

// maxChatName fits a UUID.
const maxChatName = 64

type sharedChatTextRequest struct {
	Messages   []infer.Message `json:"messages"`
	MaxTokens  uint64          `json:"maxTokens,omitempty"`
	MaxContext uint64          `json:"maxContext,omitempty"`
	DeadlineMs uint64          `json:"deadlineMs,omitempty"`
	// Sampling is nil when the caller leaves the choice to the model's entry.
	Sampling       *sharedrequester.Sampling `json:"sampling,omitempty"`
	EnableThinking *bool                     `json:"enableThinking,omitempty"`
	Routes         []warmroute.RouteEntry    `json:"routes,omitempty"`
	DecodeSteps    uint64                    `json:"decodeSteps,omitempty"`
	Stream         bool                      `json:"stream,omitempty"`
	// Chat is a random name for the conversation, new for every one, so that
	// Shared mode donors can keep it warm until the next message.
	Chat string `json:"chat,omitempty"`
}

type sharedChatTextResponse struct {
	Reply     string                                `json:"reply"`
	Thinking  string                                `json:"thinking,omitempty"`
	Manifest  string                                `json:"manifest"`
	RequestID string                                `json:"requestId,omitempty"`
	SessionID string                                `json:"sessionId,omitempty"`
	LeaseID   string                                `json:"leaseId,omitempty"`
	DonorID   string                                `json:"donorId,omitempty"`
	ReceiptID string                                `json:"receiptId,omitempty"`
	Receipt   *reciprocity.ApplyResult              `json:"receipt,omitempty"`
	Labels    *rolecert.Labels                      `json:"labels,omitempty"`
	Stages    []sharedrequester.PipelineStageResult `json:"stages,omitempty"`
}

// handleSharedChatText tokenizes text locally with signed manifest tokenizer
// assets and the pinned chat template, requests Shared-mode completion (whole
// model or sequential pipeline when the signed manifest carries a pipeline
// descriptor), and detokenizes the reply locally. Prompts/replies are never
// logged or persisted.
func (s *Server) handleSharedChatText(w http.ResponseWriter, r *http.Request) {
	if s.sharedRequester == nil || s.sharedTokenizer == nil {
		writeError(w, http.StatusNotFound, "shared requester not enabled")
		return
	}
	id := r.PathValue("id")
	entry, found := s.entries[id]
	planned, isPlanned := s.plannedChainModel(entry)
	if found && isPlanned && !s.sharedInference {
		writeError(w, http.StatusNotFound, "shared inference not enabled")
		return
	}
	if !s.store.Donation().SharedMode {
		writeError(w, http.StatusConflict, "Shared mode is not enabled")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if entry.Manifest.Tokenizer == nil {
		writeError(w, http.StatusBadRequest, "model has no shared tokenizer assets")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 128<<10)
	var req sharedChatTextRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad shared chat JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad shared chat JSON")
		return
	}
	if len(req.Messages) == 0 || len(req.Messages) > 100 {
		writeError(w, http.StatusBadRequest, "messages must be 1..100")
		return
	}
	total := 0
	for _, m := range req.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			writeError(w, http.StatusBadRequest, "invalid message role")
			return
		}
		if strings.TrimSpace(m.Content) == "" {
			writeError(w, http.StatusBadRequest, "empty message content")
			return
		}
		total += len(m.Content)
	}
	if total > 64<<10 {
		writeError(w, http.StatusBadRequest, "messages too large")
		return
	}
	if req.Messages[len(req.Messages)-1].Role != "user" {
		writeError(w, http.StatusBadRequest, "last message must be user")
		return
	}
	chatMessages := make([]tokenizer.ChatMessage, len(req.Messages))
	for i, m := range req.Messages {
		chatMessages[i] = tokenizer.ChatMessage{Role: m.Role, Content: m.Content}
	}
	if len(req.Chat) > maxChatName {
		writeError(w, http.StatusBadRequest, "chat name too long")
		return
	}
	enableThinking := false
	if req.EnableThinking != nil {
		enableThinking = *req.EnableThinking
	}
	promptTokens, err := s.sharedTokenizer.EncodeChat(r.Context(), entry.Manifest, chatMessages, tokenizer.ChatOptions{
		AddGenerationPrompt: true, EnableThinking: &enableThinking,
	})
	if err != nil {
		switch {
		case errors.Is(err, tokenizer.ErrAssetUnavailable):
			writeError(w, http.StatusBadGateway, "shared tokenizer assets unavailable")
		case errors.Is(err, tokenizer.ErrInvalidFormat), errors.Is(err, tokenizer.ErrUnsupported),
			errors.Is(err, tokenizer.ErrTemplateMismatch), errors.Is(err, tokenizer.ErrTemplateUnsupported),
			errors.Is(err, tokenizer.ErrInvalidText):
			writeError(w, http.StatusBadRequest, "shared tokenizer failed")
		default:
			writeError(w, http.StatusBadGateway, "shared tokenizer failed")
		}
		return
	}
	if len(promptTokens) == 0 || len(promptTokens) > sharedproto.MaxTokensPerFrame {
		writeError(w, http.StatusBadRequest, "prompt too long for Shared mode")
		return
	}
	manifestDigest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "model manifest unavailable")
		return
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		if isPlanned {
			maxTokens = chainplan.MaxReplyTokens
		} else {
			maxTokens = 256
		}
	}
	if maxTokens > sharedproto.MaxTokensPerFrame {
		writeError(w, http.StatusBadRequest, "maxTokens too large")
		return
	}
	maxContext := req.MaxContext
	if maxContext == 0 {
		if isPlanned {
			maxContext = chainplan.ContextTokens
		} else {
			maxContext = 1024
		}
	}
	deadlineMs := req.DeadlineMs
	if deadlineMs == 0 {
		if isPlanned {
			deadlineMs = sharedproto.MaxDeadlineMs
		} else {
			deadlineMs = 60000
		}
	}
	manifestSigned := entry.Signed
	if isPlanned {
		s.handlePlannedChainChat(w, r, entry, planned, req, promptTokens, maxTokens, maxContext, deadlineMs, manifestSigned)
		return
	}
	var sampling sharedrequester.Sampling
	if req.Sampling != nil {
		sampling = *req.Sampling
	}
	if entry.Manifest.Pipeline != nil {
		sizes := make(map[string]uint64, len(entry.Manifest.Files))
		for _, f := range entry.Manifest.Files {
			sizes[f.Path] = f.Size
		}
		stageMemory, err := pipeline.StageFootprints(entry.Manifest.Pipeline, sizes)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "model pipeline unavailable")
			return
		}
		resp, err := s.sharedRequester.RequestPipelineShared(r.Context(), sharedrequester.PipelineRequest{
			Manifest: manifestDigest, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
			PromptTokens: promptTokens, Descriptor: entry.Manifest.Pipeline,
			MaxContext: maxContext, DeadlineMs: deadlineMs, Routes: req.Routes,
			StageMemory: stageMemory, ManifestSigned: manifestSigned, DecodeSteps: req.DecodeSteps,
			Sampling: sampling,
		})
		if err != nil {
			writeSharedRequestError(w, err)
			return
		}
		if resp == nil {
			writeError(w, http.StatusBadGateway, "shared relay request failed")
			return
		}
		reply, err := s.sharedTokenizer.DecodeReply(r.Context(), entry.Manifest, promptTokens, resp.OutputTokens)
		if err != nil {
			writeError(w, http.StatusBadGateway, "shared tokenizer failed")
			return
		}
		out := sharedChatTextResponse{Reply: reply.Text, Thinking: reply.Thinking, Manifest: resp.Manifest, Stages: resp.Stages}
		if len(resp.Stages) > 0 {
			first := resp.Stages[0]
			last := resp.Stages[len(resp.Stages)-1]
			out.RequestID = last.RequestID
			out.SessionID = first.SessionID
			out.LeaseID = last.LeaseID
			out.DonorID = last.DonorID
			out.ReceiptID = last.ReceiptID
			out.Receipt = last.Receipt
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	resp, err := s.sharedRequester.RequestShared(r.Context(), sharedrequester.Request{
		Manifest: manifestDigest, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
		PromptTokens: promptTokens, MaxTokens: maxTokens, MaxContext: maxContext,
		DeadlineMs: deadlineMs, Sampling: sampling,
		ManifestSigned: manifestSigned,
	})
	if err != nil {
		writeSharedRequestError(w, err)
		return
	}
	if resp == nil {
		writeError(w, http.StatusBadGateway, "shared relay request failed")
		return
	}
	reply, err := s.sharedTokenizer.DecodeReply(r.Context(), entry.Manifest, promptTokens, resp.OutputTokens)
	if err != nil {
		writeError(w, http.StatusBadGateway, "shared tokenizer failed")
		return
	}
	writeJSON(w, http.StatusOK, sharedChatTextResponse{
		Reply: reply.Text, Thinking: reply.Thinking, Manifest: resp.Manifest, RequestID: resp.RequestID,
		SessionID: resp.SessionID, LeaseID: resp.LeaseID, DonorID: resp.DonorID,
		ReceiptID: resp.ReceiptID, Receipt: resp.Receipt, Labels: resp.Labels,
	})
}

// sharedEmbedRequest is the strict POST /api/shared/embeddings body (token
// level, mirror of /api/shared/chat). The vector is returned only to this
// loopback caller; it is never logged or receipted.
type sharedEmbedRequest struct {
	Manifest     string                 `json:"manifest"`
	TemplateHash string                 `json:"templateHash"`
	SessionID    string                 `json:"sessionId,omitempty"`
	Input        []uint64               `json:"input"`
	MaxContext   uint64                 `json:"maxContext,omitempty"`
	DeadlineMs   uint64                 `json:"deadlineMs,omitempty"`
	OutputDim    int                    `json:"outputDim,omitempty"`
	Routes       []warmroute.RouteEntry `json:"routes"`
}

type sharedEmbedResponse struct {
	Manifest  string                   `json:"manifest"`
	RequestID string                   `json:"requestId"`
	SessionID string                   `json:"sessionId"`
	LeaseID   string                   `json:"leaseId"`
	DonorID   string                   `json:"donorId"`
	Dim       int                      `json:"dim"`
	Vectors   [][]float32              `json:"vectors"`
	ReceiptID string                   `json:"receiptId"`
	Receipt   *reciprocity.ApplyResult `json:"receipt"`
	Labels    *rolecert.Labels         `json:"labels,omitempty"`
}

// handleSharedEmbeddings runs one relay-only Shared embedding forward from
// admitted token IDs. Metadata-only activity; the vector goes only to this
// caller and is zeroed after the response is written.
func (s *Server) handleSharedEmbeddings(w http.ResponseWriter, r *http.Request) {
	if s.sharedRequester == nil {
		writeError(w, http.StatusNotFound, "shared requester not enabled")
		return
	}
	if !s.store.Donation().SharedMode {
		writeError(w, http.StatusConflict, "Shared mode is not enabled")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 512<<10)
	var req sharedEmbedRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad shared embeddings JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad shared embeddings JSON")
		return
	}
	resp, err := s.sharedRequester.RequestEmbedShared(r.Context(), sharedrequester.EmbedRequest{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash, SessionID: req.SessionID,
		Input: req.Input, MaxContext: req.MaxContext, DeadlineMs: req.DeadlineMs,
		OutputDim: req.OutputDim, Routes: req.Routes,
		ManifestSigned: s.manifestSigned(req.Manifest),
	})
	if err != nil {
		writeSharedRequestError(w, err)
		return
	}
	defer sharednode.ZeroEmbedVector(resp.Vector)
	writeJSON(w, http.StatusOK, sharedEmbedResponse{
		Manifest: resp.Manifest, RequestID: resp.RequestID, SessionID: resp.SessionID,
		LeaseID: resp.LeaseID, DonorID: resp.DonorID, Dim: resp.Dim,
		Vectors:   [][]float32{resp.Vector},
		ReceiptID: resp.ReceiptID, Receipt: resp.Receipt, Labels: resp.Labels,
	})
}

type sharedEmbedTextRequest struct {
	Input      []string               `json:"input"`
	MaxContext uint64                 `json:"maxContext,omitempty"`
	DeadlineMs uint64                 `json:"deadlineMs,omitempty"`
	Routes     []warmroute.RouteEntry `json:"routes"`
}

type sharedEmbedTextResponse struct {
	Model     string                   `json:"model"`
	Dim       int                      `json:"dim"`
	Pooling   string                   `json:"pooling"`
	Vectors   [][]float32              `json:"vectors"`
	DonorID   string                   `json:"donorId,omitempty"`
	LeaseID   string                   `json:"leaseId,omitempty"`
	ReceiptID string                   `json:"receiptId,omitempty"`
	Receipt   *reciprocity.ApplyResult `json:"receipt,omitempty"`
	Labels    *rolecert.Labels         `json:"labels,omitempty"`
}

// handleSharedEmbeddingsText tokenizes texts locally with the signed manifest
// tokenizer and requests Shared-mode embeddings (09 §5.3.1). Vectors return
// only to this loopback caller; activity is metadata-only.
func (s *Server) handleSharedEmbeddingsText(w http.ResponseWriter, r *http.Request) {
	if s.sharedRequester == nil || s.sharedTokenizer == nil {
		writeError(w, http.StatusNotFound, "shared requester not enabled")
		return
	}
	if !s.store.Donation().SharedMode {
		writeError(w, http.StatusConflict, "Shared mode is not enabled")
		return
	}
	id := r.PathValue("id")
	entry, ok := s.entries[id]
	if !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if entry.Manifest.Model.Class != manifest.ClassEmbedding {
		writeError(w, http.StatusBadRequest, "model is not an embedding model")
		return
	}
	if entry.Manifest.Tokenizer == nil {
		writeError(w, http.StatusBadRequest, "model has no shared tokenizer assets")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 256<<10)
	var req sharedEmbedTextRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad shared embeddings JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad shared embeddings JSON")
		return
	}
	if len(req.Input) == 0 || len(req.Input) > 32 {
		writeError(w, http.StatusBadRequest, "input must be 1..32 texts")
		return
	}
	total := 0
	for _, text := range req.Input {
		if strings.TrimSpace(text) == "" {
			writeError(w, http.StatusBadRequest, "empty input text")
			return
		}
		total += len(text)
	}
	if total > 256<<10 {
		writeError(w, http.StatusBadRequest, "input too large")
		return
	}
	manifestDigest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "model manifest unavailable")
		return
	}
	maxSeq := entry.Manifest.Model.MaxSeqLen
	if req.MaxContext == 0 {
		// Donors list the model's own limit, which is below the general default.
		req.MaxContext = uint64(maxSeq)
	}
	outputDim := int(entry.Manifest.Model.OutputDim)
	vectors := make([][]float32, 0, len(req.Input))
	var donorID, leaseID, receiptID string
	var receipt *reciprocity.ApplyResult
	var labels *rolecert.Labels
	defer func() {
		for _, v := range vectors {
			sharednode.ZeroEmbedVector(v)
		}
	}()
	for _, text := range req.Input {
		tokens, err := s.sharedTokenizer.Encode(r.Context(), entry.Manifest, text)
		if err != nil {
			writeError(w, http.StatusBadGateway, "shared tokenizer failed")
			return
		}
		if len(tokens) == 0 || len(tokens) > sharedproto.MaxTokensPerFrame {
			writeError(w, http.StatusBadRequest, "input too long for Shared mode")
			return
		}
		if maxSeq > 0 && uint32(len(tokens)) > maxSeq {
			writeError(w, http.StatusBadRequest, "input exceeds max_seq_len")
			return
		}
		resp, err := s.sharedRequester.RequestEmbedShared(r.Context(), sharedrequester.EmbedRequest{
			Manifest: manifestDigest, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
			Input: tokens, MaxContext: req.MaxContext, DeadlineMs: req.DeadlineMs,
			OutputDim: outputDim, Routes: req.Routes,
			ManifestSigned: entry.Signed,
		})
		if err != nil {
			writeSharedEmbedError(w, err)
			return
		}
		vectors = append(vectors, resp.Vector)
		donorID, leaseID = resp.DonorID, resp.LeaseID
		receiptID, receipt, labels = resp.ReceiptID, resp.Receipt, resp.Labels
	}
	pool := entry.Manifest.Model.Pooling
	writeJSON(w, http.StatusOK, sharedEmbedTextResponse{
		Model: id, Dim: outputDim, Pooling: pool, Vectors: vectors,
		DonorID: donorID, LeaseID: leaseID, ReceiptID: receiptID, Receipt: receipt, Labels: labels,
	})
}

func (s *Server) handleDenylistList(w http.ResponseWriter, r *http.Request) {
	if s.denylist == nil {
		writeError(w, http.StatusNotFound, "denylist not enabled")
		return
	}
	entries := s.denylist.Entries()
	if entries == nil {
		entries = []audit.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries)})
}

func (s *Server) handleDenylistAdd(w http.ResponseWriter, r *http.Request) {
	if s.denylist == nil {
		writeError(w, http.StatusNotFound, "denylist not enabled")
		return
	}
	raw, ok := decodeBase64FieldRequest(w, r, "record", audit.MaxSignedRecordBytes, 32<<10)
	if !ok {
		return
	}
	entry, err := s.denylist.Add(raw)
	if err != nil {
		switch {
		case errors.Is(err, audit.ErrDuplicate), errors.Is(err, audit.ErrFull):
			writeError(w, http.StatusConflict, err.Error())
		default:
			// Fixed sentinel errors never echo record fields or signatures.
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"entry": entry})
}

func (s *Server) handleDenylistAddBundle(w http.ResponseWriter, r *http.Request) {
	if s.denylist == nil {
		writeError(w, http.StatusNotFound, "denylist not enabled")
		return
	}
	maxJSON := int64(audit.MaxDenyBundleBytes/3+1)*4 + (16 << 10)
	raw, ok := decodeBase64FieldRequest(w, r, "bundle", audit.MaxDenyBundleBytes, maxJSON)
	if !ok {
		return
	}
	added, err := s.denylist.AddBundle(raw)
	if err != nil {
		switch {
		case errors.Is(err, audit.ErrFull):
			writeError(w, http.StatusConflict, "denylist full")
		case errors.Is(err, audit.ErrFutureRecord):
			writeError(w, http.StatusBadRequest, "denylist record timestamp in the future")
		default:
			writeError(w, http.StatusBadRequest, "invalid denylist bundle")
		}
		return
	}
	if added == nil {
		added = []audit.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "addedCount": len(added), "count": len(s.denylist.Entries())})
}

func decodeUpdateEnvelope(w http.ResponseWriter, r *http.Request) (*provenance.Envelope, bool) {
	body := http.MaxBytesReader(w, r.Body, 512<<10)
	var env provenance.Envelope
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		writeError(w, http.StatusBadRequest, "bad update envelope JSON")
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad update envelope JSON")
		return nil, false
	}
	if env.PayloadType == "" || env.Payload == "" || len(env.Signatures) == 0 {
		writeError(w, http.StatusBadRequest, "incomplete update envelope")
		return nil, false
	}
	return &env, true
}

func updateDecisionResponse(d update.Decision) map[string]any {
	return map[string]any{
		"state": d.State, "sequence": d.Release.Release.Sequence,
		"version": d.Release.Release.Version, "channel": d.Release.Release.Channel,
		"emergency": d.Release.Release.Emergency, "signed_by_count": len(d.Release.SignedBy),
		"payload_digest": d.Release.PayloadDigest, "install_after": d.InstallAfter,
	}
}

func writeUpdateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, update.ErrDelayNotElapsed), errors.Is(err, update.ErrRollback),
		errors.Is(err, update.ErrNotPending), errors.Is(err, update.ErrClockRollback):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if s.updates == nil {
		writeError(w, http.StatusNotFound, "update verification not configured")
		return
	}
	if ch := strings.TrimSpace(r.URL.Query().Get("channel")); ch != "" {
		if len(ch) > 32 {
			writeError(w, http.StatusBadRequest, "invalid channel")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"channel": ch, "status": s.updates.Status(ch)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": s.updates.Statuses()})
}

func (s *Server) handleUpdateObserve(w http.ResponseWriter, r *http.Request) {
	if s.updates == nil {
		writeError(w, http.StatusNotFound, "update verification not configured")
		return
	}
	env, ok := decodeUpdateEnvelope(w, r)
	if !ok {
		return
	}
	dec, err := s.updates.Observe(env)
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updateDecisionResponse(dec))
}

func (s *Server) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if s.updates == nil {
		writeError(w, http.StatusNotFound, "update verification not configured")
		return
	}
	env, ok := decodeUpdateEnvelope(w, r)
	if !ok {
		return
	}
	dec, err := s.updates.MarkInstalled(env)
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updateDecisionResponse(dec))
}

func (s *Server) applyCachePolicy(env governor.Envelope) {
	if s.cache == nil {
		return
	}
	_ = s.cache.SetLimits(env.Resources.Disk.MaxBytes, env.Resources.Disk.MaxFreePct)
	_, _ = s.cache.Enforce()
}

// routeLabelsFor computes daemon-derived labels for the actual route. Invalid
// label inputs or source errors fail closed to ordinary-donor/preview labels
// (Local remains local-private) rather than inheriting operator trust.
func (s *Server) routeLabelsFor(local, manifestSigned, attestationVerified bool, spotCheck string) rolecert.Labels {
	if s.routeLabels != nil {
		if labels, err := s.routeLabels.Labels(local, manifestSigned, attestationVerified, spotCheck); err == nil {
			return labels
		}
	}
	labels, err := rolecert.DeriveLabels(rolecert.LabelInput{
		Local:               local,
		ManifestSigned:      manifestSigned,
		AttestationVerified: attestationVerified,
		SpotCheck:           spotCheck,
	})
	if err != nil {
		// Only fixed daemon constants are passed here; fail closed if a bug
		// ever supplies an invalid spot-check value.
		labels, _ = rolecert.DeriveLabels(rolecert.LabelInput{Local: local, ManifestSigned: manifestSigned})
	}
	return labels
}

// handleActivity returns metadata-only local activity entries newest first.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > activity.DefaultMaxEvents {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	events := []activity.Event{}
	if s.activity != nil {
		events = s.activity.List(limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) powerState() *hardware.PowerState {
	if s.power == nil {
		return nil
	}
	st := s.power.State()
	return &st
}

// handlePowerPut takes the supervisor's reading of the power source
// ({"onBattery": true|false}). The supervisor runs outside the daemon's
// sandbox, where the OS can always be asked, and re-reports at least every
// PowerReportTTL. Unknown power state counts as on battery.
func (s *Server) handlePowerPut(w http.ResponseWriter, r *http.Request) {
	if s.power == nil {
		writeError(w, http.StatusNotFound, "power reports not enabled")
		return
	}
	var req struct {
		OnBattery *bool `json:"onBattery"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.OnBattery == nil {
		writeError(w, http.StatusBadRequest, `body must be {"onBattery": true|false}`)
		return
	}
	s.power.Report(*req.OnBattery)
	writeJSON(w, http.StatusOK, s.power.State())
}

func (s *Server) idleState() *hardware.IdleState {
	if s.idle == nil {
		return nil
	}
	st := s.idle.State()
	return &st
}

// handleIdlePut takes the supervisor's measurement of how long the user has
// been idle ({"idleSeconds": N}). The supervisor runs outside the daemon's
// sandbox, where the desktop session can be asked; it re-reports at least
// every IdleReportTTL. It only affects idle-only seeding, inside the caps.
func (s *Server) handleIdlePut(w http.ResponseWriter, r *http.Request) {
	if s.idle == nil {
		writeError(w, http.StatusNotFound, "idle reports not enabled")
		return
	}
	var req struct {
		IdleSeconds *int64 `json:"idleSeconds"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.IdleSeconds == nil || *req.IdleSeconds < 0 || *req.IdleSeconds > 365*24*3600 {
		writeError(w, http.StatusBadRequest, `body must be {"idleSeconds": N} with 0 <= N <= one year`)
		return
	}
	s.idle.Report(time.Duration(*req.IdleSeconds) * time.Second)
	writeJSON(w, http.StatusOK, s.idle.State())
}

const (
	maxProxyRequestBody  = 64 << 10
	maxProxyResponseBody = 4 << 20
)

func validRequestID(id string) bool {
	if len(id) < 1 || len(id) > 80 {
		return false
	}
	for _, c := range id {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func (s *Server) proxyRequests(w http.ResponseWriter, r *http.Request, method, path string, query url.Values) {
	if s.requestsBase == nil {
		writeError(w, http.StatusServiceUnavailable, "request board not configured")
		return
	}
	target := *s.requestsBase
	target.Path = strings.TrimRight(s.requestsBase.Path, "/") + path
	target.RawQuery = query.Encode()
	var body io.Reader
	if method == http.MethodPost {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxProxyRequestBody+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read request body")
			return
		}
		if len(raw) > maxProxyRequestBody {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		body = bytes.NewReader(raw)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), method, target.String(), body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "request board unavailable")
		return
	}
	upReq.Header.Set("Accept", "application/json")
	if body != nil {
		upReq.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.requestsHTTP.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "request board unavailable")
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyResponseBody+1))
	if err != nil || len(raw) > maxProxyResponseBody {
		writeError(w, http.StatusBadGateway, "request board response invalid")
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

func (s *Server) handleRequestsList(w http.ResponseWriter, r *http.Request) {
	s.proxyRequests(w, r, http.MethodGet, "/v0/requests", r.URL.Query())
}

func (s *Server) handleRequestsCreate(w http.ResponseWriter, r *http.Request) {
	s.proxyRequests(w, r, http.MethodPost, "/v0/requests", nil)
}

func (s *Server) handleRequestGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRequestID(id) {
		writeError(w, http.StatusBadRequest, "invalid request id")
		return
	}
	s.proxyRequests(w, r, http.MethodGet, "/v0/requests/"+url.PathEscape(id), nil)
}

func (s *Server) handleRequestVote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRequestID(id) {
		writeError(w, http.StatusBadRequest, "invalid request id")
		return
	}
	s.proxyRequests(w, r, http.MethodPost, "/v0/requests/"+url.PathEscape(id)+"/vote", nil)
}

func (s *Server) handleRequestReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRequestID(id) {
		writeError(w, http.StatusBadRequest, "invalid request id")
		return
	}
	s.proxyRequests(w, r, http.MethodPost, "/v0/requests/"+url.PathEscape(id)+"/report", nil)
}

// handleSharedReport forwards a metadata-only Shared mode answer abuse report
// to the requests board. The board rejects prompt/reply fields and keeps
// reports private to maintainers.
func (s *Server) handleSharedReport(w http.ResponseWriter, r *http.Request) {
	if !s.sharedInference {
		writeError(w, http.StatusNotFound, "shared inference not enabled")
		return
	}
	s.proxyRequests(w, r, http.MethodPost, "/v0/answers/report", nil)
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	views := make([]ModelView, 0, len(s.catalog))
	for _, e := range s.catalog {
		v := s.modelView(e)
		if e.Retired && !v.Downloaded && v.Job == nil && (s.downloads == nil || !s.downloads.HasFiles(e.ID)) {
			continue
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	e, ok := s.entries[id]
	if !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	writeJSON(w, http.StatusOK, s.modelView(e))
}

func (s *Server) handleDownloadStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.entries[id]; !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if s.downloads == nil {
		writeError(w, http.StatusServiceUnavailable, "downloader unavailable")
		return
	}
	// Draft-first start applies unless the caller opts out with ?draft=0.
	if r.URL.Query().Get("draft") != "0" {
		resp, ok, err := s.startProgressive(id)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if ok {
			writeJSON(w, http.StatusAccepted, resp)
			return
		}
	} else {
		s.stopProgressive(id, true)
	}
	job, err := s.downloads.Start(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, downloadStartResponse{Job: job})
}

func (s *Server) handleDownloadPause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.downloads == nil {
		writeError(w, http.StatusServiceUnavailable, "downloader unavailable")
		return
	}
	s.stopProgressive(id, false)
	job, err := s.downloads.Pause(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleDownloadCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.downloads == nil {
		writeError(w, http.StatusServiceUnavailable, "downloader unavailable")
		return
	}
	s.stopProgressive(id, true)
	if err := s.downloads.Cancel(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleModelDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.entries[id]; !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if s.downloads == nil {
		writeError(w, http.StatusServiceUnavailable, "downloader unavailable")
		return
	}
	s.stopProgressive(id, true)
	if err := s.downloads.RemoveLocal(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDownloads(w http.ResponseWriter, r *http.Request) {
	jobs := []download.Job{}
	if s.downloads != nil {
		jobs = s.downloads.Jobs()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":    jobs,
		"library": s.store.LocalModels(),
	})
}

func writeGovernorError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, governor.ErrNativeApprovalRequired), errors.Is(err, store.ErrCapRaise):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, governor.ErrGovernorUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	if s.governorBackend != nil {
		env, err := s.governorBackend.Envelope()
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, store.DonationFromEnvelope(env, s.store.Donation().Paused))
		return
	}
	writeJSON(w, http.StatusOK, s.store.Donation())
}

func (s *Server) applyEnvelopeHook(env governor.Envelope) {
	s.applyCachePolicy(env)
	settings := s.store.Donation()
	if s.governorBackend != nil {
		settings = store.DonationFromEnvelope(env, s.store.Donation().Paused)
	}
	if hook, ok := s.seeding.(EnvelopeHook); ok {
		hook.ApplyGovernorEnvelope(env, settings)
		return
	}
	if s.seeding != nil {
		s.seeding.ApplySettings(settings)
	}
}

func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	var next store.DonationSettings
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		writeError(w, http.StatusBadRequest, "bad settings JSON")
		return
	}
	if s.governorBackend != nil {
		cur, err := s.governorBackend.Envelope()
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		reqEnv, err := store.EnvelopeForDonationUpdate(cur, next)
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		updated, err := s.governorBackend.UpdateUI(reqEnv)
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		paused := updated.Active() && next.Paused
		mirrorErr := s.store.MirrorGovernorEnvelope(updated, paused)
		s.applyEnvelopeHook(updated)
		if mirrorErr != nil {
			writeError(w, http.StatusInternalServerError, mirrorErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, s.store.Donation())
		return
	}
	updated, err := s.store.UpdateDonation(next)
	if err != nil {
		if errors.Is(err, store.ErrCapRaise) || errors.Is(err, governor.ErrNativeApprovalRequired) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.applyEnvelopeHook(s.store.GovernorEnvelope())
	writeJSON(w, http.StatusOK, updated)
}

func decodeGovernorEnvelope(w http.ResponseWriter, r *http.Request) (governor.Envelope, bool) {
	var env governor.Envelope
	body := http.MaxBytesReader(w, r.Body, 32<<10)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		writeError(w, http.StatusBadRequest, "bad governor envelope JSON")
		return governor.Envelope{}, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad governor envelope JSON")
		return governor.Envelope{}, false
	}
	return env, true
}

func (s *Server) handleGovernorGet(w http.ResponseWriter, r *http.Request) {
	if s.governorBackend != nil {
		env, err := s.governorBackend.Envelope()
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, env)
		return
	}
	writeJSON(w, http.StatusOK, s.store.GovernorEnvelope())
}

// handleGovernorPut is the lower-only UI/API update path. Raising caps,
// enabling Shared mode/resources or weakening guards is rejected and persists
// nothing; the native approval endpoint is required for those transitions.
func (s *Server) handleGovernorPut(w http.ResponseWriter, r *http.Request) {
	next, ok := decodeGovernorEnvelope(w, r)
	if !ok {
		return
	}
	if s.governorBackend != nil {
		updated, err := s.governorBackend.UpdateUI(next)
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		mirrorErr := s.store.MirrorGovernorEnvelope(updated, s.store.Donation().Paused)
		s.applyEnvelopeHook(updated)
		if mirrorErr != nil {
			writeError(w, http.StatusInternalServerError, mirrorErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
		return
	}
	updated, err := s.store.UpdateGovernorEnvelopeUI(next)
	if err != nil {
		if errors.Is(err, governor.ErrNativeApprovalRequired) || errors.Is(err, store.ErrCapRaise) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.applyEnvelopeHook(updated)
	writeJSON(w, http.StatusOK, updated)
}

// handleGovernorNativePut is the governor-owned native approval path for
// raises/enabling Shared work. It requires the separate native approval token
// header (held by the native shell/dialog, not the webview); missing/wrong
// approval fails closed.
func (s *Server) handleGovernorNativePut(w http.ResponseWriter, r *http.Request) {
	if s.governorBackend != nil {
		got := r.Header.Get("X-QM-Native-Approval")
		if got == "" {
			writeError(w, http.StatusForbidden, "native approval required")
			return
		}
		next, ok := decodeGovernorEnvelope(w, r)
		if !ok {
			return
		}
		updated, err := s.governorBackend.UpdateNative(next, got)
		if err != nil {
			writeGovernorError(w, err)
			return
		}
		mirrorErr := s.store.MirrorGovernorEnvelope(updated, s.store.Donation().Paused)
		s.applyEnvelopeHook(updated)
		if mirrorErr != nil {
			writeError(w, http.StatusInternalServerError, mirrorErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
		return
	}
	if s.nativeToken == "" {
		writeError(w, http.StatusNotFound, "native approval unavailable")
		return
	}
	got := r.Header.Get("X-QM-Native-Approval")
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.nativeToken)) != 1 {
		writeError(w, http.StatusForbidden, "native approval required")
		return
	}
	next, ok := decodeGovernorEnvelope(w, r)
	if !ok {
		return
	}
	updated, err := s.store.UpdateGovernorEnvelopeNative(next)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.applyEnvelopeHook(updated)
	writeJSON(w, http.StatusOK, updated)
}

// Limits of one Local chat request. The executor leaves out what does not fit
// the model's context.
const (
	maxChatMessages = 1000
	maxChatBytes    = 768 << 10
)

type chatRequest struct {
	Messages    []infer.Message `json:"messages"`
	MaxTokens   uint64          `json:"maxTokens,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
}

type limitedChatExecutor interface {
	ChatLimited(ctx context.Context, modelID, modelPath string, messages []infer.Message, sampling *catalog.Sampling, notices infer.Notices, maxTokens uint64, onDelta func(string) error) error
}

type embeddingsRequest struct {
	Input    []string `json:"input"`
	Truncate bool     `json:"truncate"`
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry, ok := s.entries[id]
	if !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if s.executor == nil {
		writeError(w, http.StatusServiceUnavailable, "executor unavailable")
		return
	}
	local, ok := s.store.LocalModel(id)
	if !ok {
		writeError(w, http.StatusConflict, "model is not downloaded")
		return
	}
	if _, err := os.Stat(local.Path); err != nil {
		writeError(w, http.StatusConflict, "model is missing")
		return
	}
	body := http.MaxBytesReader(w, r.Body, 1<<20)
	var req embeddingsRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad embeddings JSON")
		return
	}
	if len(req.Input) == 0 || len(req.Input) > 32 {
		writeError(w, http.StatusBadRequest, "input must be 1..32 texts")
		return
	}
	total := 0
	for _, text := range req.Input {
		if strings.TrimSpace(text) == "" {
			writeError(w, http.StatusBadRequest, "empty input text")
			return
		}
		total += len(text)
	}
	if total > 256<<10 {
		writeError(w, http.StatusBadRequest, "input too large")
		return
	}
	if err := s.validateLocalModel(local.Path); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "model failed GGUF validation: "+err.Error())
		return
	}
	pool := entry.Manifest.Model.Pooling
	if pool == "" {
		pool = "last"
	}
	maxSeq := entry.Manifest.Model.MaxSeqLen
	res, err := s.executor.Embed(r.Context(), infer.EmbedRequest{
		ModelID: id, ModelPath: local.Path,
		Texts: req.Input, Pooling: pool,
		MaxSeqLen: maxSeq, Truncate: req.Truncate,
		Normalize: entry.Manifest.Model.Normalize,
	})
	if err != nil {
		// Overlong input without truncate is a client error.
		if strings.Contains(err.Error(), "max_seq_len") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Metadata only in the response header size; never log vectors (08).
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":    id,
		"dim":      res.Dim,
		"pooling":  res.Pooling,
		"vectors":  res.Vectors,
		"truncate": req.Truncate,
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry, ok := s.entries[id]
	if !ok {
		writeError(w, http.StatusNotFound, "model not found")
		return
	}
	if s.executor == nil {
		writeError(w, http.StatusServiceUnavailable, "executor unavailable")
		return
	}
	// Answer on the full model when local, else on its draft while a
	// draft-first download is pending. The stream says which model answered.
	answerID := id
	local, ok := s.store.LocalModel(id)
	if ok {
		if _, err := os.Stat(local.Path); err != nil {
			ok = false
		}
	}
	usedDraft := false
	if !ok {
		draftID, dlm, dok := s.progressiveDraftReady(id)
		if !dok {
			if _, had := s.store.LocalModel(id); had {
				writeError(w, http.StatusConflict, "model file is missing")
			} else {
				writeError(w, http.StatusConflict, "model is not downloaded")
			}
			return
		}
		answerID, local, usedDraft = draftID, dlm, true
		entry = s.entries[draftID]
	}
	body := http.MaxBytesReader(w, r.Body, 1<<20)
	var req chatRequest
	dec := json.NewDecoder(body)
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad chat JSON")
		return
	}
	if len(req.Messages) == 0 || len(req.Messages) > maxChatMessages {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("messages must be 1..%d", maxChatMessages))
		return
	}
	total := 0
	for _, m := range req.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			writeError(w, http.StatusBadRequest, "invalid message role")
			return
		}
		if strings.TrimSpace(m.Content) == "" {
			writeError(w, http.StatusBadRequest, "empty message content")
			return
		}
		total += len(m.Content)
	}
	if total > maxChatBytes {
		writeError(w, http.StatusBadRequest, "messages too large")
		return
	}
	if req.MaxTokens > 1<<20 {
		writeError(w, http.StatusBadRequest, "maxTokens too large")
		return
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		writeError(w, http.StatusBadRequest, "temperature must be between 0 and 2")
		return
	}
	if err := s.validateLocalModel(local.Path); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "model failed GGUF validation: "+err.Error())
		return
	}
	limited, canLimit := s.executor.(limitedChatExecutor)
	if req.MaxTokens > 0 && !canLimit {
		writeError(w, http.StatusNotImplemented, "maxTokens is not supported by this executor")
		return
	}
	sampling := s.entries[answerID].Sampling
	if req.Temperature != nil {
		if sampling == nil {
			writeError(w, http.StatusBadRequest, "model has no sampling advice to adjust")
			return
		}
		cp := *sampling
		cp.Temperature = *req.Temperature
		sampling = &cp
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var writeMu sync.Mutex
	send := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	// The daemon decides the route trust label; the UI never supplies it.
	labels := s.routeLabelsFor(true, entry.Signed, false, rolecert.SpotCheckNone)
	if err := send(map[string]any{"labels": labels}); err != nil {
		return
	}
	if err := send(map[string]any{"answeredBy": map[string]any{
		"modelId": answerID, "name": entry.Name, "draft": usedDraft, "forModelId": id,
	}}); err != nil {
		return
	}
	notices := infer.Notices{
		Thinking:  func() error { return send(map[string]bool{"thinking": true}) },
		Shortened: func() error { return send(map[string]bool{"shortened": true}) },
	}
	onDelta := func(delta string) error {
		return send(map[string]string{"delta": delta})
	}
	var err error
	if req.MaxTokens > 0 {
		err = limited.ChatLimited(r.Context(), answerID, local.Path, req.Messages, sampling, notices, req.MaxTokens, onDelta)
	} else {
		err = s.executor.Chat(r.Context(), answerID, local.Path, req.Messages, sampling, notices, onDelta)
	}
	if err != nil {
		_ = send(map[string]string{"error": err.Error()})
		return
	}
	writeMu.Lock()
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	writeMu.Unlock()
}
