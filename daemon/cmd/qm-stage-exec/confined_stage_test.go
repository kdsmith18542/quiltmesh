//go:build cgo && (linux || windows || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

// TestConfinedStageRealOnnxRuntime runs a real ONNX stage through the
// daemon's stageexec path with the helper in its production sandbox: Linux
// self-applies Landlock+seccomp, Windows runs it in the zero-capability
// stage AppContainer + Job, macOS under the stage Seatbelt profile. The
// helper verifies its confinement before loading ONNX Runtime.
func TestConfinedStageRealOnnxRuntime(t *testing.T) {
	if runtime.GOOS == "linux" && !supervisor.StageSandboxSupported() {
		t.Skip("kernel Landlock unavailable")
	}
	lib := findTestOnnxRuntime(t)
	if abs, err := filepath.Abs(lib); err == nil {
		lib = abs
	}
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	file := stageexec.File{Name: "stage.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}
	st := pipeline.Stage{
		ID: "stage-0", GraphFile: "stage.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Ops:     []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	exe, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("QM_STAGE_HELPER_TEST", "1")
	stage, err := stageexec.New(stageexec.Config{ExecutorPath: exe, OnnxRuntimePath: lib, Timeout: 60 * time.Second},
		"man:"+hex.EncodeToString(make([]byte, 32)), st, map[string]stageexec.File{"stage.onnx": file})
	if err != nil {
		t.Fatalf("New stage: %v", err)
	}
	defer stage.Close()
	data := make([]byte, 24)
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint64(data[i*8:], uint64(0x100+i))
	}
	in := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{3}}
	for i := 0; i < 2; i++ {
		spec, out, err := stage.ExecuteStage(context.Background(), "lease-confined-000"+string(rune('1'+i)), in, data)
		if err != nil {
			t.Fatalf("confined real stage execute %d: %v", i, err)
		}
		if spec.Name != "y" || !bytes.Equal(out, data) {
			t.Fatalf("confined real stage output %+v %x, want y %x", spec, out, data)
		}
	}
}
