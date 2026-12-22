package stageexec_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

// TestRealGPUStagesUnderResourceMonitor runs a real exported Qwen3 pipeline
// (infra/onnx/export_qwen3.py, stateless) with the layer slices on a GPU
// execution provider, each execution registered with a governor whose
// resource monitor samples the real GPU. It checks that the GPU pipeline
// matches an all-CPU run, that measured GPU busy time is charged while the
// slices run, and that lowering the VRAM cap kills a running slice helper.
//
//	QM_REAL_GPU_STAGE_ONNX_DIR=/path/to/qwen3-onnx QM_STAGE_EXECUTOR=/path/to/qm-stage-exec \
//	QUILTMESH_TEST_ONNXRUNTIME=/path/to/libonnxruntime.so LD_LIBRARY_PATH=<cuda/cudnn dir> \
//	  go test ./internal/stageexec -run TestRealGPUStagesUnderResourceMonitor -v
func TestRealGPUStagesUnderResourceMonitor(t *testing.T) {
	dir := os.Getenv("QM_REAL_GPU_STAGE_ONNX_DIR")
	executor := os.Getenv("QM_STAGE_EXECUTOR")
	ort := os.Getenv("QUILTMESH_TEST_ONNXRUNTIME")
	if dir == "" || executor == "" || ort == "" {
		t.Skip("QM_REAL_GPU_STAGE_ONNX_DIR / QM_STAGE_EXECUTOR / QUILTMESH_TEST_ONNXRUNTIME not set")
	}
	provider := strings.TrimSpace(os.Getenv("QM_STAGE_PROVIDER"))
	if provider == "" {
		provider = stageexec.ProviderCUDA
	}
	var desc pipeline.Descriptor
	readJSON(t, filepath.Join(dir, "descriptor.json"), &desc)
	var fileList []struct {
		Path   string `json:"path"`
		Size   uint64 `json:"size"`
		SHA256 string `json:"sha256"`
	}
	readJSON(t, filepath.Join(dir, "files.json"), &fileList)
	files := map[string]stageexec.File{}
	for _, f := range fileList {
		files[f.Path] = stageexec.File{Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256}
	}

	env := governor.DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.GPU.Enabled = true
	gov, err := governor.New(env, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var killMu sync.Mutex
	var kills []string
	mon, err := governor.NewResourceMonitor(governor.ResourceMonitorConfig{
		Governor: gov, Sampler: &hardware.NVIDIASampler{},
		OnKill: func(reason governor.DenyReason, bytes uint64) {
			killMu.Lock()
			kills = append(kills, string(reason))
			killMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	manifestRef := "man:" + hex.EncodeToString(make([]byte, 32))
	newStage := func(st pipeline.Stage, gpu bool) *stageexec.Stage {
		cfg := stageexec.Config{ExecutorPath: executor, OnnxRuntimePath: ort, Timeout: 2 * time.Minute}
		if gpu {
			cfg.ExecutionProvider = provider
			cfg.Tracker = gov
		}
		fm := map[string]stageexec.File{st.GraphFile: files[st.GraphFile]}
		for _, w := range st.WeightFiles {
			fm[w] = files[w]
		}
		s, err := stageexec.New(cfg, manifestRef, st, fm)
		if err != nil {
			t.Fatalf("stage %s: %v", st.ID, err)
		}
		t.Cleanup(s.Close)
		return s
	}

	// Sampler loop: what the watchdog runs while donors are active.
	var sampMu sync.Mutex
	var busy time.Duration
	var maxTracked uint64
	attributed := true
	var capBytes uint64
	sampleCtx, stopSampling := context.WithCancel(context.Background())
	samplingDone := make(chan struct{})
	go func() {
		defer close(samplingDone)
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-sampleCtx.Done():
				return
			case <-tick.C:
				snap := mon.Sample(context.Background())
				sampMu.Lock()
				busy += snap.GPUBusy
				if snap.VRAMTrackedBytes > maxTracked {
					maxTracked = snap.VRAMTrackedBytes
				}
				if snap.TrackedProcesses > 0 && !snap.ProcessesAttributed {
					attributed = false
				}
				capBytes = snap.VRAMLimitBytes
				sampMu.Unlock()
			}
		}
	}()

	run := func(s *stageexec.Stage, inputs []sharedproto.StageTensor) ([]sharedproto.StageTensor, error) {
		lease, err := gov.GrantLease(time.Now())
		if err != nil {
			return nil, err
		}
		defer gov.RevokeLease(lease.ID)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { // renew like the donor session does
			tick := time.NewTicker(400 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					_, _ = gov.RenewLease(lease.ID, time.Now())
				}
			}
		}()
		out, _, _, err := s.ExecuteStageTensorsMeasured(ctx, lease.ID, inputs)
		return out, err
	}
	forward := func(gpu bool) ([]float32, []float32) {
		tokens := []int64{9707, 198, 9}
		data := make([]byte, 8*len(tokens))
		for i, tok := range tokens {
			binary.LittleEndian.PutUint64(data[8*i:], uint64(tok))
		}
		cur := []sharedproto.StageTensor{{Tensor: sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1, uint64(len(tokens))}}, Data: data}}
		var lastHidden []float32
		for _, st := range desc.Stages {
			onGPU := gpu && strings.HasPrefix(st.ID, "layers-")
			started := time.Now()
			out, err := run(newStage(st, onGPU), cur)
			if err != nil {
				t.Fatalf("stage %s (gpu=%v): %v", st.ID, onGPU, err)
			}
			t.Logf("stage %-13s gpu=%-5v %v", st.ID, onGPU, time.Since(started).Round(time.Millisecond))
			cur = []sharedproto.StageTensor{out[0]}
			if st.ID != "head" {
				lastHidden = f32s(out[0].Data)
			}
		}
		return lastHidden, f32s(cur[0].Data)
	}

	gpuHidden, gpuLogits := forward(true)
	sampMu.Lock()
	gpuBusy, gpuMaxTracked, gpuAttributed, gpuCap := busy, maxTracked, attributed, capBytes
	sampMu.Unlock()
	cpuHidden, cpuLogits := forward(false)

	cos := cosine(gpuHidden, cpuHidden)
	gpuTop, cpuTop := argmaxLast(gpuLogits, 151936), argmaxLast(cpuLogits, 151936)
	t.Logf("GPU vs CPU: final hidden cosine %.6f, next token %d vs %d", cos, gpuTop, cpuTop)
	t.Logf("monitor: busy charged %v, max tracked VRAM %d MiB (cap %d MiB), attributed=%v, kills=%v",
		gpuBusy, gpuMaxTracked>>20, gpuCap>>20, gpuAttributed, kills)
	if cos < 0.999 || gpuTop != cpuTop {
		t.Fatalf("GPU pipeline differs from CPU: cosine %.6f, tokens %d vs %d", cos, gpuTop, cpuTop)
	}
	if !gpuAttributed || gpuMaxTracked == 0 {
		t.Fatal("GPU slice helpers were not attributed by the monitor")
	}
	if gpuBusy <= 0 {
		t.Fatal("no GPU busy time charged while GPU slices ran")
	}
	if len(kills) != 0 {
		t.Fatalf("slice killed under the default VRAM cap: %v", kills)
	}

	// Lower the VRAM cap below one slice and run it again: the monitor must
	// kill the helper mid-run and the execution must fail.
	lowered := gov.Envelope()
	lowered.Resources.GPU.VRAMBytes = 32 << 20
	if err := gov.SyncEnvelope(lowered, time.Now()); err != nil {
		t.Fatal(err)
	}
	layer := desc.Stages[1]
	victim := newStage(layer, true)
	hidden := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: layer.Inputs[0].Name, DType: "f32", Shape: []uint64{1, 48, 1024}},
		Data:   make([]byte, 4*48*1024),
	}
	var runErr error
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, runErr = run(victim, []sharedproto.StageTensor{hidden}); runErr != nil {
			break
		}
	}
	stopSampling()
	<-samplingDone
	t.Logf("lowered cap: run error %v, kills=%v", runErr, kills)
	if runErr == nil || !errors.Is(runErr, stageexec.ErrExecutor) && !errors.Is(runErr, stageexec.ErrProtocol) {
		t.Fatalf("slice kept running over a 32 MiB VRAM cap: err=%v", runErr)
	}
	killMu.Lock()
	defer killMu.Unlock()
	if len(kills) == 0 || kills[0] != string(governor.DenyVRAMExceeded) {
		t.Fatalf("kills = %v, want a VRAM kill", kills)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func f32s(b []byte) []float32 {
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return out
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(na*nb)
}

func argmaxLast(logits []float32, vocab int) int {
	last := logits[len(logits)-vocab:]
	best := 0
	for i, v := range last {
		if v > last[best] {
			best = i
		}
	}
	return best
}
