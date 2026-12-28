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
	"slices"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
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

// sliceSelection is what a range needs, kept so that the planner runs once for
// a slice.
type sliceSelection struct {
	start, end uint64
	tiles      []manifest.Tile
	weights    uint64
	// file is the slice the selection was made for.
	file fs.FileInfo
}

// sliceFileInfo stats path through an open handle so Windows snapshots the
// file identity. os.Stat alone reads the ID lazily from the path later, which
// makes os.SameFile wrong after a file is replaced at the same path.
func sliceFileInfo(path string) (fs.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// current reports whether the selection is for this range and the slice it was
// made for is still at path.
func (s *sliceSelection) current(path string, start, end uint64) bool {
	if s == nil || s.start != start || s.end != end {
		return false
	}
	info, err := sliceFileInfo(path)
	return err == nil && os.SameFile(info, s.file) && info.Size() == s.file.Size()
}

// unchanged reports whether now is the file was describes, unwritten since.
func unchanged(was, now fs.FileInfo) bool {
	return was != nil && os.SameFile(was, now) && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime())
}

// sliceDeps is what preparing a slice needs from the rest of the daemon.
type sliceDeps struct {
	fetch      func(ctx context.Context, modelID, path string, tiles []manifest.Tile) error
	tensors    func(ctx context.Context, o skippy.Options, layers, start, end uint64) ([]string, error)
	gov        governor.Controller
	guards     func() governor.GuardState
	localModel func(id string) (path string, ok bool)
	verify     func(ctx context.Context, path string, tiles []manifest.Tile) (bad []manifest.Tile, err error)
	disk       func(dir string) (total, free uint64)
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

// prepareSlice prepares the held range and then the draft, if the plan has one.
// Calls for one plan must not overlap.
func (p *sharedDonorPlan) prepareSlice(ctx context.Context, deps sliceDeps) error {
	if err := p.prepareRange(ctx, deps); err != nil {
		return err
	}
	return p.prepareDraft(ctx, deps)
}

// prepareRange makes the slice hold the held range's tiles, verified, and sets
// the range's weights. A plan that cannot use a slice is left alone. While the
// full model is usable the plan serves that and the slice is deleted; once it
// is not, the plan goes back to the slice.
func (p *sharedDonorPlan) prepareRange(ctx context.Context, deps sliceDeps) error {
	if p.Chain == nil || p.Chain.Slice == "" && p.Chain.slicePath == "" {
		return nil
	}
	if deps.localModel == nil {
		return errors.New("slice preparation misconfigured")
	}
	if path, ok := deps.localModel(p.ModelID); ok {
		p.ModelPath, p.Chain.options.Model, p.Chain.Slice = path, path, ""
		p.Chain.selection, p.Chain.checked = nil, tileFile{}
		return os.RemoveAll(p.Chain.sliceDir)
	}
	if p.Chain.Slice == "" {
		p.Chain.Slice = p.Chain.slicePath
		p.ModelPath, p.Chain.options.Model = p.Chain.Slice, p.Chain.Slice
	}
	if deps.fetch == nil || deps.verify == nil || deps.tensors == nil || deps.gov == nil || deps.guards == nil || deps.disk == nil {
		return errors.New("slice preparation misconfigured")
	}
	return whileAllowed(ctx, deps.allowed, func(ctx context.Context) error { return p.fillSlice(ctx, deps) })
}

func (d sliceDeps) allowed() error { return sliceAllowed(d.gov, d.guards) }

// whileAllowed runs do until it ends or allowed gives a reason to pause.
func whileAllowed(ctx context.Context, allowed func() error, do func(context.Context) error) error {
	if err := allowed(); err != nil {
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
				if err := allowed(); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err := do(ctx)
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

// errDownloadOff means that something is missing and the download limit is 0%.
var errDownloadOff = fmt.Errorf("%w: the download limit is 0%%", errSlicePaused)

// donatedDownloadOn reports errDownloadOff if the user allows no downloads for
// Shared mode. A slice that is complete works without them.
func donatedDownloadOn(gov governor.Controller) error {
	net := gov.Envelope().Resources.Network
	if transfer.RateMbit(net.DownPct, net.DownKbpsOverride, 1) <= 0 {
		return errDownloadOff
	}
	return nil
}

// waitForSliceGuards waits until what paused a slice is over. It returns false
// if ctx ends first.
func waitForSliceGuards(ctx context.Context, gov governor.Controller, guards func() governor.GuardState, paused error) bool {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if errors.Is(paused, errDownloadOff) && donatedDownloadOn(gov) != nil {
				continue
			}
			if sliceAllowed(gov, guards) == nil {
				return true
			}
		}
	}
}

// fillSlice fetches what the range needs and verifies it. The planner runs once
// for a slice.
func (p *sharedDonorPlan) fillSlice(ctx context.Context, deps sliceDeps) error {
	c := p.Chain
	c.RangeWeights = 0
	if !c.selection.current(c.Slice, c.HeldStart, c.HeldEnd) {
		if err := p.selectSlice(ctx, deps); err != nil {
			return err
		}
	}
	tiles := c.selection.tiles

	missing := missingBytes(c.Slice, tiles)
	if err := checkSliceLimit(deps, filepath.Dir(c.sliceDir), missing,
		fmt.Sprintf("layers %d to %d need", c.HeldStart, c.HeldEnd)); err != nil {
		return err
	}
	if missing > 0 {
		log.Printf("shared donor: downloading %d MiB for layers %d to %d of %s", (missing+(1<<20)-1)>>20, c.HeldStart, c.HeldEnd, p.ModelID)
	}

	if err := p.Chain.checked.fetchVerified(ctx, deps, tiles); err != nil {
		return err
	}
	c.RangeWeights = c.selection.weights
	return nil
}

// selectSlice fetches the header and asks the planner what the range needs.
func (p *sharedDonorPlan) selectSlice(ctx context.Context, deps sliceDeps) error {
	c := p.Chain
	c.selection, c.checked = nil, tileFile{modelID: p.ModelID, path: c.Slice, dir: c.sliceDir}
	header, err := slice.HeaderTile(c.tiles)
	if err != nil {
		return err
	}
	if err := p.Chain.checked.fetchVerified(ctx, deps, []manifest.Tile{header}); err != nil {
		return err
	}
	model, err := parseSliceHeader(c.Slice)
	if err != nil {
		return err
	}
	switch n := slice.Layers(model); {
	case n == 0:
		return errors.New("the model header does not say how many layers it has")
	case n != p.KV.Layers:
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
	weights, err := slice.Weights(model, slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == c.table }))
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
	for id := range download.SliceRecord(c.Slice) {
		if !wanted[id] {
			if err := os.RemoveAll(c.sliceDir); err != nil {
				return err
			}
			c.checked.hashed = nil
			if err := p.Chain.checked.fetchVerified(ctx, deps, []manifest.Tile{header}); err != nil {
				return err
			}
			break
		}
	}

	info, err := sliceFileInfo(c.Slice)
	if err != nil {
		return err
	}
	c.selection = &sliceSelection{start: c.HeldStart, end: c.HeldEnd, tiles: tiles, weights: weights, file: info}
	return nil
}

// tileFile is a file holding tiles of a model, and which of them are verified.
type tileFile struct {
	modelID, path string
	dir           string // holds the file and everything kept beside it
	// hashed has the offsets of the tiles hashed since the last fetch, and info
	// is the file as it was when they were.
	hashed map[uint64]bool
	info   fs.FileInfo
}

// fetchVerified fetches the tiles and hashes those not yet checked. A tile that
// fails is fetched once more.
//
// A tile stays checked, across joins, until something is fetched or the slice
// file's identity, size or modification time changes: rehashing on every join
// would be work outside the donor's share, as idle sessions rotate.
func (f *tileFile) fetchVerified(ctx context.Context, deps sliceDeps, tiles []manifest.Tile) error {
	for range 2 {
		missing := missingBytes(f.path, tiles)
		if err := checkFreeSpace(deps, f.dir, missing); err != nil {
			return err
		}
		on := func() error { return nil }
		if missing > 0 {
			on = func() error { return donatedDownloadOn(deps.gov) }
		}
		if err := whileAllowed(ctx, on, func(ctx context.Context) error {
			return deps.fetch(ctx, f.modelID, f.path, tiles)
		}); err != nil {
			return err
		}
		// Taken before hashing, so that a write during it is noticed later.
		info, err := sliceFileInfo(f.path)
		if err != nil {
			return err
		}
		if missing > 0 || !unchanged(f.info, info) {
			f.hashed = nil
		}
		f.info = info
		bad := 0
		for _, t := range tiles {
			if f.hashed[t.Offset] {
				continue
			}
			failed, err := deps.verify(ctx, f.path, []manifest.Tile{t})
			if err != nil {
				return err
			}
			if len(failed) > 0 {
				bad++
				continue
			}
			if f.hashed == nil {
				f.hashed = map[uint64]bool{}
			}
			f.hashed[t.Offset] = true
		}
		if bad == 0 {
			return nil
		}
		log.Printf("shared donor: %d slice tiles failed verification", bad)
	}
	return errors.New("the model slice failed verification twice")
}

// missingBytes is the size of the tiles a fetch would download.
func missingBytes(path string, tiles []manifest.Tile) uint64 {
	var held map[string]bool
	// A record outlives a slice that was deleted, and then names nothing.
	if _, err := os.Stat(path); err == nil {
		held = download.SliceRecord(path)
	}
	var missing uint64
	for _, t := range tiles {
		if !held[t.ID] {
			missing += t.Length
		}
	}
	return missing
}

// checkFreeSpace refuses a download that would leave less of the disk free
// than the envelope keeps, the floor the donor cache also holds to.
func checkFreeSpace(deps sliceDeps, dir string, missing uint64) error {
	if missing == 0 {
		return nil
	}
	// The directory is made by the first fetch.
	for {
		if _, err := os.Stat(dir); err == nil || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	total, free := deps.disk(dir)
	var floor uint64
	pct := deps.gov.Envelope().Resources.Disk.MaxFreePct
	if total > 0 && pct > 0 {
		floor = total / 100 * uint64(pct)
	}
	if free >= floor && missing <= free-floor {
		return nil
	}
	const mib = 1 << 20
	return fmt.Errorf("not enough free space on this disk: the download needs %d MiB, %d MiB are free, and Shared mode leaves %d%% of the disk (%d MiB) free",
		(missing+mib-1)/mib, free/mib, pct, (floor+mib-1)/mib)
}

// pruneSlices removes the slice directories beside current but not in keep, left
// by earlier manifests or models: nothing else deletes them, and they count against the
// disk limit. Only real directories inside the slices directory are removed.
func pruneSlices(current string, keep ...string) {
	root := filepath.Dir(current)
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		log.Printf("shared donor: old model slices not removed: %v", err)
		return
	}
	for _, e := range entries {
		if e.IsDir() && e.Name() != filepath.Base(current) && !slices.Contains(keep, filepath.Join(root, e.Name())) {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				log.Printf("shared donor: old model slice not removed: %v", err)
			}
		}
	}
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
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
		total += allocatedBytes(path, info)
		return nil
	})
	return total, err
}
