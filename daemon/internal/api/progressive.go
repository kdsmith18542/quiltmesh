package api

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/compiler"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

// Draft-first progressive start (Phase 1, SPEC §7): when a chat model has a
// smaller draft in the catalogue, the draft downloads first, chat answers on
// it (labelled as the draft) while the full model downloads, and the full
// model takes over once it is local. Pending plans are persisted so the full
// download resumes after a restart without user action.

// progressivePoll is how often a coordinator checks download progress.
var progressivePoll = 500 * time.Millisecond

// StatusQueued is the synthetic job status of a full model waiting for its
// draft to finish downloading.
const StatusQueued = "queued"

type progressiveState struct {
	mu   sync.Mutex
	runs map[string]context.CancelFunc
}

// DraftView describes the draft model answering for a model that is still
// downloading.
type DraftView struct {
	ModelID string        `json:"modelId"`
	Name    string        `json:"name"`
	Ready   bool          `json:"ready"`
	Job     *download.Job `json:"job,omitempty"`
}

// downloadStartResponse is the full model's job plus, when draft-first start
// applies, the draft's job.
type downloadStartResponse struct {
	download.Job
	Draft *download.Job `json:"draft,omitempty"`
}

// draftFor returns the catalogue draft the compiler pairs with a chat model
// on this device.
func (s *Server) draftFor(id string) (catalog.Entry, bool) {
	e, ok := s.entries[id]
	if !ok || !isChatEntry(e) {
		return catalog.Entry{}, false
	}
	d, ok := compiler.DraftFor(s.device, s.catalog, id, compiler.Request{})
	if !ok || !isChatEntry(d) {
		return catalog.Entry{}, false
	}
	return d, true
}

func isChatEntry(e catalog.Entry) bool {
	c := strings.TrimSpace(e.Manifest.Model.Class)
	return c == "" || c == manifest.ClassChat
}

// localPresent reports whether a model is fully downloaded and its file
// exists.
func (s *Server) localPresent(id string) (store.LocalModel, bool) {
	lm, ok := s.store.LocalModel(id)
	if !ok {
		return store.LocalModel{}, false
	}
	if _, err := os.Stat(lm.Path); err != nil {
		return store.LocalModel{}, false
	}
	return lm, true
}

// progressiveDraftReady returns the local draft that should answer for id:
// only while id is not local and a draft-first plan for it exists.
func (s *Server) progressiveDraftReady(id string) (string, store.LocalModel, bool) {
	if _, ok := s.localPresent(id); ok {
		return "", store.LocalModel{}, false
	}
	p, ok := s.store.Progressive(id)
	if !ok {
		return "", store.LocalModel{}, false
	}
	lm, ok := s.localPresent(p.DraftID)
	if !ok {
		return "", store.LocalModel{}, false
	}
	return p.DraftID, lm, true
}

// startProgressive starts a draft-first download of id when a draft applies,
// returning the full and draft jobs. ok is false when draft-first does not
// apply (no draft, or the full model is already local); the caller then
// starts a plain download.
func (s *Server) startProgressive(id string) (downloadStartResponse, bool, error) {
	if _, ok := s.localPresent(id); ok {
		return downloadStartResponse{}, false, nil
	}
	d, ok := s.draftFor(id)
	if !ok {
		return downloadStartResponse{}, false, nil
	}
	if err := s.store.SetProgressive(id, store.ProgressivePlan{DraftID: d.ID}); err != nil {
		return downloadStartResponse{}, false, err
	}
	resp, err := s.runProgressive(id, d.ID)
	return resp, true, err
}

// runProgressive starts the draft (if needed) and a coordinator that starts
// the full download once the draft is done.
func (s *Server) runProgressive(id, draftID string) (downloadStartResponse, error) {
	resp := downloadStartResponse{}
	if _, ok := s.localPresent(draftID); !ok {
		dj, err := s.downloads.Start(draftID)
		if err != nil {
			// The draft is a bonus: never block the full model on it.
			fj, ferr := s.downloads.Start(id)
			resp.Job = fj
			s.watchFull(id)
			return resp, ferr
		}
		resp.Draft = &dj
	}
	if resp.Draft == nil || resp.Draft.Status == download.StatusDone {
		fj, err := s.downloads.Start(id)
		resp.Job = fj
		if err == nil {
			s.watchFull(id)
		}
		return resp, err
	}
	resp.Job = download.Job{ModelID: id, Status: StatusQueued}
	s.coordinate(id, draftID)
	return resp, nil
}

// coordinate waits for the draft download to stop, then starts the full one.
func (s *Server) coordinate(id, draftID string) {
	ctx := s.beginRun(id)
	go func() {
		t := time.NewTicker(progressivePoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			dj, ok := s.downloads.Job(draftID)
			if ok && (dj.Status == download.StatusDownloading) {
				continue
			}
			// Done, failed, paused or gone: the full model goes ahead.
			if _, err := s.downloads.Start(id); err != nil {
				s.endRun(id)
				return
			}
			s.followFull(ctx, id)
			return
		}
	}()
}

// watchFull clears the plan once the full model is local.
func (s *Server) watchFull(id string) {
	ctx := s.beginRun(id)
	go s.followFull(ctx, id)
}

func (s *Server) followFull(ctx context.Context, id string) {
	defer s.endRun(id)
	t := time.NewTicker(progressivePoll)
	defer t.Stop()
	for {
		if _, ok := s.localPresent(id); ok {
			_ = s.store.ClearProgressive(id)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if j, ok := s.downloads.Job(id); !ok || j.Status == download.StatusError {
			return
		}
	}
}

func (s *Server) beginRun(id string) context.Context {
	s.prog.mu.Lock()
	defer s.prog.mu.Unlock()
	if s.prog.runs == nil {
		s.prog.runs = map[string]context.CancelFunc{}
	}
	if cancel, ok := s.prog.runs[id]; ok {
		cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.prog.runs[id] = cancel
	return ctx
}

func (s *Server) endRun(id string) {
	s.prog.mu.Lock()
	defer s.prog.mu.Unlock()
	delete(s.prog.runs, id)
}

// stopProgressive stops any coordinator for id. With forget, the plan is
// also dropped (cancel/delete); otherwise it is marked paused.
func (s *Server) stopProgressive(id string, forget bool) {
	s.prog.mu.Lock()
	if cancel, ok := s.prog.runs[id]; ok {
		cancel()
		delete(s.prog.runs, id)
	}
	s.prog.mu.Unlock()
	if forget {
		_ = s.store.ClearProgressive(id)
		return
	}
	if p, ok := s.store.Progressive(id); ok && !p.Paused {
		p.Paused = true
		_ = s.store.SetProgressive(id, p)
	}
}

// ResumeProgressive restarts unpaused draft-first downloads recorded before
// a restart, so a model first run on its draft ends up fully local without
// user action. Plans whose full model is already local are cleared.
func (s *Server) ResumeProgressive() {
	if s.downloads == nil {
		return
	}
	for id, p := range s.store.ProgressivePlans() {
		if _, ok := s.entries[id]; !ok {
			_ = s.store.ClearProgressive(id)
			continue
		}
		if _, ok := s.localPresent(id); ok {
			_ = s.store.ClearProgressive(id)
			continue
		}
		if p.Paused {
			continue
		}
		_, _ = s.runProgressive(id, p.DraftID)
	}
}

// draftView is the model view's draft section while a draft-first plan is
// pending.
func (s *Server) draftView(id string) *DraftView {
	if _, ok := s.localPresent(id); ok {
		return nil
	}
	p, ok := s.store.Progressive(id)
	if !ok {
		return nil
	}
	v := &DraftView{ModelID: p.DraftID}
	if e, ok := s.entries[p.DraftID]; ok {
		v.Name = e.Name
	}
	_, v.Ready = s.localPresent(p.DraftID)
	if j, ok := s.downloads.Job(p.DraftID); ok {
		jj := j
		v.Job = &jj
	}
	return v
}
