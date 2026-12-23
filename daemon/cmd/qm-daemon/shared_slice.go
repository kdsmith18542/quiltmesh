package main

// A chain donor without the full model serves its layer range from a slice: a
// sparse file holding the model's header and the tiles the range needs. See
// docs/design/slice-downloads.md.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

// The waits between attempts to prepare a slice that failed, doubling.
const (
	sliceRetryFirst = 5 * time.Second
	sliceRetryMax   = 10 * time.Minute
)

// errSlicePaused means Shared mode or a guard stopped the preparation.
var errSlicePaused = errors.New("slice download paused")

// slicePrepareError marks a session that ended before joining the relay.
type slicePrepareError struct{ err error }

func (e *slicePrepareError) Error() string { return e.err.Error() }
func (e *slicePrepareError) Unwrap() error { return e.err }

// sliceDeps is what preparing a slice needs from the rest of the daemon.
type sliceDeps struct {
	fetch      func(ctx context.Context, modelID, path string, tiles []manifest.Tile) error
	tensors    func(ctx context.Context, o skippy.Options, layers, start, end uint64) ([]string, error)
	gov        governor.Controller
	guards     func() governor.GuardState
	localModel func(id string) (path string, ok bool)
}

// usableLocalModel returns the file of a fully downloaded model.
func usableLocalModel(st *store.Store, id string) (string, bool) {
	local, ok := st.LocalModel(id)
	if !ok || strings.TrimSpace(local.Path) == "" {
		return "", false
	}
	info, err := os.Stat(local.Path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return local.Path, true
}

// prepareSlice makes the slice hold the held range's tiles, verified, and sets
// the range's weights. A plan without a slice is left alone. Once the full
// model has been downloaded, the plan serves that and the slice is deleted.
// Calls for one plan must not overlap.
func (p *sharedDonorPlan) prepareSlice(ctx context.Context, deps sliceDeps) error {
	if p.Chain == nil || p.Chain.Slice == "" {
		return nil
	}
	if deps.localModel == nil || deps.fetch == nil || deps.tensors == nil || deps.gov == nil || deps.guards == nil {
		return errors.New("slice preparation misconfigured")
	}
	if path, ok := deps.localModel(p.ModelID); ok {
		p.ModelPath, p.Chain.options.Model, p.Chain.Slice = path, path, ""
		return os.RemoveAll(p.Chain.sliceDir)
	}
	if err := sliceAllowed(deps.gov, deps.guards); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watched := make(chan struct{})
	defer func() { cancel(nil); <-watched }()
	go func() {
		defer close(watched)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := sliceAllowed(deps.gov, deps.guards); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err := p.fillSlice(ctx, deps)
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, errSlicePaused) {
		return cause
	}
	return err
}

// sliceAllowed reports why downloading for Shared mode must not go on now.
func sliceAllowed(gov governor.Controller, guards func() governor.GuardState) error {
	// Sharing downloads keeps the guards open without Shared mode.
	if !gov.Envelope().SharedMode {
		return fmt.Errorf("%w: Shared mode is off", errSlicePaused)
	}
	if ok, reason := gov.GuardsAllowed(guards()); !ok {
		return fmt.Errorf("%w: %s", errSlicePaused, reason)
	}
	return nil
}

// waitForSliceGuards waits until downloading is allowed again. It returns false
// if ctx ends first.
func waitForSliceGuards(ctx context.Context, gov governor.Controller, guards func() governor.GuardState) bool {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if sliceAllowed(gov, guards) == nil {
				return true
			}
		}
	}
}

// fillSlice fetches the header, asks the planner what the range needs, and
// fetches and verifies the tiles that hold it.
func (p *sharedDonorPlan) fillSlice(ctx context.Context, deps sliceDeps) error {
	c := p.Chain
	c.RangeWeights = 0
	header, err := slice.HeaderTile(c.tiles)
	if err != nil {
		return err
	}
	if err := deps.fetch(ctx, p.ModelID, c.Slice, []manifest.Tile{header}); err != nil {
		return err
	}
	model, err := parseSliceHeader(c.Slice)
	if err != nil {
		return err
	}
	if n := slice.Layers(model); n > 0 && n != p.KV.Layers {
		return fmt.Errorf("the model has %d layers, the donor configuration says %d", n, p.KV.Layers)
	}
	names, err := deps.tensors(ctx, c.options, p.KV.Layers, c.HeldStart, c.HeldEnd)
	if err != nil {
		return err
	}
	tiles, err := slice.Select(model, c.tiles, names)
	if err != nil {
		return err
	}
	weights, err := slice.Weights(model, names)
	if err != nil {
		return err
	}
	if weights == 0 {
		return errors.New("the planner named no tensors for the layer range")
	}

	// A slice holding tiles of another range is started again, which frees them.
	wanted := make(map[string]bool, len(tiles))
	for _, t := range tiles {
		wanted[t.ID] = true
	}
	held := download.SliceRecord(c.Slice)
	for id := range held {
		if !wanted[id] {
			if err := os.RemoveAll(c.sliceDir); err != nil {
				return err
			}
			held = nil
			break
		}
	}

	var missing uint64
	for _, t := range tiles {
		if !held[t.ID] {
			missing += t.Length
		}
	}
	used, err := slicesSize(filepath.Dir(c.sliceDir))
	if err != nil {
		return err
	}
	if limit := deps.gov.Envelope().Resources.Disk.MaxBytes; missing > 0 && (used > limit || missing > limit-used) {
		const mib = 1 << 20
		return fmt.Errorf("not enough disk space in your Shared mode limit: layers %d to %d need %d MiB more, and model slices already use %d MiB of %d MiB",
			c.HeldStart, c.HeldEnd, (missing+mib-1)/mib, used/mib, limit/mib)
	}
	if missing > 0 {
		log.Printf("shared donor: downloading %d MiB for layers %d to %d of %s", (missing+(1<<20)-1)>>20, c.HeldStart, c.HeldEnd, p.ModelID)
	}

	// Verification reads the file again just before it is served. A tile that
	// fails is fetched once more.
	for range 2 {
		if err := deps.fetch(ctx, p.ModelID, c.Slice, tiles); err != nil {
			return err
		}
		bad, err := download.VerifySliceTiles(ctx, c.Slice, tiles)
		if err != nil {
			return err
		}
		if len(bad) == 0 {
			c.RangeWeights = weights
			return nil
		}
		log.Printf("shared donor: %d slice tiles failed verification", len(bad))
	}
	return errors.New("the model slice failed verification twice")
}

// parseSliceHeader reads the GGUF header the slice holds.
func parseSliceHeader(path string) (*gguf.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return gguf.Parse(f, uint64(info.Size()))
}

// slicesSize is the disk that the slices under root take up. Tiles in flight
// are left out: the next fetch clears them.
func slicesSize(root string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasSuffix(d.Name(), ".parts") {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += allocatedBytes(info)
		return nil
	})
	return total, err
}
