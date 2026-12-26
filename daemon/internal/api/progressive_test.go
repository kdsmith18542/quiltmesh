package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

const (
	fullID  = "qwen3-8b-q4km"
	draftID = "qwen3-0.6b-q8"
)

func fastProgressive(t *testing.T) {
	t.Helper()
	old := progressivePoll
	progressivePoll = 5 * time.Millisecond
	t.Cleanup(func() { progressivePoll = old })
}

func (f *fakeDownloads) finish(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[id] = download.Job{ModelID: id, Status: download.StatusDone, Progress: 100, TotalBytes: 100, BytesDone: 100}
}

func markLocal(t *testing.T, env testEnv, id string) string {
	t.Helper()
	p := filepath.Join(env.dir, id+".gguf")
	if err := writeFile(p, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{ID: id, Path: p, Size: 11, SHA256: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func answeredBy(t *testing.T, sse string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(sse, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || !strings.Contains(data, "answeredBy") {
			continue
		}
		var ev struct {
			AnsweredBy map[string]any `json:"answeredBy"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		return ev.AnsweredBy
	}
	t.Fatalf("no answeredBy event in %q", sse)
	return nil
}

func TestProgressiveDraftFirstLifecycle(t *testing.T) {
	fastProgressive(t)
	env := setup(t)
	h := env.srv.Handler()

	w := request(h, http.MethodPost, "/api/models/"+fullID+"/download", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	var resp downloadStartResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != StatusQueued || resp.Draft == nil || resp.Draft.ModelID != draftID {
		t.Fatalf("start response = %+v", resp)
	}
	if p, ok := env.st.Progressive(fullID); !ok || p.DraftID != draftID {
		t.Fatalf("plan = %+v %v", p, ok)
	}
	if _, ok := env.dl.Job(fullID); ok {
		t.Fatal("full download started before the draft finished")
	}

	// Model view: queued full job plus the draft section.
	var mv ModelView
	if err := json.Unmarshal(request(h, http.MethodGet, "/api/models/"+fullID, "").Body.Bytes(), &mv); err != nil {
		t.Fatal(err)
	}
	if mv.Job == nil || mv.Job.Status != StatusQueued || mv.Draft == nil || mv.Draft.Ready {
		t.Fatalf("model view = %+v draft=%+v", mv.Job, mv.Draft)
	}

	// Before the draft is local, chat on the full model is refused.
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	if w := request(h, http.MethodPost, "/api/models/"+fullID+"/chat", body); w.Code != http.StatusConflict {
		t.Fatalf("chat with nothing local = %d", w.Code)
	}

	// Draft finishes: the coordinator starts the full download.
	draftPath := markLocal(t, env, draftID)
	env.dl.finish(draftID)
	waitFor(t, "full download start", func() bool { _, ok := env.dl.Job(fullID); return ok })

	// Chat answers on the draft and says so.
	w = request(h, http.MethodPost, "/api/models/"+fullID+"/chat", body)
	if w.Code != http.StatusOK {
		t.Fatalf("draft chat = %d %s", w.Code, w.Body)
	}
	ab := answeredBy(t, w.Body.String())
	if ab["modelId"] != draftID || ab["draft"] != true || ab["forModelId"] != fullID {
		t.Fatalf("answeredBy = %v", ab)
	}
	if env.ex.path != draftPath {
		t.Fatalf("executor ran %q, want draft %q", env.ex.path, draftPath)
	}
	if draft, _ := catalog.Get(draftID); draft.Sampling == nil || env.ex.sampling != draft.Sampling {
		t.Fatalf("sampling = %+v, want the draft's %+v", env.ex.sampling, draft.Sampling)
	}

	// Full model lands: the plan clears and chat switches without user action.
	fullPath := markLocal(t, env, fullID)
	env.dl.finish(fullID)
	waitFor(t, "plan cleared", func() bool { _, ok := env.st.Progressive(fullID); return !ok })
	w = request(h, http.MethodPost, "/api/models/"+fullID+"/chat", body)
	ab = answeredBy(t, w.Body.String())
	if ab["modelId"] != fullID || ab["draft"] != false {
		t.Fatalf("answeredBy after full = %v", ab)
	}
	if env.ex.path != fullPath {
		t.Fatalf("executor ran %q, want full %q", env.ex.path, fullPath)
	}
}

func TestProgressiveDraftAlreadyLocalStartsFullAtOnce(t *testing.T) {
	fastProgressive(t)
	env := setup(t)
	markLocal(t, env, draftID)
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/"+fullID+"/download", "")
	var resp downloadStartResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != download.StatusDownloading || resp.Draft != nil {
		t.Fatalf("start response = %+v", resp)
	}
	if _, ok := env.st.Progressive(fullID); !ok {
		t.Fatal("plan not recorded; chat could not fall back to the draft")
	}
}

func TestProgressiveOptOutAndNoDraft(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	w := request(h, http.MethodPost, "/api/models/"+fullID+"/download?draft=0", "")
	var resp downloadStartResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Status != download.StatusDownloading || resp.Draft != nil {
		t.Fatalf("opt-out response = %+v", resp)
	}
	if _, ok := env.st.Progressive(fullID); ok {
		t.Fatal("opt-out recorded a plan")
	}
	// The small model has no draft of its own.
	w = request(h, http.MethodPost, "/api/models/"+draftID+"/download", "")
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Draft != nil {
		t.Fatalf("draft model got a draft: %+v", resp)
	}
	if _, ok := env.st.Progressive(draftID); ok {
		t.Fatal("plan recorded for a model without a draft")
	}
}

func TestProgressivePauseCancelAndResume(t *testing.T) {
	fastProgressive(t)
	env := setup(t)
	h := env.srv.Handler()
	request(h, http.MethodPost, "/api/models/"+fullID+"/download", "")

	// Pause keeps the plan but marks it paused: no automatic resume.
	request(h, http.MethodPost, "/api/models/"+fullID+"/pause", "")
	if p, ok := env.st.Progressive(fullID); !ok || !p.Paused {
		t.Fatalf("after pause plan = %+v %v", p, ok)
	}
	env.dl.Cancel(draftID)
	env.srv.ResumeProgressive()
	if _, ok := env.dl.Job(draftID); ok {
		t.Fatal("paused plan resumed automatically")
	}

	// An unpaused plan from before a restart resumes on its own.
	if err := env.st.SetProgressive(fullID, store.ProgressivePlan{DraftID: draftID}); err != nil {
		t.Fatal(err)
	}
	env.srv.ResumeProgressive()
	if _, ok := env.dl.Job(draftID); !ok {
		t.Fatal("unpaused plan did not resume the draft download")
	}
	env.dl.finish(draftID)
	markLocal(t, env, draftID)
	waitFor(t, "full download after resume", func() bool { _, ok := env.dl.Job(fullID); return ok })

	// Cancel forgets the plan; chat no longer falls back to the draft.
	request(h, http.MethodPost, "/api/models/"+fullID+"/cancel", "")
	if _, ok := env.st.Progressive(fullID); ok {
		t.Fatal("cancel kept the plan")
	}
	w := request(h, http.MethodPost, "/api/models/"+fullID+"/chat", `{"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("chat after cancel = %d", w.Code)
	}
}
