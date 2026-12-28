package infer

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

type guardBox struct {
	mu    sync.Mutex
	state governor.GuardState
}

func (b *guardBox) get() governor.GuardState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *guardBox) set(fn func(*governor.GuardState)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(&b.state)
}

type sharedFixture struct {
	manager   *Manager
	gov       *governor.Governor
	lease     governor.Lease
	spec      SharedSpec
	guards    *guardBox
	modelPath string
	stateDir  string
}

func newSharedFixture(t *testing.T, delayMS string, mutate func(*governor.Envelope)) *sharedFixture {
	t.Helper()
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	if delayMS != "" {
		t.Setenv("QM_FAKE_LLAMA_DELAY_MS", delayMS)
	}
	now := time.Now()
	env := governor.DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.GPU.Enabled = true
	env.LeaseMs = 10000
	env.Resources.GPU.BurstMs = 250
	if mutate != nil {
		mutate(&env)
	}
	gov, err := governor.New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := gov.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	gb := &guardBox{state: governor.GuardState{
		IdleKnown:  true,
		IdleFor:    10 * time.Minute,
		PowerKnown: true, MeteredKnown: true,
	}}
	stateDir := t.TempDir()
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        stateDir,
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
		Governor:        gov,
		SharedGuards:    gb.get,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	spec := SharedSpec{
		LeaseID: lease.ID,
		Request: governor.AdmissionRequest{
			Resource:             governor.ResourceGPU,
			WeightsBytes:         100 << 20,
			KV:                   governor.KVConfig{Layers: 2, KVHeads: 2, HeadDim: 32, Dtype: "f16"},
			ContextTokens:        512,
			BatchTokens:          64,
			MaxOutputTokens:      32,
			ActivationPeakBytes:  10 << 20,
			RuntimeOverheadBytes: 10 << 20,
			FirstQuantum:         2 * time.Millisecond,
			WaitDeadline:         0,
		},
		Limits: governor.AdmissionLimits{
			MaxContextTokens: 1024,
			MaxBatchTokens:   128,
			MaxOutputTokens:  64,
			MaxFirstQuantum:  50 * time.Millisecond,
		},
	}
	return &sharedFixture{manager: m, gov: gov, lease: lease, spec: spec, guards: gb, modelPath: modelPath, stateDir: stateDir}
}

func TestChatSharedFailsClosedWithoutGovernorOrGuards(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs := []Message{{Role: "user", Content: "QM-CANARY-PROMPT-shared"}}
	// No governor/guards configured: Shared execution fails closed.
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: os.Args[0], ContextSize: 1024, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	err = m.ChatShared(context.Background(), "m", modelPath, SharedSpec{}, msgs, func(string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "governor or guard state unavailable") {
		t.Fatalf("ChatShared without governor error = %v", err)
	}
	if strings.Contains(err.Error(), "QM-CANARY") {
		t.Fatal("error leaked prompt canary")
	}

	// Local inference Chat is excluded from donation caps and does not need
	// the governor (even if Shared guards would fail closed).
	localGov, err := governor.New(governor.DefaultEnvelope(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m2, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
		Governor:        localGov,
		SharedGuards: func() governor.GuardState {
			return governor.GuardState{PowerKnown: true, MeteredKnown: true, OnBattery: true, Foreground: true}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	var got strings.Builder
	if err := m2.Chat(context.Background(), "m-local", modelPath, msgs, nil, Notices{}, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("local Chat failed while Shared guards would deny: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("local reply = %q", got.String())
	}
}

func TestChatSharedAdmissionDenials(t *testing.T) {
	f := newSharedFixture(t, "0", nil)
	msgs := []Message{{Role: "user", Content: "QM-CANARY-PROMPT-denied"}}
	call := func(spec SharedSpec) error {
		return f.manager.ChatShared(context.Background(), "m", f.modelPath, spec, msgs, func(string) error { return nil })
	}
	// Missing lease.
	bad := f.spec
	bad.LeaseID = ""
	if err := call(bad); err == nil || !strings.Contains(err.Error(), "lease_required") {
		t.Fatalf("missing lease error = %v", err)
	}
	// Policy bounds.
	bad = f.spec
	bad.Limits.MaxContextTokens = 128
	if err := call(bad); err == nil || !strings.Contains(err.Error(), "context_exceeded") {
		t.Fatalf("context error = %v", err)
	}
	// Memory cap (GPU VRAM default 1 GiB).
	bad = f.spec
	bad.Request.WeightsBytes = 4 << 30
	if err := call(bad); err == nil || !strings.Contains(err.Error(), "memory_exceeded") {
		t.Fatalf("memory error = %v", err)
	}
	// Guard denial: foreground.
	f.guards.set(func(g *governor.GuardState) { g.Foreground = true })
	if err := call(f.spec); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Fatalf("foreground error = %v", err)
	}
	f.guards.set(func(g *governor.GuardState) { g.Foreground = false })
	// Duty budget exhausted before admission: consume the whole GPU burst.
	if _, err := f.gov.Debit(governor.ResourceGPU, time.Now(), 250*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := call(f.spec); err == nil || !strings.Contains(err.Error(), "duty_budget") {
		t.Fatalf("exhausted duty error = %v", err)
	}
}

func TestChatSharedStreamsAndPreemptsAtQuantumBoundaries(t *testing.T) {
	f := newSharedFixture(t, "3", nil)
	const promptCanary = "QM-SHARED-EXEC-CANARY-PROMPT-4a9c"
	msgs := []Message{{Role: "user", Content: promptCanary}}

	// Successful stream consumes duty budget and never persists prompt text.
	var got strings.Builder
	if err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, msgs, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("ChatShared success failed: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("shared reply = %q", got.String())
	}
	snap := f.gov.Snapshot(time.Now())
	if snap.GPU.WindowSpent <= 0 {
		t.Fatalf("shared execution did not debit GPU duty bucket: %+v", snap.GPU)
	}
	if err := filepath.Walk(f.stateDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), promptCanary) {
			t.Fatalf("shared prompt canary persisted in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Foreground preemption mid-stream stops before the next delta.
	f2 := newSharedFixture(t, "20", nil)
	deltas := 0
	err := f2.manager.ChatShared(context.Background(), "m", f2.modelPath, f2.spec, msgs, func(string) error {
		deltas++
		f2.guards.set(func(g *governor.GuardState) { g.Foreground = true })
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Fatalf("foreground preemption error = %v", err)
	}
	if deltas != 1 {
		t.Fatalf("foreground delivered %d deltas, want 1", deltas)
	}

	// Shared -> Local mid-stream revokes leases and stops the next quantum.
	f3 := newSharedFixture(t, "20", nil)
	deltas = 0
	err = f3.manager.ChatShared(context.Background(), "m", f3.modelPath, f3.spec, msgs, func(string) error {
		deltas++
		next := f3.gov.Envelope()
		next.SharedMode = false
		if _, applyErr := f3.gov.ApplyUIUpdate(next, time.Now()); applyErr != nil {
			t.Fatalf("leave Shared mid-stream: %v", applyErr)
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "shared_mode_off") {
		t.Fatalf("mode-boundary preemption error = %v", err)
	}
	if deltas != 1 {
		t.Fatalf("mode-boundary delivered %d deltas, want 1", deltas)
	}
	if snap := f3.gov.Snapshot(time.Now()); snap.ActiveLeases != 0 || snap.Envelope.SharedMode {
		t.Fatalf("Shared off did not revoke/mark envelope: %+v", snap)
	}

	// Lease revocation/expiry mid-stream stops the next quantum.
	f4 := newSharedFixture(t, "20", nil)
	deltas = 0
	err = f4.manager.ChatShared(context.Background(), "m", f4.modelPath, f4.spec, msgs, func(string) error {
		deltas++
		f4.gov.RevokeLease(f4.lease.ID)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "lease_") {
		t.Fatalf("lease preemption error = %v", err)
	}
	if deltas != 1 {
		t.Fatalf("lease preemption delivered %d deltas, want 1", deltas)
	}

	// Duty budget exhaustion mid-stream stops the next quantum: burst 200ms,
	// 300ms between deltas -> first quantum passes, second is refused.
	f5 := newSharedFixture(t, "300", func(env *governor.Envelope) {
		env.Resources.GPU.BurstMs = 200
	})
	deltas = 0
	err = f5.manager.ChatShared(context.Background(), "m", f5.modelPath, f5.spec, msgs, func(string) error {
		deltas++
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "duty_budget") {
		t.Fatalf("duty preemption error = %v", err)
	}
	if deltas != 1 {
		t.Fatalf("duty preemption delivered %d deltas, want 1", deltas)
	}
}

type trackingController struct {
	governor.Controller
	mu        sync.Mutex
	tracked   []trackedProcessCall
	untracked []int
	trackErr  error
}

type trackedProcessCall struct {
	leaseID string
	pid     int
}

func (t *trackingController) TrackProcess(leaseID string, pid int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.trackErr != nil {
		return t.trackErr
	}
	t.tracked = append(t.tracked, trackedProcessCall{leaseID: leaseID, pid: pid})
	return nil
}

func (t *trackingController) UntrackProcess(pid int) {
	t.mu.Lock()
	t.untracked = append(t.untracked, pid)
	t.mu.Unlock()
}

func TestChatSharedRegistersProcessWithResourceMonitor(t *testing.T) {
	f := newSharedFixture(t, "0", nil)
	tracker := &trackingController{Controller: f.gov}
	f.manager.cfg.Governor = tracker
	msgs := []Message{{Role: "user", Content: "shared tracking"}}
	var got strings.Builder
	if err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, msgs, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("ChatShared with tracker failed: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("shared reply = %q", got.String())
	}
	pid := f.manager.shared.pid()
	tracker.mu.Lock()
	tracked := append([]trackedProcessCall(nil), tracker.tracked...)
	untracked := append([]int(nil), tracker.untracked...)
	tracker.mu.Unlock()
	if len(tracked) != 1 || tracked[0].leaseID != f.lease.ID || tracked[0].pid != pid || pid <= 0 {
		t.Fatalf("tracked processes = %+v pid=%d lease=%s", tracked, pid, f.lease.ID)
	}
	if len(untracked) != 1 || untracked[0] != pid {
		t.Fatalf("untracked processes = %v, want [%d]", untracked, pid)
	}

	// Registration failure fails closed before streaming any delta.
	f2 := newSharedFixture(t, "0", nil)
	failing := &trackingController{Controller: f2.gov, trackErr: errors.New("monitor unavailable")}
	f2.manager.cfg.Governor = failing
	deltas := 0
	err := f2.manager.ChatShared(context.Background(), "m", f2.modelPath, f2.spec, msgs, func(string) error {
		deltas++
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "resource monitor tracking failed") {
		t.Fatalf("tracking failure error = %v", err)
	}
	if deltas != 0 {
		t.Fatalf("tracking failure streamed %d deltas, want 0", deltas)
	}
	failing.mu.Lock()
	untrackedCount := len(failing.untracked)
	failing.mu.Unlock()
	if untrackedCount != 0 {
		t.Fatalf("failed registration untracked %d processes", untrackedCount)
	}
	f2.manager.mu.Lock()
	shared := f2.manager.shared
	f2.manager.mu.Unlock()
	if shared != nil {
		t.Fatal("failed registration left Shared executor running unmetered")
	}
}

func TestChatSharedRecordsMetadataOnlyActivity(t *testing.T) {
	f := newSharedFixture(t, "0", nil)
	logPath := filepath.Join(t.TempDir(), "activity.json")
	actLog, err := activity.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	f.manager.cfg.Activity = actLog
	const promptCanary = "QM-ACTIVITY-INFERENCE-CANARY-8b41"
	const replyCanary = "QM-ACTIVITY-REPLY-CANARY-2d77"
	t.Setenv("QM_FAKE_LLAMA_REPLY", replyCanary)
	msgs := []Message{{Role: "user", Content: promptCanary}}
	var got strings.Builder
	if err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, msgs, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("ChatShared: %v", err)
	}
	events := actLog.List(10)
	if len(events) != 1 || events[0].Kind != "inference" || events[0].Outcome != "completed" || events[0].DurationMs < 0 {
		t.Fatalf("inference completion activity = %+v", events)
	}
	// An admission denial records only the content-free reason code.
	f.guards.set(func(g *governor.GuardState) { g.Foreground = true })
	if err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, msgs, func(string) error { return nil }); err == nil {
		t.Fatal("expected foreground denial")
	}
	events = actLog.List(10)
	if len(events) != 2 || events[0].Kind != "inference" || events[0].Outcome != "denied" || events[0].Reason != "foreground" {
		t.Fatalf("denial activity = %+v", events)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{promptCanary, replyCanary} {
		if strings.Contains(string(raw), canary) {
			t.Fatalf("activity log persisted content canary %q", canary)
		}
	}
	if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("activity log mode = %v err=%v", info.Mode().Perm(), err)
	}
}

func TestChatSharedStaysInCappedScopeAndNeverUsesLocalExecutorBroker(t *testing.T) {
	f := newSharedFixture(t, "0", nil)
	f.manager.cfg.LocalExecutorEndpoint = "unix:/nonexistent-local-executor"
	// A bogus local cgroup path must be ignored by Shared execution: the
	// Shared executor stays in the daemon's capped scope rather than moving
	// to the uncapped Local-inference cgroup.
	f.manager.cfg.LocalCgroupProcs = "/sys/fs/cgroup/quiltmesh-nonexistent-local-scope/cgroup.procs"
	msgs := []Message{{Role: "user", Content: "shared-call"}}
	var got strings.Builder
	if err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, msgs, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("ChatShared unexpectedly used local broker or cgroup: %v", err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("shared reply = %q", got.String())
	}
	// Local Chat with a configured but unavailable broker fails closed rather
	// than silently falling back to a capped direct process.
	if err := f.manager.Chat(context.Background(), "m", f.modelPath, msgs, nil, Notices{}, func(string) error { return nil }); err == nil || !strings.Contains(err.Error(), "local executor helper unavailable") {
		t.Fatalf("local Chat with unavailable broker err = %v", err)
	}
	time.Sleep(10 * time.Millisecond)
}

func TestP3P6SharedCanarySweepLogsStateAndErrors(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	const promptCanary = "QM-P3-SHARED-PROMPT-7a1e93"
	const replyCanary = "QM-P6-SHARED-REPLY-c41b08"
	f := newSharedFixture(t, "0", nil)
	t.Setenv("QM_FAKE_LLAMA_REPLY", replyCanary)
	var logBuf strings.Builder
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	msgs := []Message{{Role: "user", Content: promptCanary}}
	var got strings.Builder
	if err := f.manager.ChatShared(context.Background(), "m-shared-privacy", f.modelPath, f.spec, msgs, func(d string) error {
		got.WriteString(d)
		return nil
	}); err != nil {
		t.Fatalf("ChatShared failed: %v", err)
	}
	if got.String() != replyCanary {
		t.Fatalf("shared reply = %q, want reply canary", got.String())
	}

	// Error/refusal path must stay content-free too.
	f.guards.set(func(g *governor.GuardState) { g.Foreground = true })
	err := f.manager.ChatShared(context.Background(), "m-shared-privacy-denied", f.modelPath, f.spec, msgs, func(string) error { return nil })
	if err == nil {
		t.Fatal("expected foreground refusal")
	}
	for _, canary := range []string{promptCanary, replyCanary} {
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("error leaked canary %q: %v", canary, err)
		}
	}
	f.manager.mu.Lock()
	sharedLog := ""
	if f.manager.shared != nil && f.manager.shared.log != nil {
		sharedLog = f.manager.shared.log.String()
	}
	socketDir := ""
	if f.manager.shared != nil {
		socketDir = f.manager.shared.dir
	}
	f.manager.mu.Unlock()
	for label, text := range map[string]string{
		"log output":       logBuf.String(),
		"shared executor":  sharedLog,
		"foreground error": err.Error(),
	} {
		if strings.Contains(text, "QM-P3-SHARED") || strings.Contains(text, "QM-P6-SHARED") {
			t.Fatalf("%s leaked shared prompt/reply canary: %q", label, text)
		}
	}
	if socketDir != "" {
		_ = filepath.WalkDir(socketDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), replyCanary) {
				t.Fatalf("socket dir %s persisted prompt/reply canary", path)
			}
			return nil
		})
	}
	if err := filepath.WalkDir(f.stateDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), replyCanary) {
			t.Fatalf("state file %s persisted prompt/reply canary", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The whole embedding forward runs after the only pre-work checkpoint; it
// must still be charged against the duty cap.
func TestEmbedSharedChargesForwardTimeToDutyCap(t *testing.T) {
	// The tokens must reach the engine unchanged: turning them back into text
	// would lose or repeat the model's special tokens.
	t.Setenv("QM_FAKE_LLAMA_EMBED_INPUT", "[73,106]")
	t.Setenv("QM_FAKE_LLAMA_EMBED_DELAY_MS", "120")
	f := newSharedFixture(t, "", nil)
	spec := f.spec
	spec.Request.MaxOutputTokens = 1
	vec, err := f.manager.EmbedSharedTokens(context.Background(), "m", f.modelPath, EmbedSharedRequest{
		Spec: spec, Input: []uint64{73, 106}, Pooling: PoolingMean,
	})
	if err != nil {
		t.Fatalf("EmbedSharedTokens: %v", err)
	}
	if len(vec) != 4 {
		t.Fatalf("embedding dim = %d", len(vec))
	}
	if spent := f.gov.Snapshot(time.Now()).GPU.WindowSpent; spent < 100*time.Millisecond {
		t.Fatalf("embedding forward charged %v to the duty cap, want >= 100ms", spent)
	}
}
