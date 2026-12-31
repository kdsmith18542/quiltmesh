package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
)

// chainFlags are the daemon flags a chain donor needs. They are flags, not
// donor config fields, because qm-governor reads them to open the sandbox.
type chainFlags struct {
	Skippy     string // the fork's skippy binary
	Runtime    string // its native runtime bundle (CPU)
	GPURuntime string // its native runtime bundle for GPU stages, empty to reuse Runtime
	PortBase   int    // first of the skippy.Ports loopback ports
	// Draft lets a chain's first donor guess with a small model. It needs a
	// Skippy with commit 60fb721f: before it, the time between passes shows how
	// many guesses were right.
	Draft bool
}

// chainPlan is what a chain donor adds to its plan.
type chainPlan struct {
	// TotalWeights is the whole model file; each offer is admitted for its
	// own share of the layers.
	TotalWeights uint64
	// HeldStart and HeldEnd are the configured layer range; offers outside it
	// are refused. Both are zero when no range is configured.
	HeldStart, HeldEnd uint64
	// loop is the model's repeated core, nil for an ordinary model. Offers
	// touching the core must contain all of it.
	loop *chainplan.Loop
	// Slice is the partial model file for the held range, empty when the full
	// model is served.
	Slice string
	// slicePath is where the slice goes whenever the full model is not usable,
	// empty if the plan cannot be served from one.
	slicePath string
	// RangeWeights is the size of the held range's tensors that are loaded, 0
	// if unknown.
	RangeWeights uint64
	// table is the tensor read from disk instead of loaded, empty if none.
	table string
	// sha256 is the signed digest of a single-file GGUF model, else empty.
	sha256 string
	// file is the model's signed file name and tiles its signed tiles, set for
	// a ranged single-file GGUF model.
	file  string
	tiles []manifest.Tile
	// sliceDir holds the slice and everything kept beside it.
	sliceDir string
	deps     sliceDeps
	// selection and checked carry a slice's preparation from one join to the
	// next: what the range needs and which tiles are verified.
	selection *sliceSelection
	checked   tileFile
	// draft is the small model to guess with, nil if there is none.
	draft   *donorDraft
	options skippy.Options
	tracker processMeter
	// state and stamps are shared by the donor's sessions.
	state  donorState
	stamps routeStamps
	// offerWait is how long a requester that joined has to send its offer; 0
	// uses the default.
	offerWait time.Duration
	// loaded, if set, is told whether each stage loaded.
	loaded func(error)
	// warm keeps a loaded Skippy stage alive between chain replies.
	warm *skippy.WarmPool
	// places are the chains that use it now.
	places chainPlaces
}

// stageRunID names the Skippy stage config independently of a single chain
// request, so stages that stay loaded across replies keep matching topology
// IDs. Every stage of one chain computes the same ID from the split geometry.
func stageRunID(offer *sharedproto.Message) string {
	h := sha256.New()
	fmt.Fprintf(h, "qm-stage-v1\x00%s\x00%d\x00%d\x00", offer.Man, offer.StageCount, offer.ContextLen)
	for _, s := range offer.ChainSplits {
		fmt.Fprintf(h, "%d,", s)
	}
	return "qm-" + hex.EncodeToString(h.Sum(nil)[:16])
}

// processMeter is the governor's metering of donor processes.
type processMeter interface {
	TrackProcess(leaseID string, pid int) error
	UntrackProcess(pid int)
}

// setupChain completes a chain donor's plan from the daemon's flags.
func (p *sharedDonorPlan) setupChain(f chainFlags, stateDir string, ctl governor.Controller) error {
	if f.Skippy == "" || f.Runtime == "" || f.PortBase < 1024 || f.PortBase+skippy.Ports > 1<<16 {
		return errors.New("chain mode needs -skippy, -skippy-runtime and -chain-port-base")
	}
	binary, err := filepath.Abs(f.Skippy)
	if err != nil {
		return err
	}
	bundle, err := filepath.Abs(f.Runtime)
	if err != nil {
		return err
	}
	if info, err := os.Stat(binary); err != nil || !info.Mode().IsRegular() {
		return errors.New("chain mode: -skippy is not a file")
	}
	if info, err := os.Stat(bundle); err != nil || !info.IsDir() {
		return errors.New("chain mode: -skippy-runtime is not a directory")
	}
	gpuBundle := bundle
	if f.GPURuntime != "" {
		gpuBundle, err = filepath.Abs(f.GPURuntime)
		if err != nil {
			return err
		}
		if info, err := os.Stat(gpuBundle); err != nil || !info.IsDir() {
			return errors.New("chain mode: -skippy-gpu-runtime is not a directory")
		}
	}
	state, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	tracker, _ := ctl.(processMeter)
	// Without the full model, the range is served from a partial file.
	p.Chain.sliceDir = filepath.Join(state, "slices", strings.TrimPrefix(p.Manifest, "man:"))
	if p.Chain.file != "" && (runtime.GOOS == "linux" || runtime.GOOS == "windows") {
		p.Chain.slicePath = filepath.Join(p.Chain.sliceDir, p.Chain.file)
	}
	if p.ModelPath == "" {
		if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
			return errors.New("chain mode: a slice of a model needs Linux or Windows")
		}
		p.Chain.Slice = p.Chain.slicePath
		p.ModelPath = p.Chain.Slice
	} else if p.Chain.HeldEnd > 0 {
		// The full model serves the range, so an earlier slice only takes up disk.
		if err := os.RemoveAll(p.Chain.sliceDir); err != nil {
			return err
		}
	}
	var keep []string
	if f.Draft {
		if err := p.Chain.setupDraft(p.ModelID, filepath.Dir(p.Chain.sliceDir)); err != nil {
			return err
		}
		if d := p.Chain.draft; d != nil {
			keep = append(keep, d.tiles.dir)
		}
	}
	pruneSlices(p.Chain.sliceDir, keep...)
	p.Chain.stamps.path = filepath.Join(state, routeStampFile)
	o := skippy.Options{
		Binary: binary, RuntimeDir: bundle, Selection: "cpu", Model: p.ModelPath, ModelID: p.ModelID,
		ModelSHA256: p.Chain.sha256,
		WorkDir:     filepath.Join(state, "chain"), PortBase: uint16(f.PortBase),
		NoGuess: !chainplan.Guesses(p.ModelID),
	}
	if p.Resource == governor.ResourceGPU {
		if tracker == nil {
			return errors.New("shared GPU chain donor requires the governor resource monitor")
		}
		o.RuntimeDir = gpuBundle
		o.Selection, o.GPU, o.GPULayers = "vulkan", true, -1
		p.Chain.tracker = tracker
	}
	if o.Keeps, err = skippy.CanKeep(context.Background(), o); err != nil {
		log.Printf("shared chain donor: chats are not kept warm: %v", err)
	}
	p.Chain.options = o
	p.Chain.warm = skippy.NewWarmPool(skippy.KeepIdle)
	return nil
}

// setTable leaves m's table, if it has one, out of the memory offers are
// admitted for.
func (c *chainPlan) setTable(m chainplan.Model) {
	if m.Table == nil {
		return
	}
	c.table = m.Table.Tensor
	c.TotalWeights -= min(c.TotalWeights, m.TableBytes)
}

// chainRequest is the admission request for the layers offer names.
func (p *sharedDonorPlan) chainRequest(lease string, offer *sharedproto.Message) (governor.AdmissionRequest, sharedproto.ErrorCode) {
	layers := p.KV.Layers
	switch {
	case offer.Keep && !p.Chain.options.Keeps:
		return governor.AdmissionRequest{}, sharedproto.ErrCodeUnsupportedOp
	case offer.ContextLen > p.MaxContextTokens:
		return governor.AdmissionRequest{}, sharedproto.ErrCodeContextExceeded
	case offer.MaxSteps == 0 || offer.MaxSteps > p.MaxOutputTokens:
		return governor.AdmissionRequest{}, sharedproto.ErrCodeCap
	}
	if err := chainplan.ValidateRunLoop(layers, offer.LayerStart, offer.LayerEnd, p.Chain.loop); err != nil {
		if errors.Is(err, chainplan.ErrRunWholeModel) {
			return governor.AdmissionRequest{}, sharedproto.ErrCodeCap
		}
		return governor.AdmissionRequest{}, sharedproto.ErrCodeUnsupportedOp
	}
	if p.Chain.HeldEnd > 0 && (offer.LayerStart < p.Chain.HeldStart || offer.LayerEnd > p.Chain.HeldEnd) {
		return governor.AdmissionRequest{}, sharedproto.ErrCodeUnsupportedOp
	}
	count := offer.LayerEnd - offer.LayerStart
	// The stages have to cover the model exactly, or none of them can load.
	last := offer.StageIndex+1 == offer.StageCount
	if last != (offer.LayerEnd == layers) ||
		(len(offer.ChainSplits) > 0 && offer.ChainSplits[len(offer.ChainSplits)-1] >= layers) {
		return governor.AdmissionRequest{}, sharedproto.ErrCodeUnsupportedOp
	}
	req := p.specFor(lease, offer.MaxSteps).Request
	req.WeightsBytes = p.Chain.TotalWeights / layers * count
	if p.Chain.RangeWeights > 0 {
		req.WeightsBytes = p.Chain.RangeWeights
	}
	req.KV.Layers = p.Chain.loop.Visits(int(offer.LayerStart), int(offer.LayerEnd))
	req.ContextTokens = offer.ContextLen
	req.BatchTokens = min(req.BatchTokens, offer.ContextLen)
	return req, ""
}

// loadReport is what to tell about the load of an offered stage. Only failures
// that are this PC's own count, so that nobody can make a donor leave: a tiny
// context is the requester's choice.
func (c *chainPlan) loadReport(offer *sharedproto.Message, places int) func(error) {
	return func(err error) {
		if err != nil && places > 1 {
			// The memory for the other chats may be what was missing.
			c.places.fewer(places)
			return
		}
		if c.loaded == nil {
			return
		}
		if err != nil && !errors.Is(err, skippy.ErrGPU) && offer.ContextLen < minLoadContext {
			return
		}
		c.loaded(err)
	}
}

// minLoadContext is the smallest context a stage is expected to load with.
const minLoadContext = 512

// chainLease is the governor lease of the chains that share a stage. It is renewed
// until released, and losing it ends their sessions.
type chainLease struct {
	gov    governor.Controller
	cancel context.CancelFunc
	guards func() governor.GuardState

	mu   sync.Mutex
	id   string
	pid  int
	stop chan struct{}
	done chan struct{}
}

func (l *chainLease) setPID(pid int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pid = pid
}

func (l *chainLease) hold(id string, resource governor.ResourceKind) {
	l.id, l.stop, l.done = id, make(chan struct{}), make(chan struct{})
	go func() {
		defer close(l.done)
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		last, lastCPU, lastPID := time.Now(), time.Duration(0), 0
		for {
			select {
			case <-l.stop:
				return
			case now := <-ticker.C:
				if err := l.gov.ReportGuards(l.guards()); err != nil {
					log.Printf("shared chain guards: %v", err)
					l.cancel()
					return
				}
				if _, err := l.gov.RenewLease(id, now); err != nil {
					log.Printf("shared chain lease ended: %v", err)
					l.cancel()
					return
				}
				// The monitor meters the GPU; CPU time is debited here.
				l.mu.Lock()
				pid := l.pid
				l.mu.Unlock()
				if cpu, ok := hardware.ProcessCPUTime(pid); ok && pid > 0 && resource == governor.ResourceCPU {
					if pid == lastPID && cpu > lastCPU {
						_, _ = l.gov.DebitInterval(resource, now, now.Sub(last), (cpu-lastCPU)/time.Duration(runtime.NumCPU()))
					}
					lastPID, lastCPU = pid, cpu
				}
				last = now
			}
		}
	}()
}

func (l *chainLease) release() {
	if l.id == "" {
		return
	}
	close(l.stop)
	<-l.done
	l.gov.RevokeLease(l.id)
}

// slowRehearsal is how long the trial passes of a stage that was loaded already
// may take before they are worth a line in the log.
const slowRehearsal = time.Second

// setupLine describes a set-up that somebody had to wait for: a stage that was
// loaded for this chain, or trial passes on a new route. It is empty for any
// other. The line holds layers and durations only.
func setupLine(offer *sharedproto.Message, took sharednode.ChainSetup, stage sharednode.ChainWorker) string {
	var load, planning time.Duration
	fresh := false
	if s, ok := stage.(interface {
		LoadTimes() (load, planning time.Duration, fresh bool)
	}); ok {
		load, planning, fresh = s.LoadTimes()
	}
	if !fresh && took.Rehearsal < slowRehearsal {
		return ""
	}
	ms := time.Duration.Milliseconds
	line := fmt.Sprintf("shared chain donor: layers %d to %d ready after %d ms: start %d, links %d", offer.LayerStart, offer.LayerEnd,
		ms(took.Start+took.Load+took.Rehearsal), ms(took.Start), ms(took.Links))
	if fresh {
		line += fmt.Sprintf(", load %d (planning %d)", ms(load), ms(planning))
	} else {
		line += ", loaded before"
	}
	return line + fmt.Sprintf(", trial passes %d", ms(took.Rehearsal))
}

// runSharedChainDonorSession serves one chain stage (docs/design/skippy-chain.md).
func runSharedChainDonorSession(ctx context.Context, plan *sharedDonorPlan, gov governor.Controller,
	guards func() governor.GuardState, donorKey ed25519.PrivateKey, ledger *reciprocity.Ledger, portable *portableReceipts, httpClient *http.Client) error {
	if ctx == nil || plan == nil || plan.Chain == nil || gov == nil || guards == nil || len(donorKey) != ed25519.PrivateKeySize {
		return errors.New("shared chain donor session misconfigured")
	}
	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()
	// Nothing is offered to the relay until the slice is whole and verified.
	deps := plan.Chain.deps
	deps.gov, deps.guards = gov, guards
	// It is while other chats use it.
	if n, _, _ := plan.Chain.places.chats(); n == 0 {
		if err := plan.prepareSlice(sessionCtx, deps); err != nil {
			return &slicePrepareError{err}
		}
	}
	plan.Chain.state.set(phaseReady)
	peer, err := openSharedDonorPeer(sessionCtx, plan.Relays, sharednet.PeerConfig{
		RelayURL: plan.RelayURL, RelayTicket: plan.RelayTicket, SessionID: plan.SessionID,
		Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline, HTTP: httpClient,
		IdentityKey: donorKey,
	})
	if err != nil {
		return err
	}
	defer peer.Close()

	var seat *chainSeat
	defer func() { seat.leave() }()
	started := false
	var stage sharednode.ChainWorker
	err = sharednode.ServeChainDonor(sessionCtx, peer, sharednode.ChainDonor{
		Manifest: plan.Manifest, LayerCount: plan.KV.Layers, DonorKey: donorKey,
		RelayURL: plan.RelayURL, HTTP: httpClient, OfferWait: plan.Chain.offerWait,
		Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
			if err := gov.ReportGuards(guards()); err != nil {
				return nil, sharedproto.ErrCodeNotShared
			}
			var code sharedproto.ErrorCode
			if seat, code = plan.join(offer, gov, guards, cancelSession); seat == nil {
				return nil, code
			}
			// Receipts name the lease, so only one chain may use the governor's.
			id := ""
			if seat.first {
				id = seat.lease.id
			}
			plan.Chain.state.set(phaseServing)
			plan.Chain.places.tell()
			return &sharednode.DonorGrant{
				LeaseID: id, ContextLen: offer.ContextLen,
				Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
				DonorCapsClass: plan.capsClass(),
			}, ""
		},
		Start: func(runCtx context.Context, offer *sharedproto.Message) (sharednode.ChainWorker, error) {
			o := plan.Chain.options
			o.Draft = seat.draft
			lease := seat.lease
			o.Threads = gov.Envelope().CPUWorkerThreads(hardware.EffectiveCPUs())
			job := skippy.Job{
				Chain: stageRunID(offer), Stage: int(offer.StageIndex), Count: int(offer.StageCount),
				Splits: offer.ChainSplits, LayerStart: offer.LayerStart, LayerEnd: offer.LayerEnd,
				Context: offer.ContextLen, MaxTokens: offer.MaxSteps, Places: seat.places,
				TemperatureMilli: offer.Sampling.TemperatureMilli, TopPMilli: offer.Sampling.TopPMilli,
				TopK: offer.Sampling.TopK, Seed: offer.Sampling.Seed,
				Keep: offer.Keep, ChatKey: offer.ChatKey,
				Loaded: plan.Chain.loadReport(offer, seat.places),
				Started: func(pid int) (func(), error) {
					lease.setPID(pid)
					meter := plan.Chain.tracker
					if meter == nil {
						return func() { lease.setPID(0) }, nil
					}
					if err := meter.TrackProcess(lease.id, pid); err != nil {
						return nil, err
					}
					return func() { lease.setPID(0); meter.UntrackProcess(pid) }, nil
				},
			}
			resume := func(pid int) error {
				lease.setPID(pid)
				if meter := plan.Chain.tracker; meter != nil {
					if err := meter.TrackProcess(lease.id, pid); err != nil {
						return err
					}
				}
				return nil
			}
			var (
				worker sharednode.ChainWorker
				err    error
			)
			if plan.Chain.warm != nil {
				worker, err = plan.Chain.warm.Acquire(o, job, resume)
			} else {
				worker, err = skippy.Start(runCtx, o, job)
			}
			if err != nil {
				return nil, err
			}
			started, stage = true, worker
			return worker, nil
		},
		OnSetup: func(offer *sharedproto.Message, took sharednode.ChainSetup) {
			if line := setupLine(offer, took, stage); line != "" {
				log.Print(line)
			}
		},
		OnReceipt: func(sr reciprocity.SignedReceipt) {
			recordServed(ledger, portable, sr, time.Now())
		},
	})
	// Neither is a failure: the requester left before asking for anything.
	unused := errors.Is(err, sharednode.ErrNoOffer) || errors.Is(err, sharednode.ErrChainUnused)
	if started && err != nil && !unused && plan.Chain.warm != nil {
		// The stage may be left in a bad state, but other chats go on with it.
		plan.Chain.places.retire()
		plan.Chain.warm.Retire()
	}
	if unused {
		// The requester left: the session is used up, though nothing failed.
		return errSharedDonorIdleSession
	}
	return err
}
