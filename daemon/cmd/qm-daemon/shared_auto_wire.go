package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

// autoFlags turn on Shared inference with assigned layers.
type autoFlags struct {
	Enabled bool
	Relays  []string // the preferred one first
}

// autoWiring is what the automatic donor takes from the daemon.
type autoWiring struct {
	stateDir string
	entries  []catalog.Entry
	store    *store.Store
	dl       *download.Manager
	cache    *donorSliceCachePopulator
	exec     *infer.Manager
	gov      governor.Controller
	guards   func() governor.GuardState
	key      ed25519.PrivateKey
	ledger   *reciprocity.Ledger
	portable *portableReceipts
	http     *http.Client
	trackers []string
	operator *rolecert.RouteVerifier
}

func newAutoDonor(auto autoFlags, chain chainFlags, w autoWiring) (*autoDonor, error) {
	if len(auto.Relays) == 0 || len(w.trackers) == 0 || w.gov == nil {
		return nil, errors.New("-shared-relay, -tracker and the governor are needed")
	}
	models, err := chainplan.Models()
	if err != nil {
		return nil, fmt.Errorf("shared models: %w", err)
	}
	a := &autoDonor{
		trackers: w.trackers, http: w.http, key: w.key, models: models, gov: w.gov,
		guards: w.guards, stateDir: w.stateDir, allowance: sharedDonorMemoryAllowance, now: time.Now,
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "windows") && chain.Skippy != "" && chain.Runtime != "" && chain.PortBase > 0 {
		a.runtime = chainRuntime
	}
	a.diskFree = func() uint64 {
		total, free := hardware.DiskUsage(w.stateDir)
		if total == 0 {
			return math.MaxUint64
		}
		floor := total / 100 * uint64(w.gov.Envelope().Resources.Disk.MaxFreePct)
		if free < floor {
			return 0
		}
		return free - floor
	}
	a.build = func(run tracker.AssignRun, m chainplan.Model, resource governor.ResourceKind, gpuFailed func()) (*sharedDonorPlan, error) {
		session, err := randomDonorSessionID()
		if err != nil {
			return nil, err
		}
		ticket, err := randomDonorTicket()
		if err != nil {
			return nil, err
		}
		cfg := chainDonorSettings(run, m, resource)
		cfg.RelayURL, cfg.BackupRelayURLs = auto.Relays[0], auto.Relays[1:]
		cfg.RelayTicket, cfg.SessionID = ticket, session
		plan, err := buildSharedDonorPlan(cfg, w.entries, w.store, stageexec.Config{}, nil)
		if err != nil {
			return nil, err
		}
		if err := plan.setupChain(chain, w.stateDir, w.gov); err != nil {
			return nil, err
		}
		plan.Chain.setTable(m)
		// The draft only takes memory the layers leave.
		if room, ok := a.allowance(w.gov.Envelope(), resource); !ok ||
			m.RunCost(int(run.LayerStart), int(run.LayerEnd))+plan.Chain.draftMemory() > room {
			if err := plan.Chain.dropDraft(); err != nil {
				return nil, err
			}
		}
		plan.Chain.deps = sliceDeps{
			fetch:      w.dl.FetchSliceTiles,
			tensors:    skippy.ResidentTensors,
			verify:     download.VerifySliceTiles,
			disk:       hardware.DiskUsage,
			localModel: func(id string) (string, bool) { return usableLocalModel(w.store, id) },
		}
		plan.Cache = w.cache
		if resource == governor.ResourceGPU {
			plan.Chain.startFailed = gpuFailed
		}
		return plan, nil
	}
	a.start = func(ctx context.Context, plan *sharedDonorPlan) <-chan struct{} {
		return startSharedDonor(ctx, plan, w.exec, w.gov, w.guards, w.key, w.ledger, w.portable, w.http, w.trackers, w.operator)
	}
	return a, nil
}

// chainDonorSettings are the settings of a donor of an assigned run.
func chainDonorSettings(run tracker.AssignRun, m chainplan.Model, resource governor.ResourceKind) sharedDonorFile {
	cfg := sharedDonorFile{
		Mode: "chain", ModelID: m.ID, Manifest: run.Manifest,
		// A stage works on token ids and applies no chat template.
		TemplateHash:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		MaxContextTokens: chainplan.ContextTokens, MaxBatchTokens: 512,
		MaxOutputTokens: chainplan.MaxReplyTokens, MaxFirstQuantumMs: 50, FirstQuantumMs: 2,
		KVLayers: uint64(m.Layers), KVHeads: m.KVHeads, KVHeadDim: m.KVHeadDim, KVDtype: "f16",
		LayerStart: uint64(run.LayerStart), LayerEnd: uint64(run.LayerEnd),
	}
	if resource == governor.ResourceGPU {
		cfg.Resource = "gpu"
	}
	return cfg
}

// wanted reports whether the automatic donor runs: a donor config file wins.
func (f autoFlags) wanted(donorConfig string) bool { return f.Enabled && donorConfig == "" }
