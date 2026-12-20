package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

var errCachePopulationSkipped = errors.New("donor cache population not eligible")

// donorSliceCachePopulator automatically populates the opted-in donor cache
// with verified manifest files after a successful Shared donor execution.
// It only runs while Shared mode and the Disk/StorageCache resource are
// enabled, never copies prompts/replies, and skips concurrent duplicate work.
type donorSliceCachePopulator struct {
	entries  map[string]catalog.Entry
	store    *store.Store
	cache    *cache.Manager
	gov      governor.Controller
	activity *activity.Log

	mu       sync.Mutex
	inflight map[string]bool
}

func newDonorSliceCachePopulator(entries []catalog.Entry, st *store.Store, cacheMgr *cache.Manager, gov governor.Controller, log *activity.Log) *donorSliceCachePopulator {
	byID := make(map[string]catalog.Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	return &donorSliceCachePopulator{
		entries: byID, store: st, cache: cacheMgr, gov: gov, activity: log,
		inflight: map[string]bool{},
	}
}

// onSharedComplete schedules one bounded background cache population for a
// completed Shared execution. Errors are metadata-only and never affect the
// already-completed donor response.
func (p *donorSliceCachePopulator) onSharedComplete(_ context.Context, modelID string) {
	if p == nil || modelID == "" {
		return
	}
	p.mu.Lock()
	if p.inflight[modelID] {
		p.mu.Unlock()
		return
	}
	p.inflight[modelID] = true
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.inflight, modelID)
			p.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_ = p.populate(ctx, modelID)
	}()
}

func cachePopulationReason(err error) string {
	switch {
	case errors.Is(err, cache.ErrTooLarge):
		return "quota"
	case errors.Is(err, cache.ErrFreeSpaceReserve):
		return "free_space"
	case errors.Is(err, cache.ErrSliceUnavailable), errors.Is(err, errCachePopulationSkipped):
		return "verify_failed"
	default:
		return "populate_failed"
	}
}

func (p *donorSliceCachePopulator) record(outcome, reason string, manifestRef string, bytes uint64) {
	if p == nil || p.activity == nil {
		return
	}
	ev := activity.Event{Kind: "cache", Outcome: outcome, Reason: reason, Manifest: manifestRef, Bytes: bytes}
	_ = p.activity.Add(ev)
}

// populate copies verified local files for modelID into the donor cache as a
// whole-model slice. Future pipeline-stage executors can call cache.PopulateSlice
// with a stage id through the same helper.
func (p *donorSliceCachePopulator) populate(ctx context.Context, modelID string) error {
	if p == nil || p.entries == nil || p.store == nil || p.cache == nil || p.gov == nil {
		return errCachePopulationSkipped
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	env := p.gov.Envelope()
	if !env.SharedMode || !env.Resources.Disk.Enabled {
		return errCachePopulationSkipped
	}
	entry, ok := p.entries[modelID]
	if !ok || !entry.Manifest.License.Redistribute {
		return errCachePopulationSkipped
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		return errCachePopulationSkipped
	}
	local, ok := p.store.LocalModel(modelID)
	if !ok {
		p.record("failed", "not_local", digest, 0)
		return errCachePopulationSkipped
	}
	paths, err := localManifestPaths(&entry.Manifest, local)
	if err != nil {
		p.record("failed", "verify_failed", digest, 0)
		return err
	}
	cached, _, err := p.cache.PopulateSlice(&entry.Manifest, "", paths)
	if err != nil {
		p.record("failed", cachePopulationReason(err), digest, 0)
		return err
	}
	p.record("populated", "", digest, cached.Size)
	return nil
}

func localManifestPaths(m *manifest.Manifest, local store.LocalModel) (map[string]string, error) {
	if m == nil || len(m.Files) == 0 {
		return nil, cache.ErrSliceUnavailable
	}
	paths := make(map[string]string, len(m.Files))
	if len(m.Files) == 1 {
		path := ""
		if len(local.Files) > 0 && local.Files[0].Path != "" {
			path = local.Files[0].Path
		} else if local.Path != "" {
			path = local.Path
		}
		if path == "" {
			return nil, cache.ErrSliceUnavailable
		}
		paths[m.Files[0].Path] = path
		return paths, nil
	}
	byBase := make(map[string]string, len(local.Files))
	for _, f := range local.Files {
		if f.Path != "" {
			byBase[filepath.Base(f.Path)] = f.Path
		}
	}
	for _, mf := range m.Files {
		path := byBase[mf.Path]
		if path == "" {
			return nil, cache.ErrSliceUnavailable
		}
		paths[mf.Path] = path
	}
	return paths, nil
}
