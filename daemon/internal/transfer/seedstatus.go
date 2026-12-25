package transfer

import (
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// Seed status states reported to the app.
const (
	SeedStateOff      = "off"      // seeding or sharing is switched off
	SeedStateWaiting  = "waiting"  // switched on but nothing is being seeded; Reason says why
	SeedStateStarting = "starting" // a model's files are being prepared for seeding
	SeedStateSeeding  = "seeding"  // at least one model is being served to peers
)

// Seed status reasons (machine codes; the app words them).
const (
	SeedReasonSeedingOff       = "seeding_off"
	SeedReasonPaused           = "paused"
	SeedReasonNoHelper         = "no_transfer_helper"
	SeedReasonNoGovernor       = "no_governor"
	SeedReasonUploadCapZero    = "upload_cap_zero"
	SeedReasonUploadCapReached = "upload_cap_reached"
	SeedReasonNoLease          = "no_lease"
	SeedReasonNoModels         = "no_complete_models"
	SeedReasonNotShareable     = "license_not_shareable"
	SeedReasonSeedFailed       = "seed_failed"
)

// SeedStatus is a metadata-only summary of what the daemon is really
// seeding, for the app's Share & donate screen. It reflects actual seeds and
// tracker announces, not the settings alone.
type SeedStatus struct {
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	Seeding       int        `json:"seeding"`
	Starting      int        `json:"starting"`
	Trackers      int        `json:"trackers"`
	LastAnnounce  *time.Time `json:"lastAnnounce,omitempty"`
	AnnounceOK    bool       `json:"announceOk"`
	AnnounceError string     `json:"announceError,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	Reach         string     `json:"reach,omitempty"` // SeedReach*, while seeding
}

const maxStatusErrorLen = 200

func statusError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > maxStatusErrorLen {
		msg = msg[:maxStatusErrorLen] + "…"
	}
	return msg
}

func (s *Service) recordAnnounceLocked(err error) {
	s.lastAnnounceAt = s.now().UTC()
	s.lastAnnounceErr = statusError(err)
}

// SeedStatus reports real seeding state: active and starting seeds, the last
// tracker announce result, and when nothing is seeded, the first reason why.
func (s *Service) SeedStatus() SeedStatus {
	if s == nil {
		return SeedStatus{State: SeedStateOff, Reason: SeedReasonNoHelper}
	}
	// Count seedable local models before taking s.mu: the store has its own
	// lock and stat calls can be slow.
	complete, shareable := 0, 0
	if s.store != nil {
		for _, lm := range s.store.LocalModels() {
			e, ok := s.entries[lm.ID]
			if !ok || !fullFileSet(e, lm) || !localModelExists(lm) {
				continue
			}
			complete++
			if canSeed(e) {
				shareable++
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st := SeedStatus{Trackers: len(s.trackers), LastError: s.lastSeedErr}
	if !s.lastAnnounceAt.IsZero() {
		at := s.lastAnnounceAt
		st.LastAnnounce = &at
		st.AnnounceOK = s.lastAnnounceErr == ""
		st.AnnounceError = s.lastAnnounceErr
	}
	for _, seed := range s.seeds {
		if seed == nil {
			continue
		}
		if seed.pending {
			st.Starting++
		} else {
			st.Seeding++
			if st.Reach != SeedReachPublic {
				st.Reach = ticketReach(withExternalAddr(seed.ticket, s.sidecar.externalAddr()), s.sidecar != nil && s.sidecar.relayUp.Load())
			}
		}
	}
	if st.Reach == SeedReachHome && s.sidecar != nil && s.sidecar.behindNAT.Load() {
		st.Reach = SeedReachBlocked
	}
	switch {
	case !s.settings.Seeding:
		st.State, st.Reason = SeedStateOff, SeedReasonSeedingOff
	case s.settings.Paused:
		st.State, st.Reason = SeedStateOff, SeedReasonPaused
	case st.Seeding > 0:
		st.State = SeedStateSeeding
	case st.Starting > 0:
		st.State = SeedStateStarting
	default:
		st.State, st.Reason = SeedStateWaiting, s.seedHoldReasonLocked(complete, shareable)
	}
	return st
}

// seedHoldReasonLocked mirrors shouldSeedLocked's checks in order and then
// the per-model checks of startMissingSeeds.
func (s *Service) seedHoldReasonLocked(complete, shareable int) string {
	if s.sidecar == nil {
		return SeedReasonNoHelper
	}
	if s.gov == nil {
		return SeedReasonNoGovernor
	}
	if s.settings.UploadCapPct <= 0 {
		return SeedReasonUploadCapZero
	}
	s.refreshUploadLocked(s.now())
	if s.uploadCapReachedLocked() {
		return SeedReasonUploadCapReached
	}
	if s.leaseID == "" {
		// The lease is dropped whenever a check blocks sharing. Asking without
		// one runs the checks first, so it names the one that blocks.
		if _, reason := s.gov.NetworkWorkAllowed("", s.guardNow(), s.now()); reason != "" && reason != governor.DenyLeaseRequired {
			return string(reason)
		}
		return SeedReasonNoLease
	}
	if ok, reason := s.gov.NetworkWorkAllowed(s.leaseID, s.guardNow(), s.now()); !ok {
		if reason != "" {
			return string(reason)
		}
		return SeedReasonNoLease
	}
	if complete == 0 {
		return SeedReasonNoModels
	}
	if shareable == 0 {
		return SeedReasonNotShareable
	}
	if s.lastSeedErr != "" {
		return SeedReasonSeedFailed
	}
	return ""
}
