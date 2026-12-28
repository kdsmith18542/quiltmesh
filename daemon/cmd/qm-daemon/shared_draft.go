package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// donorDraft is the small model a chain's first donor guesses with. It is an
// extra: without it the donor guesses from the conversation as others do.
type donorDraft struct {
	chainplan.Draft
	tiles tileFile
	// path is the verified file, empty until there is one.
	path atomic.Pointer[string]
	// off is set once the draft could not be fetched.
	off atomic.Bool
}

// setupDraft adds the model's draft, if it has one, to a plan that holds the
// first layers. root is the directory of the slices.
func (c *chainPlan) setupDraft(modelID, root string) error {
	c.draft = nil
	if c.HeldStart != 0 || c.HeldEnd == 0 || c.slicePath == "" {
		return nil
	}
	d, err := chainplan.DraftFor(modelID)
	if err != nil || d == nil {
		return err
	}
	dir := filepath.Join(root, "draft-"+d.ID)
	c.draft = &donorDraft{Draft: *d, tiles: tileFile{modelID: d.ID, dir: dir, path: filepath.Join(dir, "draft.gguf")}}
	return nil
}

// dropDraft takes the draft out of a plan that has not started and frees its disk.
func (c *chainPlan) dropDraft() error {
	d := c.draft
	if d == nil {
		return nil
	}
	c.draft = nil
	return os.RemoveAll(d.tiles.dir)
}

// draftMemory is the memory the plan's draft takes, 0 without one.
func (c *chainPlan) draftMemory() uint64 {
	if c == nil || c.draft == nil || c.draft.off.Load() {
		return 0
	}
	return c.draft.Memory
}

// draftPath is the draft's file, empty while there is none to use.
func (c *chainPlan) draftPath() string {
	if c.draftMemory() == 0 {
		return ""
	}
	if p := c.draft.path.Load(); p != nil {
		return *p
	}
	return ""
}

// prepareDraft fetches and verifies the draft. Only a pause or the end of ctx
// is an error: a donor whose draft cannot be had serves without it.
func (p *sharedDonorPlan) prepareDraft(ctx context.Context, deps sliceDeps) error {
	if p.Chain == nil || p.Chain.draftMemory() == 0 {
		return nil
	}
	d := p.Chain.draft
	if path, ok := deps.localModel(d.ID); ok {
		d.path.Store(&path)
		return os.RemoveAll(d.tiles.dir)
	}
	d.path.Store(nil)
	err := whileAllowed(ctx, deps.allowed, func(ctx context.Context) error {
		missing := missingBytes(d.tiles.path, d.Tiles)
		if err := checkSliceLimit(deps, filepath.Dir(d.tiles.dir), missing, "the guessing model needs"); err != nil {
			return err
		}
		if missing > 0 {
			log.Printf("shared donor: downloading %d MiB for the guessing model %s", (missing+(1<<20)-1)>>20, d.ID)
		}
		return d.tiles.fetchVerified(ctx, deps, d.Tiles)
	})
	switch {
	case err == nil:
		d.path.Store(&d.tiles.path)
		return nil
	case errors.Is(err, errSlicePaused) || ctx.Err() != nil:
		return err
	}
	log.Printf("shared donor: serving without the guessing model: %v", err)
	d.off.Store(true)
	return nil
}

// admitWithDraft asks admit for the memory of the draft too if offer is for a
// chain's first stage. Where that is refused it asks for the stage alone. It
// returns the draft's file if the stage may use it.
func (c *chainPlan) admitWithDraft(offer *sharedproto.Message, req governor.AdmissionRequest,
	admit func(governor.AdmissionRequest) bool) (draft string, ok bool) {
	if path := c.draftPath(); path != "" && offer.StageIndex == 0 && offer.LayerStart == 0 {
		with := req
		with.WeightsBytes += c.draftMemory()
		if admit(with) {
			return path, true
		}
	}
	return "", admit(req)
}

// checkSliceLimit refuses a download of missing bytes that would take the files
// under root over the disk that Shared mode may use.
func checkSliceLimit(deps sliceDeps, root string, missing uint64, what string) error {
	used, err := slicesSize(root)
	if err != nil {
		return err
	}
	if limit := deps.gov.Envelope().Resources.Disk.MaxBytes; missing > 0 && (used > limit || missing > limit-used) {
		const mib = 1 << 20
		return fmt.Errorf("not enough disk space in your Shared mode limit: %s %d MiB more, and model slices already use %d MiB of %d MiB",
			what, (missing+mib-1)/mib, used/mib, limit/mib)
	}
	return nil
}
