package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

type gateExport struct {
	desc      pipeline.Descriptor
	memory    map[string]uint64
	prompt    []uint64
	generated []uint64
	ctxMax    uint32
}

func loadGateStatefulExport(t *testing.T, dir, refPath string) gateExport {
	t.Helper()
	var out gateExport
	rawDesc, err := os.ReadFile(filepath.Join(dir, "descriptor.json"))
	if err != nil {
		t.Fatalf("read descriptor: %v", err)
	}
	if err := json.Unmarshal(rawDesc, &out.desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	type fileDigest struct {
		Path string `json:"path"`
		Size uint64 `json:"size"`
	}
	var files []fileDigest
	rawFiles, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if err != nil {
		t.Fatalf("read files.json: %v", err)
	}
	if err := json.Unmarshal(rawFiles, &files); err != nil {
		t.Fatalf("decode files.json: %v", err)
	}
	allowed := make(map[string]uint64, len(files))
	for _, f := range files {
		allowed[f.Path] = f.Size
	}
	if err := pipeline.Validate(&out.desc, pipeline.ValidateOptions{AllowedFiles: allowed}); err != nil {
		t.Fatalf("descriptor validation: %v", err)
	}
	out.memory, err = pipeline.StageFootprints(&out.desc, allowed)
	if err != nil {
		t.Fatalf("stage footprints: %v", err)
	}
	stateful := 0
	out.ctxMax = ^uint32(0)
	for _, st := range out.desc.Stages {
		if len(st.States) > 0 {
			stateful++
		}
		if st.ContextMax > 0 && st.ContextMax < out.ctxMax {
			out.ctxMax = st.ContextMax
		}
	}
	if stateful == 0 {
		t.Fatal("stateful export has no descriptor state bindings")
	}
	rawRef, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read generation reference: %v", err)
	}
	var ref struct {
		Prompt    []uint64 `json:"prompt"`
		Generated []uint64 `json:"generated"`
	}
	if err := json.Unmarshal(rawRef, &ref); err != nil {
		t.Fatalf("decode generation reference: %v", err)
	}
	if len(ref.Prompt) == 0 || len(ref.Generated) == 0 {
		t.Fatal("generation reference is missing prompt/generated tokens")
	}
	out.prompt, out.generated = ref.Prompt, ref.Generated
	return out
}

func gateTrackerURL(t *testing.T) string {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_TRACKER_URL"))
	if url == "" {
		t.Skip("QM_REAL_MODEL_TRACKER_URL not set")
	}
	return url
}

func gateManifest(t *testing.T) string {
	t.Helper()
	man := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_MANIFEST_DIGEST"))
	if man == "" {
		t.Skip("QM_REAL_MODEL_MANIFEST_DIGEST not set")
	}
	return man
}

func gateStatefulExport(t *testing.T) gateExport {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_STATEFUL_ONNX_DIR"))
	if dir == "" {
		t.Skip("QM_REAL_MODEL_STATEFUL_ONNX_DIR not set")
	}
	ref := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_STATEFUL_GENERATION_JSON"))
	if ref == "" {
		t.Skip("QM_REAL_MODEL_STATEFUL_GENERATION_JSON not set")
	}
	return loadGateStatefulExport(t, dir, ref)
}

func newGateRequester(t *testing.T, trackerURL string) *sharedrequester.Service {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "gate-ledger.json"),
		identity.NodeID(key.Public().(ed25519.PublicKey)), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return &sharedrequester.Service{
		Ledger: ledger, TrackerURLs: []string{trackerURL},
		HTTP: &http.Client{Timeout: 90 * time.Second},
	}
}

func waitForGateRoutes(t *testing.T, trackerURL, manifest string, stages []string) {
	t.Helper()
	client := tracker.NewClient(trackerURL, &http.Client{Timeout: 5 * time.Second})
	deadline := time.Now().Add(25 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		resp, err := client.Routes(ctx, manifest, "")
		cancel()
		seen := map[string]bool{}
		if err == nil {
			for _, r := range resp.Routes {
				if r.Hint.Manifest == manifest {
					seen[r.Hint.Stage] = true
				}
			}
		}
		missing := []string{}
		for _, st := range stages {
			if !seen[st] {
				missing = append(missing, st)
			}
		}
		if len(missing) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker routes missing stages %v (last err=%v)", missing, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func gateStageIDs(desc *pipeline.Descriptor) []string {
	out := make([]string, len(desc.Stages))
	for i, st := range desc.Stages {
		out[i] = st.ID
	}
	return out
}

func checkStatefulGateResponse(t *testing.T, resp *sharedrequester.PipelineResponse, desc *pipeline.Descriptor,
	steps uint64, expected []uint64) {
	t.Helper()
	if resp == nil {
		t.Fatal("nil pipeline response")
	}
	if uint64(len(resp.Stages)) != uint64(len(desc.Stages))*steps {
		t.Fatalf("stage executions = %d, want %d", len(resp.Stages), uint64(len(desc.Stages))*steps)
	}
	for i, sr := range resp.Stages {
		wantStage := desc.Stages[i%len(desc.Stages)].ID
		wantStep := uint32(i/len(desc.Stages) + 1)
		if sr.Stage != wantStage || sr.Receipt == nil || sr.LeaseID == "" || sr.ReceiptID == "" {
			t.Fatalf("stage result %d = %+v, want %s step %d with receipt", i, sr, wantStage, wantStep)
		}
		if steps > 1 && sr.Step != wantStep {
			t.Fatalf("stage result %d step = %d, want %d", i, sr.Step, wantStep)
		}
	}
	for step := uint64(0); step < steps; step++ {
		donors := map[string]bool{}
		for i := 0; i < len(desc.Stages); i++ {
			donors[resp.Stages[int(step)*len(desc.Stages)+i].DonorID] = true
		}
		if len(donors) != len(desc.Stages) {
			t.Fatalf("step %d used %d distinct donors, want %d", step+1, len(donors), len(desc.Stages))
		}
	}
	if steps == 1 {
		if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != expected[0] {
			t.Fatalf("output tokens = %v, want [%d]", resp.OutputTokens, expected[0])
		}
		return
	}
	if resp.DecodeSteps != int(steps) || len(resp.StepOutputs) != int(steps) {
		t.Fatalf("decode metadata steps=%d stepOutputs=%v", resp.DecodeSteps, resp.StepOutputs)
	}
	for i := uint64(0); i < steps; i++ {
		if len(resp.StepOutputs[i]) != 1 || resp.StepOutputs[i][0] != expected[i] {
			t.Fatalf("step %d output = %v, want [%d]", i+1, resp.StepOutputs[i], expected[i])
		}
	}
	if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != expected[steps-1] {
		t.Fatalf("final output tokens = %v, want [%d]", resp.OutputTokens, expected[steps-1])
	}
}

// TestRealModelQwen3MultiDonorThroughputGate measures the stateful Qwen3 0.6B
// ONNX pipeline over real qm-daemon stage donors discovered through a tracker.
// The lab harness runs donors across hosts under default volunteer envelopes
// (10% CPU duty, <=10% RAM cap); see spikes/results/P3e.md for the recorded
// hardware/topology and measured baseline.
func TestRealModelQwen3MultiDonorThroughputGate(t *testing.T) {
	exp := gateStatefulExport(t)
	trackerURL := gateTrackerURL(t)
	manifest := gateManifest(t)
	steps := uint64(4)
	if env := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_DECODE_STEPS")); env != "" {
		v, err := strconv.ParseUint(env, 10, 64)
		if err != nil || v == 0 || v > uint64(len(exp.generated)) {
			t.Fatalf("bad QM_REAL_MODEL_DECODE_STEPS: %v", err)
		}
		steps = v
	}
	if steps > uint64(len(exp.generated)) {
		t.Fatalf("reference has %d generated tokens, need %d", len(exp.generated), steps)
	}
	if uint64(len(exp.prompt))+steps-1 > uint64(exp.ctxMax) {
		t.Fatalf("export context %d too small for %d prompt + %d steps", exp.ctxMax, len(exp.prompt), steps)
	}
	waitForGateRoutes(t, trackerURL, manifest, gateStageIDs(&exp.desc))
	svc := newGateRequester(t, trackerURL)
	run := func() (time.Duration, *sharedrequester.PipelineResponse) {
		start := time.Now()
		resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
			Manifest: manifest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
			PromptTokens: append([]uint64(nil), exp.prompt...), Descriptor: &exp.desc,
			MaxContext: uint64(exp.ctxMax), DeadlineMs: 180000,
			StageMemory: exp.memory, DecodeSteps: steps,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("stateful pipeline request: %v", err)
		}
		checkStatefulGateResponse(t, resp, &exp.desc, steps, exp.generated[:steps])
		return elapsed, resp
	}
	// Warm helper sessions and donor relay connections.
	warmElapsed, _ := run()
	t.Logf("throughput warmup: %.3fs", warmElapsed.Seconds())
	requests := 3
	if env := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_BENCH_REQUESTS")); env != "" {
		v, err := strconv.Atoi(env)
		if err != nil || v <= 0 || v > 20 {
			t.Fatalf("bad QM_REAL_MODEL_BENCH_REQUESTS: %v", err)
		}
		requests = v
	}
	var total time.Duration
	var durations []string
	donors := map[string]bool{}
	for i := 0; i < requests; i++ {
		elapsed, resp := run()
		total += elapsed
		durations = append(durations, fmt.Sprintf("%.3fs", elapsed.Seconds()))
		for _, sr := range resp.Stages {
			donors[sr.DonorID] = true
		}
	}
	tokens := requests * int(steps)
	tokPerSec := float64(tokens) / total.Seconds()
	msPerToken := total.Seconds() * 1000 / float64(tokens)
	t.Logf("Phase 3b throughput gate: requests=%d steps=%d tokens=%d durations=%s mean=%.3fs tokens/s=%.3f ms/token=%.1f distinct_donors=%d",
		requests, steps, tokens, strings.Join(durations, ","), total.Seconds()/float64(requests),
		tokPerSec, msPerToken, len(donors))
	if len(donors) < len(exp.desc.Stages) {
		t.Fatalf("distinct donors across run = %d, want >= %d", len(donors), len(exp.desc.Stages))
	}
}

func killPID(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Kill()
}

func readCompletedLines(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strings.Count(string(raw), "shared donor session completed"), nil
}

func processTicks(pid int) (uint64, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	line := string(raw)
	end := strings.LastIndexByte(line, ')')
	if end < 0 || end+1 >= len(line) {
		return 0, fmt.Errorf("bad /proc/stat")
	}
	fields := strings.Fields(line[end+1:])
	if len(fields) < 13 {
		return 0, fmt.Errorf("short /proc/stat")
	}
	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return 0, err
	}
	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return 0, err
	}
	return utime + stime, nil
}

func findStageHelperChild(t *testing.T, parent int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		// Go's os/exec may fork from any runtime thread, so inspect every
		// thread's children list under the daemon process.
		matches, err := filepath.Glob(filepath.Join("/proc", strconv.Itoa(parent), "task", "*", "children"))
		if err == nil {
			for _, path := range matches {
				raw, rerr := os.ReadFile(path)
				if rerr != nil {
					continue
				}
				for _, field := range strings.Fields(string(raw)) {
					pid, perr := strconv.Atoi(field)
					if perr != nil || pid <= 0 {
						continue
					}
					comm, cerr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
					if cerr == nil && strings.HasPrefix(strings.TrimSpace(string(comm)), "qm-stage-exec") {
						return pid
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("stage helper child for daemon pid %d not found", parent)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRealModelQwen3ChurnResumeGate kills the active head donor mid-stage
// during step 2 of a four-step stateful decode request and verifies the
// requester times out the stalled attempt, recomputes the stage on the
// alternate head donor, excludes the dead donor from later steps, and
// finishes with the exact four-token reference sequence and receipts.
func TestRealModelQwen3ChurnResumeGate(t *testing.T) {
	exp := gateStatefulExport(t)
	trackerURL := gateTrackerURL(t)
	manifest := gateManifest(t)
	pidFile := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_CHURN_PRIMARY_PIDFILE"))
	backupLog := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_CHURN_BACKUP_LOG"))
	if pidFile == "" || backupLog == "" {
		t.Skip("QM_REAL_MODEL_CHURN_PRIMARY_PIDFILE / QM_REAL_MODEL_CHURN_BACKUP_LOG not set")
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("primary pid file: %v", err)
	}
	if _, err := os.Stat(backupLog); err != nil {
		t.Fatalf("backup log: %v", err)
	}
	primaryLog := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_CHURN_PRIMARY_LOG"))
	if primaryLog == "" {
		primaryLog = filepath.Join(filepath.Dir(pidFile), "daemon.log")
	}
	if _, err := os.Stat(primaryLog); err != nil {
		t.Fatalf("primary log: %v", err)
	}
	waitForGateRoutes(t, trackerURL, manifest, gateStageIDs(&exp.desc))
	svc := newGateRequester(t, trackerURL)
	const steps = uint64(4)
	if uint64(len(exp.generated)) < steps {
		t.Fatalf("reference has %d generated tokens, need %d", len(exp.generated), steps)
	}
	requestSteps := func(decodeSteps uint64) (*sharedrequester.PipelineResponse, error) {
		return svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
			Manifest: manifest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
			PromptTokens: append([]uint64(nil), exp.prompt...), Descriptor: &exp.desc,
			MaxContext: uint64(exp.ctxMax), DeadlineMs: 120000,
			StageMemory: exp.memory, DecodeSteps: decodeSteps,
		})
	}
	beforeWarmPrimary, err := readCompletedLines(primaryLog)
	if err != nil {
		t.Fatalf("primary log baseline: %v", err)
	}
	// Warm all helpers and confirm the selected head donor, then wait for the
	// primary donor's completion log so the step-1 churn trigger cannot race
	// the warmup completion line.
	warm, err := requestSteps(1)
	if err != nil {
		t.Fatalf("churn warmup request: %v", err)
	}
	checkStatefulGateResponse(t, warm, &exp.desc, 1, exp.generated[:1])
	warmHead := warm.Stages[len(warm.Stages)-1]
	if warmHead.Stage != "head" {
		t.Fatalf("warmup final stage = %q, want head", warmHead.Stage)
	}
	if want := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_CHURN_PRIMARY_ID")); want != "" && warmHead.DonorID != want {
		t.Fatalf("warmup head donor = %s, want configured primary %s", warmHead.DonorID, want)
	}
	logDeadline := time.Now().Add(5 * time.Second)
	for {
		count, cerr := readCompletedLines(primaryLog)
		if cerr == nil && count > beforeWarmPrimary {
			break
		}
		if time.Now().After(logDeadline) {
			t.Fatalf("warmup primary completion log did not appear (count=%d baseline=%d err=%v)", count, beforeWarmPrimary, cerr)
		}
		time.Sleep(2 * time.Millisecond)
	}
	basePrimaryCompleted, err := readCompletedLines(primaryLog)
	if err != nil {
		t.Fatalf("primary log baseline after warmup: %v", err)
	}
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read primary pid: %v", err)
	}
	primaryPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || primaryPID <= 0 {
		t.Fatalf("bad primary pid %q", strings.TrimSpace(string(pidRaw)))
	}
	helperPID := findStageHelperChild(t, primaryPID)
	baseBackupCompleted, err := readCompletedLines(backupLog)
	if err != nil {
		t.Fatalf("backup log baseline: %v", err)
	}
	type churnResult struct {
		resp *sharedrequester.PipelineResponse
		err  error
		at   time.Time
	}
	done := make(chan churnResult, 1)
	go func() {
		resp, err := requestSteps(steps)
		done <- churnResult{resp: resp, err: err, at: time.Now()}
	}()
	// Wait for step 1's head stage to complete, capture the helper CPU ticks,
	// then kill the donor when the helper starts executing step 2.
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case res := <-done:
			t.Fatalf("churn request finished before kill (err=%v)", res.err)
		default:
		}
		count, cerr := readCompletedLines(primaryLog)
		if cerr == nil && count > basePrimaryCompleted {
			break
		}
		if time.Now().After(deadline) {
			_ = killPID(primaryPID)
			t.Fatal("primary head helper did not complete step 1 before deadline")
		}
		time.Sleep(2 * time.Millisecond)
	}
	step1Ticks, err := processTicks(helperPID)
	if err != nil {
		t.Fatalf("primary helper ticks after step 1: %v", err)
	}
	var killedAt time.Time
	deadline = time.Now().Add(30 * time.Second)
	for killedAt.IsZero() {
		select {
		case res := <-done:
			t.Fatalf("churn request finished before step 2 kill (err=%v)", res.err)
		default:
		}
		ticks, terr := processTicks(helperPID)
		if terr == nil && ticks > step1Ticks {
			killedAt = time.Now()
			if err := killPID(primaryPID); err != nil {
				t.Fatalf("kill primary donor %d: %v", primaryPID, err)
			}
			break
		}
		if time.Now().After(deadline) {
			_ = killPID(primaryPID)
			t.Fatal("primary head helper did not start step 2 before deadline")
		}
		time.Sleep(2 * time.Millisecond)
	}
	var backupAt time.Time
	deadline = time.Now().Add(20 * time.Second)
	for backupAt.IsZero() {
		select {
		case res := <-done:
			if res.err != nil {
				t.Fatalf("churn request failed before backup resume: %v", res.err)
			}
			t.Fatalf("churn request completed without backup completion log")
		default:
		}
		if count, err := readCompletedLines(backupLog); err == nil && count > baseBackupCompleted {
			backupAt = time.Now()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backup head completion log did not appear after kill")
		}
		time.Sleep(2 * time.Millisecond)
	}
	var res churnResult
	deadline = time.Now().Add(90 * time.Second)
	select {
	case res = <-done:
	case <-time.After(time.Until(deadline)):
		t.Fatal("churn recovery request did not finish within 90s of kill")
	}
	if res.err != nil {
		t.Fatalf("churn recovery request failed: %v", res.err)
	}
	checkStatefulGateResponse(t, res.resp, &exp.desc, steps, exp.generated[:steps])
	stageCount := len(exp.desc.Stages)
	headIdx := -1
	for i, st := range exp.desc.Stages {
		if st.ID == "head" {
			headIdx = i
			break
		}
	}
	if headIdx < 0 || len(res.resp.Stages) != stageCount*int(steps) {
		t.Fatalf("unexpected stage results count %d", len(res.resp.Stages))
	}
	headResults := make([]*sharedrequester.PipelineStageResult, steps)
	for step := uint64(0); step < steps; step++ {
		headResults[step] = &res.resp.Stages[int(step)*stageCount+headIdx]
	}
	if headResults[0].DonorID != warmHead.DonorID || headResults[0].Attempts != 1 {
		t.Fatalf("head step 1 result = %+v, want primary %s with 1 attempt", *headResults[0], warmHead.DonorID)
	}
	if headResults[1].DonorID == warmHead.DonorID || headResults[1].Attempts < 2 {
		t.Fatalf("head step 2 result = %+v (primary %s), want retried alternate donor", *headResults[1], warmHead.DonorID)
	}
	for step := uint64(2); step < steps; step++ {
		if headResults[step].DonorID != headResults[1].DonorID || headResults[step].Attempts != 1 {
			t.Fatalf("head step %d result = %+v, want alternate donor %s with 1 attempt (dead donor excluded)",
				step+1, *headResults[step], headResults[1].DonorID)
		}
	}
	resume := backupAt.Sub(killedAt)
	complete := res.at.Sub(killedAt)
	t.Logf("Phase 3b churn resume gate: killed_pid=%d killed_step=2 step_results=%v head_attempts=%d alternate_donor=%s resume=%.3fs complete_after_kill=%.3fs tokens=%v",
		primaryPID, res.resp.StepOutputs, headResults[1].Attempts, headResults[1].DonorID, resume.Seconds(), complete.Seconds(), res.resp.OutputTokens)
	if resume <= 0 || resume >= 10*time.Second {
		t.Fatalf("resume latency %s outside (0, 10s)", resume)
	}
}
