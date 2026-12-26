// Package compiler implements the Phase 1 baseline hardware/cost model and
// produces deterministic model-choice estimates plus compiler tile-priority
// plans consumed by the transfer scheduler (SPEC §7, 05 Phase 1).
//
// The constants are transparent starting heuristics, not a passed Phase 1
// prediction gate; they are isolated here so measurements from three
// heterogeneous home machines can calibrate them without touching the
// scheduler or plan format.
package compiler

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
)

const (
	defaultContextTokens = 4096
	defaultMaxLossPct    = 10.0
	defaultBandwidthMbps = 50.0
	diskReadBytesPerSec  = 500 << 20 // modest SSD load estimate
	baseStartupSeconds   = 0.15
	assumedPromptTokens  = 64.0
	// Q8_0 token generation is memory-bandwidth bound: each token reads the
	// weights once. The constants below are calibrated on two real machines
	// (see spikes/results/W1.md, W2.md): an i5-4690K desktop and an Azure
	// Xeon VM. They still miss 20% on the VM because per-core throughput
	// varies with CPU generation — a measured benchmark at install time or
	// more CPU features are needed before the Phase 1 gate is met.
	cpuMemoryBandwidthGBps  = 30.0 // cap: saturated multi-channel desktop
	cpuBandwidthPerCoreGBps = 8.5  // scale: memory channels grow with cores
	cpuEfficiency           = 0.60 // fraction of peak bandwidth sustained
	gpuBandwidthPerVRAMGB   = 24.0 // GB/s of VRAM bandwidth per GB of VRAM
	gpuEfficiency           = 0.55
)

var ErrNoEligibleModel = errors.New("compiler: no eligible model fits the hardware and plan constraints")

type Request struct {
	// ModelID optionally selects a catalogue entry by entry ID or manifest
	// model id; empty considers the whole catalogue.
	ModelID           string   `json:"modelId,omitempty"`
	ContextTokens     int      `json:"contextTokens,omitempty"`
	MaxQualityLossPct float64  `json:"maxQualityLossPct,omitempty"`
	BandwidthMbps     float64  `json:"bandwidthMbps,omitempty"`
	NeededTiles       []string `json:"neededTiles,omitempty"`
	NeededRoles       []string `json:"neededRoles,omitempty"`
}

type Estimate struct {
	ModelID           string  `json:"modelId"`
	Variant           string  `json:"variant"`
	Device            string  `json:"device"` // "gpu" or "cpu"
	Params            uint64  `json:"params"`
	DownloadBytes     uint64  `json:"downloadBytes"`
	RequiredRAMGb     float64 `json:"requiredRamGb"`
	RequiredVRAMGb    float64 `json:"requiredVramGb"`
	ContextTokens     int     `json:"contextTokens"`
	TokensPerSec      float64 `json:"tokensPerSec"`
	TPOTMs            float64 `json:"tpotMs"`
	DownloadSeconds   float64 `json:"downloadSeconds"`
	LoadSeconds       float64 `json:"loadSeconds"`
	FirstTokenSeconds float64 `json:"firstTokenSeconds"`
	QualityLossPct    float64 `json:"qualityLossPct"`
}

type Plan struct {
	ModelID                string    `json:"modelId"`
	Estimate               Estimate  `json:"estimate"`
	DraftModelID           string    `json:"draftModelId,omitempty"`
	DraftFirst             bool      `json:"draftFirst"`
	DraftFirstTokenSeconds float64   `json:"draftFirstTokenSeconds,omitempty"`
	TilePlan               plan.File `json:"tilePlan"`
}

type candidate struct {
	entry  catalog.Entry
	est    Estimate
	device string
}

func normalizedRequest(req Request) Request {
	if req.ContextTokens <= 0 {
		req.ContextTokens = defaultContextTokens
	}
	if req.MaxQualityLossPct <= 0 {
		req.MaxQualityLossPct = defaultMaxLossPct
	}
	if req.BandwidthMbps <= 0 {
		req.BandwidthMbps = defaultBandwidthMbps
	}
	return req
}

func qualityLossPct(q manifest.Quality) float64 {
	if q.RefScore <= 0 || q.Score <= 0 {
		return 0
	}
	loss := (q.RefScore - q.Score) / q.RefScore * 100
	if loss < 0 {
		return 0
	}
	return loss
}

func entryMatches(e catalog.Entry, id string) bool {
	return e.ID == id || e.Manifest.Model.ID == id
}

func totalSize(e catalog.Entry) uint64 {
	var n uint64
	for _, f := range e.Manifest.Files {
		n += f.Size
	}
	return n
}

func makeCandidate(profile hardware.Profile, e catalog.Entry, req Request, mustFit bool) (candidate, bool) {
	m := &e.Manifest
	if m.Model.ContextMax > 0 && req.ContextTokens > int(m.Model.ContextMax) {
		return candidate{}, false
	}
	loss := qualityLossPct(m.Variant.Quality)
	if loss > req.MaxQualityLossPct+1e-9 {
		return candidate{}, false
	}
	weightBytes := totalSize(e)
	if weightBytes == 0 {
		return candidate{}, false
	}
	scale := 0.75 + 0.25*float64(req.ContextTokens)/float64(defaultContextTokens)
	reqRAM := e.RAMGb
	if reqRAM <= 0 {
		reqRAM = float64(weightBytes) * 1.3 / 1e9
	}
	reqVRAM := e.VRAMGb
	if reqVRAM <= 0 {
		reqVRAM = float64(weightBytes) * 1.2 / 1e9
	}
	reqRAM *= scale
	reqVRAM *= scale
	ramGB := float64(profile.RAMAvailableBytes)
	if ramGB == 0 {
		ramGB = float64(profile.RAMTotalBytes)
	}
	ramGB /= 1 << 30
	gpuFit := profile.VRAMGb > 0 && profile.VRAMGb+1e-9 >= reqVRAM
	ramFit := ramGB+1e-9 >= reqRAM
	if mustFit && !gpuFit && !ramFit {
		return candidate{}, false
	}
	device := "cpu"
	if gpuFit {
		device = "gpu"
	} else if !ramFit {
		return candidate{}, false
	}
	params := m.Model.Params
	if params == 0 {
		// Preview fallback when a manifest omits the parameter count.
		params = uint64(float64(weightBytes) * 1.25)
	}
	paramsB := math.Max(float64(params)/1e9, 0.05)
	// Q8_0 weights are ~1 byte/param; generation throughput is bounded by
	// how fast those bytes can be read from memory.
	weightGB := math.Max(float64(weightBytes)/(1<<30), 0.05)
	var tps float64
	if device == "gpu" {
		bwGBps := profile.VRAMGb * gpuBandwidthPerVRAMGB
		if bwGBps <= 0 {
			bwGBps = 40.0
		}
		tps = bwGBps * gpuEfficiency / weightGB
	} else {
		// Memory channels scale with cores, up to the desktop cap.
		cores := profile.CPUCores
		if cores <= 0 {
			cores = 1
		}
		bwGBps := math.Min(cpuMemoryBandwidthGBps, float64(cores)*cpuBandwidthPerCoreGBps)
		tps = bwGBps * cpuEfficiency / weightGB
		// Very slow/low-core machines fall back to a per-core floor so the
		// estimate never claims interactive speed on a 1-core VM.
		coreFloor := float64(cores) * 0.5 / paramsB
		if coreFloor > 0 && tps > coreFloor && cores <= 1 {
			tps = coreFloor
		}
	}
	if tps < 0.1 {
		tps = 0.1
	}
	downloadSec := float64(weightBytes) * 8.0 / (req.BandwidthMbps * 1e6)
	loadSec := float64(weightBytes) / diskReadBytesPerSec
	ttft := baseStartupSeconds + assumedPromptTokens/(tps*4.0)
	est := Estimate{
		ModelID:           e.ID,
		Variant:           m.Variant.Name,
		Device:            device,
		Params:            params,
		DownloadBytes:     weightBytes,
		RequiredRAMGb:     reqRAM,
		RequiredVRAMGb:    reqVRAM,
		ContextTokens:     req.ContextTokens,
		TokensPerSec:      tps,
		TPOTMs:            1000.0 / tps,
		DownloadSeconds:   downloadSec,
		LoadSeconds:       loadSec,
		FirstTokenSeconds: downloadSec + loadSec + ttft,
		QualityLossPct:    loss,
	}
	return candidate{entry: e, est: est, device: device}, true
}

func betterCandidate(a, b candidate) bool {
	qa, qb := a.entry.Manifest.Variant.Quality, b.entry.Manifest.Variant.Quality
	if qa.Score != qb.Score {
		return qa.Score > qb.Score
	}
	if a.est.QualityLossPct != b.est.QualityLossPct {
		return a.est.QualityLossPct < b.est.QualityLossPct
	}
	if a.est.Params != b.est.Params {
		return a.est.Params > b.est.Params
	}
	if a.est.TokensPerSec != b.est.TokensPerSec {
		return a.est.TokensPerSec > b.est.TokensPerSec
	}
	return a.entry.ID < b.entry.ID
}

func findDraft(profile hardware.Profile, entries []catalog.Entry, selected candidate, req Request) (candidate, bool) {
	var best candidate
	found := false
	for _, e := range entries {
		if e.ID == selected.entry.ID {
			continue
		}
		m := &e.Manifest
		if m.Model.Family != selected.entry.Manifest.Model.Family ||
			m.Model.Arch != selected.entry.Manifest.Model.Arch ||
			m.Variant.Format != selected.entry.Manifest.Variant.Format {
			continue
		}
		if m.Model.Params == 0 || selected.entry.Manifest.Model.Params == 0 ||
			m.Model.Params*4 >= selected.entry.Manifest.Model.Params {
			continue
		}
		c, ok := makeCandidate(profile, e, req, true)
		if !ok {
			continue
		}
		if !found || c.est.TokensPerSec > best.est.TokensPerSec ||
			(c.est.TokensPerSec == best.est.TokensPerSec && c.entry.ID < best.entry.ID) {
			best, found = c, true
		}
	}
	return best, found
}

// DraftFor returns the draft model the compiler pairs with modelID on this
// device (same family, architecture and format, at most a quarter of the
// parameters, fitting the device). ok is false when there is none.
func DraftFor(profile hardware.Profile, entries []catalog.Entry, modelID string, req Request) (catalog.Entry, bool) {
	req = normalizedRequest(req)
	for _, e := range entries {
		if e.ID != modelID {
			continue
		}
		selected, ok := makeCandidate(profile, e, req, false)
		if !ok {
			return catalog.Entry{}, false
		}
		draft, ok := findDraft(profile, entries, selected, req)
		if !ok {
			return catalog.Entry{}, false
		}
		return draft.entry, true
	}
	return catalog.Entry{}, false
}

// Compile evaluates eligible catalogue variants against the hardware profile,
// selects a variant and optional draft model, estimates TPOT/first-token time,
// and emits deterministic tile-priority plans for the selected manifests.
func Compile(profile hardware.Profile, entries []catalog.Entry, req Request) (Plan, error) {
	req = normalizedRequest(req)
	var candidates []candidate
	for _, e := range entries {
		if req.ModelID != "" && !entryMatches(e, req.ModelID) {
			continue
		}
		if req.ModelID == "" && e.Retired {
			continue
		}
		if c, ok := makeCandidate(profile, e, req, true); ok {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		return Plan{}, ErrNoEligibleModel
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return betterCandidate(candidates[i], candidates[j])
	})
	selected := candidates[0]
	tilePlan := plan.File{Manifests: map[string]plan.Spec{}}
	selectedDigest, err := manifest.Digest(&selected.entry.Manifest)
	if err != nil {
		return Plan{}, fmt.Errorf("compiler: selected manifest digest: %w", err)
	}
	tilePlan.Manifests[selectedDigest] = plan.Spec{
		NeededTiles: append([]string(nil), req.NeededTiles...),
		NeededRoles: append([]string(nil), req.NeededRoles...),
	}
	out := Plan{
		ModelID:  selected.entry.ID,
		Estimate: selected.est,
		TilePlan: tilePlan,
	}
	if draft, ok := findDraft(profile, entries, selected, req); ok {
		draftDigest, err := manifest.Digest(&draft.entry.Manifest)
		if err != nil {
			return Plan{}, fmt.Errorf("compiler: draft manifest digest: %w", err)
		}
		out.DraftModelID = draft.entry.ID
		out.TilePlan.Manifests[draftDigest] = plan.Spec{Draft: true}
		out.DraftFirstTokenSeconds = draft.est.FirstTokenSeconds
		out.DraftFirst = draft.est.FirstTokenSeconds < selected.est.FirstTokenSeconds
	}
	return out, nil
}

// PlanSummary formats a human-readable metadata-only summary.
func (p Plan) Summary() string {
	lines := []string{
		fmt.Sprintf("selected: %s (%s, %s)", p.ModelID, p.Estimate.Variant, p.Estimate.Device),
		fmt.Sprintf("quality_loss_pct=%.2f download_bytes=%d context=%d", p.Estimate.QualityLossPct, p.Estimate.DownloadBytes, p.Estimate.ContextTokens),
		fmt.Sprintf("tokens_per_sec=%.2f tpot_ms=%.2f first_token_s=%.2f", p.Estimate.TokensPerSec, p.Estimate.TPOTMs, p.Estimate.FirstTokenSeconds),
	}
	if p.DraftModelID != "" {
		lines = append(lines, fmt.Sprintf("draft=%s draft_first=%v draft_first_token_s=%.2f", strings.TrimSpace(p.DraftModelID), p.DraftFirst, p.DraftFirstTokenSeconds))
	}
	return strings.Join(lines, "\n")
}
