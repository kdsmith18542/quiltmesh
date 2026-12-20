// Package warmroute implements Phase 3 warm-route planning and short-lived
// route caching primitives from 09-shared-inference-routing.md §3/§9: warm
// routes are hints only, every entry requires a valid relay-only path and
// unexpired lease/TTL, whole-model plans pick one fitting donor, pipeline
// plans assign distinct donors and never reuse a donor for adjacent stages,
// and cached plans are rechecked/dropped on expiry or route errors.
package warmroute

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"math"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

const (
	ModeWhole    = "whole"
	ModePipeline = "pipeline"

	DefaultCacheTTL = 2 * time.Minute
	DefaultMaxCache = 128
	MaxStages       = 64
)

var (
	ErrInvalidRequest = errors.New("warmroute: invalid plan request")
	ErrInvalidRoute   = errors.New("warmroute: invalid route entry")
	ErrNoRoute        = errors.New("warmroute: no eligible relay-only route")
	ErrInvalidPlan    = errors.New("warmroute: invalid plan")
	ErrPlanExpired    = errors.New("warmroute: cached plan expired")
	ErrCacheFull      = errors.New("warmroute: route cache full")
	ErrNotFound       = errors.New("warmroute: route plan not found")
)

var (
	manRE     = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	stageRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	capsRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
)

// StageRequirement is caller-side placement/memory/context constraints for
// one requested whole-model or pipeline stage.
type StageRequirement struct {
	ID          string `json:"id"`
	MemoryBytes uint64 `json:"memoryBytes"`
	ContextLen  uint32 `json:"contextLen"`
	Batch       uint64 `json:"batch"`
}

// PlanRequest describes the signed model and stages to place.
type PlanRequest struct {
	Manifest string             `json:"manifest"`
	Mode     string             `json:"mode"`
	Stages   []StageRequirement `json:"stages"`
	// Edges lists adjacent stage pairs that must not share a donor.
	Edges [][2]string `json:"edges,omitempty"`
	// MinBandwidthMbps optionally filters low-bandwidth donors.
	MinBandwidthMbps float64 `json:"minBandwidthMbps,omitempty"`
	MaxRTTMs         uint64  `json:"maxRttMs,omitempty"`
}

// RouteEntry is one donor/stage availability hint. It contains coarse
// metadata only (no hardware fingerprint or prompt content).
type RouteEntry struct {
	Manifest           string    `json:"manifest"`
	DonorID            string    `json:"donorId"`
	RelayURL           string    `json:"relayUrl"`
	RelayTicket        string    `json:"relayTicket"`
	SessionID          string    `json:"sessionId,omitempty"`
	CapsClass          string    `json:"capsClass,omitempty"`
	Direct             bool      `json:"direct,omitempty"`
	Stage              string    `json:"stage"`
	Loaded             bool      `json:"loaded,omitempty"`
	MemoryBytes        uint64    `json:"memoryBytes"`
	ContextMax         uint32    `json:"contextMax"`
	MaxBatch           uint64    `json:"maxBatch"`
	RTTMs              uint64    `json:"rttMs,omitempty"`
	BandwidthMbps      float64   `json:"bandwidthMbps,omitempty"`
	QueuePosition      uint64    `json:"queuePosition,omitempty"`
	LeaseExpires       time.Time `json:"leaseExpires"`
	ExpiresAt          time.Time `json:"expiresAt"`
	OperatorCert       string    `json:"operatorCert,omitempty"`
	OperatorPossession string    `json:"operatorPossession,omitempty"`
}

// SelectedRoute is the chosen entry for one stage or whole-model request.
type SelectedRoute struct {
	Stage string     `json:"stage"`
	Entry RouteEntry `json:"entry"`
}

// Plan is a requester-owned warm-route hint with expiry.
type Plan struct {
	Manifest  string          `json:"manifest"`
	Mode      string          `json:"mode"`
	Routes    []SelectedRoute `json:"routes"`
	CreatedAt time.Time       `json:"createdAt"`
	ExpiresAt time.Time       `json:"expiresAt"`
}

func validateRelay(entry RouteEntry) error {
	if err := relaywire.RequireRelayOnly(relaywire.Path{
		RelayURL: entry.RelayURL, RelayTicket: entry.RelayTicket, Direct: entry.Direct,
	}); err != nil {
		return ErrInvalidRoute
	}
	if entry.SessionID != "" && !sessionRE.MatchString(entry.SessionID) {
		return ErrInvalidRoute
	}
	if entry.CapsClass != "" && !capsRE.MatchString(entry.CapsClass) {
		return ErrInvalidRoute
	}
	if (entry.OperatorCert == "") != (entry.OperatorPossession == "") {
		return ErrInvalidRoute
	}
	if entry.OperatorCert != "" {
		cert, err := base64.StdEncoding.DecodeString(entry.OperatorCert)
		if err != nil || len(cert) == 0 || len(cert) > 32<<10 {
			return ErrInvalidRoute
		}
		sig, err := base64.StdEncoding.DecodeString(entry.OperatorPossession)
		if err != nil || len(sig) != ed25519.SignatureSize {
			return ErrInvalidRoute
		}
	}
	return nil
}

func validateRequest(req PlanRequest) error {
	if !manRE.MatchString(req.Manifest) || (req.Mode != ModeWhole && req.Mode != ModePipeline) {
		return ErrInvalidRequest
	}
	if len(req.Stages) == 0 || len(req.Stages) > MaxStages {
		return ErrInvalidRequest
	}
	if req.MinBandwidthMbps < 0 || math.IsNaN(req.MinBandwidthMbps) || math.IsInf(req.MinBandwidthMbps, 0) {
		return ErrInvalidRequest
	}
	seen := map[string]bool{}
	for _, st := range req.Stages {
		if !stageRE.MatchString(st.ID) || seen[st.ID] {
			return ErrInvalidRequest
		}
		seen[st.ID] = true
	}
	if req.Mode == ModeWhole && len(req.Stages) != 1 {
		return ErrInvalidRequest
	}
	for _, e := range req.Edges {
		if !seen[e[0]] || !seen[e[1]] || e[0] == e[1] {
			return ErrInvalidRequest
		}
	}
	return nil
}

func entryEligible(req PlanRequest, st StageRequirement, entry RouteEntry, now time.Time) bool {
	if entry.Manifest != req.Manifest || entry.Stage != st.ID {
		return false
	}
	if _, err := identity.ParseNodeID(entry.DonorID); err != nil {
		return false
	}
	if validateRelay(entry) != nil {
		return false
	}
	if now.IsZero() || !entry.LeaseExpires.After(now) || !entry.ExpiresAt.After(now) {
		return false
	}
	if entry.MemoryBytes < st.MemoryBytes || entry.ContextMax < st.ContextLen || entry.MaxBatch < st.Batch {
		return false
	}
	if entry.BandwidthMbps < req.MinBandwidthMbps || (req.MaxRTTMs > 0 && entry.RTTMs > req.MaxRTTMs) {
		return false
	}
	return true
}

// Build selects a fitting relay-only route plan for req at now. Pipeline
// placement assigns one donor per stage, requires distinct donors and forbids
// sharing a donor across any listed adjacent stage edge.
func Build(req PlanRequest, entries []RouteEntry, now time.Time) (Plan, error) {
	if err := validateRequest(req); err != nil {
		return Plan{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	byStage := make(map[string][]RouteEntry, len(req.Stages))
	for _, e := range entries {
		byStage[e.Stage] = append(byStage[e.Stage], e)
	}
	for i := range req.Stages {
		st := req.Stages[i]
		cands := byStage[st.ID]
		filtered := cands[:0]
		for _, e := range cands {
			if entryEligible(req, st, e, now) {
				filtered = append(filtered, e)
			}
		}
		byStage[st.ID] = filtered
		if len(filtered) == 0 {
			return Plan{}, ErrNoRoute
		}
		sort.Slice(filtered, func(a, b int) bool {
			ea, eb := filtered[a], filtered[b]
			if ea.Loaded != eb.Loaded {
				return ea.Loaded
			}
			if ea.QueuePosition != eb.QueuePosition {
				return ea.QueuePosition < eb.QueuePosition
			}
			if ea.RTTMs != eb.RTTMs {
				return ea.RTTMs < eb.RTTMs
			}
			if ea.BandwidthMbps != eb.BandwidthMbps {
				return ea.BandwidthMbps > eb.BandwidthMbps
			}
			return ea.DonorID < eb.DonorID
		})
	}
	adjacent := map[string]map[string]bool{}
	for _, edge := range req.Edges {
		if adjacent[edge[0]] == nil {
			adjacent[edge[0]] = map[string]bool{}
		}
		if adjacent[edge[1]] == nil {
			adjacent[edge[1]] = map[string]bool{}
		}
		adjacent[edge[0]][edge[1]] = true
		adjacent[edge[1]][edge[0]] = true
	}
	chosen := make(map[string]RouteEntry, len(req.Stages))
	usedDonor := map[string]string{}
	var pick func(i int) bool
	pick = func(i int) bool {
		if i == len(req.Stages) {
			return true
		}
		st := req.Stages[i]
		for _, cand := range byStage[st.ID] {
			if prev, used := usedDonor[cand.DonorID]; used && prev != "" {
				continue
			}
			if req.Mode == ModePipeline {
				conflict := false
				for otherStage := range adjacent[st.ID] {
					if other, ok := chosen[otherStage]; ok && other.DonorID == cand.DonorID {
						conflict = true
						break
					}
				}
				if conflict {
					continue
				}
			}
			chosen[st.ID] = cand
			usedDonor[cand.DonorID] = st.ID
			if pick(i + 1) {
				return true
			}
			delete(chosen, st.ID)
			delete(usedDonor, cand.DonorID)
		}
		return false
	}
	if !pick(0) {
		return Plan{}, ErrNoRoute
	}
	routes := make([]SelectedRoute, 0, len(req.Stages))
	expires := now.Add(DefaultCacheTTL)
	for _, st := range req.Stages {
		e := chosen[st.ID]
		routes = append(routes, SelectedRoute{Stage: st.ID, Entry: cloneEntry(e)})
		if e.ExpiresAt.Before(expires) {
			expires = e.ExpiresAt
		}
		if e.LeaseExpires.Before(expires) {
			expires = e.LeaseExpires
		}
	}
	if !expires.After(now) {
		return Plan{}, ErrNoRoute
	}
	plan := Plan{Manifest: req.Manifest, Mode: req.Mode, Routes: routes, CreatedAt: now, ExpiresAt: expires.UTC()}
	if err := plan.Recheck(now); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Replan builds a replacement warm-route plan after churn. Failed donors are
// excluded globally; donors previously assigned to failedStages are also
// excluded from the previous plan. The caller's previous plan is only used for
// that stage-to-donor mapping and may already be expired.
func Replan(prev *Plan, req PlanRequest, entries []RouteEntry, failedStages, failedDonors []string, now time.Time) (Plan, error) {
	if err := validateRequest(req); err != nil {
		return Plan{}, err
	}
	if prev != nil {
		if !manRE.MatchString(prev.Manifest) || prev.Manifest != req.Manifest || prev.Mode != req.Mode ||
			(prev.Mode != ModeWhole && prev.Mode != ModePipeline) {
			return Plan{}, ErrInvalidPlan
		}
	}
	excluded := map[string]bool{}
	for _, donor := range failedDonors {
		if _, err := identity.ParseNodeID(donor); err != nil {
			return Plan{}, ErrInvalidRequest
		}
		excluded[donor] = true
	}
	failedStageSet := map[string]bool{}
	for _, stage := range failedStages {
		if !stageRE.MatchString(stage) {
			return Plan{}, ErrInvalidRequest
		}
		failedStageSet[stage] = true
	}
	if prev != nil {
		for _, r := range prev.Routes {
			if failedStageSet[r.Stage] {
				if _, err := identity.ParseNodeID(r.Entry.DonorID); err != nil {
					return Plan{}, ErrInvalidPlan
				}
				excluded[r.Entry.DonorID] = true
			}
		}
	}
	filtered := make([]RouteEntry, 0, len(entries))
	for _, e := range entries {
		if !excluded[e.DonorID] {
			filtered = append(filtered, e)
		}
	}
	return Build(req, filtered, now)
}

func cloneEntry(e RouteEntry) RouteEntry { return e }

// Recheck revalidates a cached plan at now: expiry, relay-only paths, lease
// validity, unique/staged routes and no duplicate donors.
func (p Plan) Recheck(now time.Time) error {
	if !manRE.MatchString(p.Manifest) || (p.Mode != ModeWhole && p.Mode != ModePipeline) || len(p.Routes) == 0 {
		return ErrInvalidPlan
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if !p.ExpiresAt.After(now) {
		return ErrPlanExpired
	}
	if p.Mode == ModeWhole && len(p.Routes) != 1 {
		return ErrInvalidPlan
	}
	seenDonor := map[string]bool{}
	seenStage := map[string]bool{}
	for _, r := range p.Routes {
		if r.Entry.Manifest != p.Manifest || !stageRE.MatchString(r.Stage) || r.Entry.Stage != r.Stage {
			return ErrInvalidPlan
		}
		if p.Mode == ModeWhole && r.Stage != "" {
			// Whole-model stage id may be non-empty caller label, but all
			// routes still carry the manifest; allow label only when unique.
		}
		if seenStage[r.Stage] {
			return ErrInvalidPlan
		}
		seenStage[r.Stage] = true
		if _, err := identity.ParseNodeID(r.Entry.DonorID); err != nil {
			return ErrInvalidPlan
		}
		if validateRelay(r.Entry) != nil {
			return ErrInvalidPlan
		}
		if !r.Entry.LeaseExpires.After(now) || !r.Entry.ExpiresAt.After(now) {
			return ErrPlanExpired
		}
		if seenDonor[r.Entry.DonorID] {
			return ErrInvalidPlan
		}
		seenDonor[r.Entry.DonorID] = true
	}
	return nil
}

// Cache stores short-lived warm-route hints keyed by manifest+mode.
type Cache struct {
	mu      sync.Mutex
	now     func() time.Time
	max     int
	maxTTL  time.Duration
	entries map[string]Plan
}

type CacheConfig struct {
	Now    func() time.Time
	Max    int
	MaxTTL time.Duration
}

func NewCache(cfg CacheConfig) *Cache {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	max := cfg.Max
	if max <= 0 {
		max = DefaultMaxCache
	}
	ttl := cfg.MaxTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Cache{now: now, max: max, maxTTL: ttl, entries: map[string]Plan{}}
}

func cacheKey(manifest, mode string) string { return manifest + "\x00" + mode }

// Put validates and stores a plan, clamping its expiry to MaxTTL.
func (c *Cache) Put(plan Plan) error {
	if c == nil {
		return ErrInvalidPlan
	}
	now := c.now().UTC()
	plan = clonePlan(plan)
	maxExpiry := now.Add(c.maxTTL)
	if plan.ExpiresAt.IsZero() || plan.ExpiresAt.After(maxExpiry) {
		plan.ExpiresAt = maxExpiry
	}
	if err := plan.Recheck(now); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cacheKey(plan.Manifest, plan.Mode)
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.max {
		for k, p := range c.entries {
			if !p.ExpiresAt.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.max {
			return ErrCacheFull
		}
	}
	c.entries[key] = plan
	return nil
}

func clonePlan(p Plan) Plan {
	out := p
	out.Routes = make([]SelectedRoute, len(p.Routes))
	for i, r := range p.Routes {
		out.Routes[i] = SelectedRoute{Stage: r.Stage, Entry: cloneEntry(r.Entry)}
	}
	return out
}

// Get returns an unexpired cached plan that still passes Recheck at now.
func (c *Cache) Get(manifest, mode string) (Plan, error) {
	if c == nil {
		return Plan{}, ErrNotFound
	}
	now := c.now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cacheKey(manifest, mode)
	plan, ok := c.entries[key]
	if !ok {
		return Plan{}, ErrNotFound
	}
	if err := plan.Recheck(now); err != nil {
		delete(c.entries, key)
		return Plan{}, err
	}
	return clonePlan(plan), nil
}

// Drop removes one cached route plan.
func (c *Cache) Drop(manifest, mode string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cacheKey(manifest, mode)
	if _, ok := c.entries[key]; !ok {
		return false
	}
	delete(c.entries, key)
	return true
}

// DropOnError invalidates a cached plan when a donor/stage fails or a lease
// expires so the caller re-plans affected stages. It reports whether a plan
// was dropped.
func (c *Cache) DropOnError(manifest, mode string) bool {
	return c.Drop(manifest, mode)
}

// Replan discards the cached plan (if present), rebuilds with failed donors and
// previous donors of failed stages excluded, and stores the replacement. On
// failure the stale cached plan is dropped so the caller never retries a known
// failed route.
func (c *Cache) Replan(req PlanRequest, entries []RouteEntry, failedStages, failedDonors []string) (Plan, error) {
	if c == nil {
		return Plan{}, ErrInvalidPlan
	}
	if err := validateRequest(req); err != nil {
		return Plan{}, err
	}
	key := cacheKey(req.Manifest, req.Mode)
	c.mu.Lock()
	prev, ok := c.entries[key]
	if ok {
		delete(c.entries, key)
	}
	c.mu.Unlock()
	var prevPtr *Plan
	if ok {
		p := clonePlan(prev)
		prevPtr = &p
	}
	plan, err := Replan(prevPtr, req, entries, failedStages, failedDonors, c.now().UTC())
	if err != nil {
		return Plan{}, err
	}
	if err := c.Put(plan); err != nil {
		return Plan{}, err
	}
	return clonePlan(plan), nil
}

// Sweep removes all expired plans and returns the remaining count.
func (c *Cache) Sweep() int {
	if c == nil {
		return 0
	}
	now := c.now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, p := range c.entries {
		if !p.ExpiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	return len(c.entries)
}

// Len returns cached plan count (including expired entries until swept).
func (c *Cache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
