package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const (
	sharedRouteTick    = 500 * time.Millisecond
	sharedRouteTTL     = 45 * time.Second
	sharedRouteRefresh = 15 * time.Second
)

func randomDonorSessionID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "session-" + hex.EncodeToString(b[:]), nil
}

// sharedRouteAnnouncer publishes signed metadata-only warm-route hints for a
// configured Shared donor while Shared mode and its resource are enabled. It
// withdraws the hint immediately when the donor session ends or Shared mode is
// disabled. No prompt/request content is ever included.
type sharedRouteAnnouncer struct {
	plan        *sharedDonorPlan
	gov         governor.Controller
	nodeKey     ed25519.PrivateKey
	trackerURLs []string
	httpClient  *http.Client
	operator    *rolecert.RouteVerifier
	now         func() time.Time
	tick        time.Duration
	ttl         time.Duration
	refresh     time.Duration
}

func (a *sharedRouteAnnouncer) clock() time.Time {
	if a != nil && a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func (a *sharedRouteAnnouncer) routeTTL() time.Duration {
	if a.ttl > 0 {
		return a.ttl
	}
	return sharedRouteTTL
}

// sharedDonorMemoryAllowance is the memory a Shared donor may advertise and
// use on resource: the envelope limit, never more than 10% of this machine's
// own RAM/VRAM (25% on maintainer nodes, which are CPU-only).
func sharedDonorMemoryAllowance(env governor.Envelope, resource governor.ResourceKind) (uint64, bool) {
	if !env.SharedMode {
		return 0, false
	}
	switch resource {
	case governor.ResourceCPU:
		if !env.Resources.CPU.Enabled || !env.Resources.RAM.Enabled || env.Resources.RAM.MaxBytes == 0 {
			return 0, false
		}
	case governor.ResourceGPU:
		if !env.Resources.GPU.Enabled || env.Resources.GPU.VRAMBytes == 0 {
			return 0, false
		}
	default:
		return 0, false
	}
	ceiling := governor.MemoryCeiling(env, resource, governor.CurrentMachineMemory())
	if ceiling == 0 {
		return 0, false
	}
	return ceiling, true
}

// errWholeModelDonor is returned for a whole-model donor config on a
// volunteer node: volunteers donate only slices of a model, never a whole
// model (whole models run privately in Local mode).
var errWholeModelDonor = errors.New("volunteer Shared donors run model slices (pipeline stages) only; whole-model donating is limited to maintainer nodes")

// sharedDonorPlanAllowed reports whether plan may run under env: Shared mode
// and its resource are on, a whole-model plan is only on a maintainer node,
// and the plan's peak memory fits the memory allowance.
func sharedDonorPlanAllowed(env governor.Envelope, plan *sharedDonorPlan) bool {
	if plan == nil {
		return false
	}
	allowance, ok := sharedDonorMemoryAllowance(env, plan.Resource)
	if !ok {
		return false
	}
	if plan.Stage == "" && !env.Operator {
		return false
	}
	need := plan.peakMemoryBytes()
	return need > 0 && need <= allowance
}

func sharedDonorActive(env governor.Envelope, plan *sharedDonorPlan) bool {
	return sharedDonorPlanAllowed(env, plan)
}

func (a *sharedRouteAnnouncer) routeHint(env governor.Envelope, now time.Time) (tracker.RouteHint, bool) {
	if a == nil || a.plan == nil {
		return tracker.RouteHint{}, false
	}
	if !sharedDonorPlanAllowed(env, a.plan) {
		return tracker.RouteHint{}, false
	}
	memoryCap, ok := sharedDonorMemoryAllowance(env, a.plan.Resource)
	if !ok || a.plan.MaxContextTokens == 0 || a.plan.MaxBatchTokens == 0 {
		return tracker.RouteHint{}, false
	}
	capsClass := "cpu-small"
	if a.plan.Resource == governor.ResourceGPU {
		capsClass = "gpu-small"
	}
	ctxMax := a.plan.MaxContextTokens
	if ctxMax > math.MaxUint32 {
		ctxMax = math.MaxUint32
	}
	expires := now.Add(a.routeTTL()).UnixMilli()
	maxBatch := a.plan.MaxBatchTokens
	if maxBatch > (1 << 20) {
		maxBatch = 1 << 20
	}
	hint := tracker.RouteHint{
		Manifest: a.plan.Manifest, Stage: a.plan.routeStage(),
		RelayURL: a.plan.RelayURL, RelayTicket: a.plan.RelayTicket, SessionID: a.plan.SessionID,
		CapsClass: capsClass, Loaded: true, MemoryBytes: memoryCap,
		ContextMax: uint32(ctxMax), MaxBatch: maxBatch,
		LeaseExpiresMs: expires, ExpiresAtMs: expires,
	}
	if len(a.nodeKey) == ed25519.PrivateKeySize {
		hint.DonorID = identity.NodeID(a.nodeKey.Public().(ed25519.PublicKey))
		if a.operator != nil {
			if certEnv := a.operator.CertificateEnvelope(); certEnv != nil {
				if verified := a.operator.Verified(now); verified != nil && verified.NodeKeyID() == hint.DonorID {
					if rawCert, err := json.Marshal(certEnv); err == nil {
						if sig, err := rolecert.SignPossession(a.nodeKey, tracker.RoutePossessionContext(hint)); err == nil {
							hint.OperatorCert = base64.StdEncoding.EncodeToString(rawCert)
							hint.OperatorPossession = base64.StdEncoding.EncodeToString(sig)
						}
					}
				}
			}
		}
	}
	return hint, true
}

func (a *sharedRouteAnnouncer) announce(ctx context.Context, hint tracker.RouteHint, now time.Time) {
	if a == nil || len(a.nodeKey) != ed25519.PrivateKeySize {
		return
	}
	signed, err := tracker.SignRouteAnnounce(hint, a.nodeKey, now)
	if err != nil {
		return
	}
	for _, raw := range a.trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _ = tracker.NewClient(base, a.httpClient).AnnounceRoute(callCtx, signed)
		cancel()
	}
}

func (a *sharedRouteAnnouncer) withdraw(ctx context.Context, now time.Time) {
	if a == nil || a.plan == nil || len(a.nodeKey) != ed25519.PrivateKeySize {
		return
	}
	req, err := tracker.SignRouteWithdraw(a.plan.Manifest, a.plan.routeStage(), a.nodeKey, now)
	if err != nil {
		return
	}
	for _, raw := range a.trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = tracker.NewClient(base, a.httpClient).WithdrawRoute(callCtx, req)
		cancel()
	}
}

func (a *sharedRouteAnnouncer) run(ctx context.Context) {
	if a == nil || a.plan == nil || a.gov == nil || len(a.trackerURLs) == 0 {
		return
	}
	tick := a.tick
	if tick <= 0 {
		tick = sharedRouteTick
	}
	refresh := a.refresh
	if refresh <= 0 {
		refresh = sharedRouteRefresh
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	advertised := false
	var lastAnnounce time.Time
	doWithdraw := func() {
		if !advertised {
			return
		}
		wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		a.withdraw(wctx, a.clock())
		cancel()
		advertised = false
		lastAnnounce = time.Time{}
	}
	defer func() {
		if advertised {
			doWithdraw()
		}
	}()
	for {
		now := a.clock()
		hint, active := a.routeHint(a.gov.Envelope(), now)
		if active {
			if lastAnnounce.IsZero() || now.Sub(lastAnnounce) >= refresh {
				a.announce(ctx, hint, now)
				advertised = true
				lastAnnounce = now
			}
		} else {
			doWithdraw()
		}
		select {
		case <-ctx.Done():
			doWithdraw()
			return
		case <-ticker.C:
		}
	}
}
