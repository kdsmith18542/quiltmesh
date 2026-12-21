package stageexec

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// TestMain doubles as a fake qm-stage-exec when stageexec spawns this test
// binary as the executor, avoiding script/OS-shell portability issues.
func TestMain(m *testing.M) {
	if os.Getenv("QM_FAKE_STAGE_EXEC") == "1" {
		runFakeStageExec()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakeStageExec() {
	reader := bufio.NewReader(os.Stdin)
	for {
		if _, err := reader.Peek(1); err != nil {
			os.Exit(0)
		}
		var req HelperRequest
		if err := ReadHeader(reader, &req); err != nil {
			_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: false, ErrorCode: HelperErrInvalidRequest})
			os.Exit(2)
		}
		data := make([]byte, req.DataBytes)
		if _, err := io.ReadFull(reader, data); err != nil {
			_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: false, ErrorCode: HelperErrInputInvalid})
			os.Exit(2)
		}
		if pidPath := os.Getenv("QM_FAKE_STAGE_PIDFILE"); pidPath != "" {
			f, err := os.OpenFile(pidPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err == nil {
				_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
				_ = f.Close()
			}
		}
		switch os.Getenv("QM_FAKE_STAGE_MODE") {
		case "error":
			_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: false, ErrorCode: HelperErrRunFailed})
			os.Exit(2)
		case "sleep":
			time.Sleep(5 * time.Second)
			os.Exit(2)
		case "spin":
			deadline := time.Now().Add(120 * time.Millisecond)
			var acc uint64 = 1
			for time.Now().Before(deadline) {
				for i := 0; i < 10000; i++ {
					acc = acc*6364136223846793005 + 1442695040888963407
				}
			}
			if acc == 0 {
				os.Exit(2)
			}
		case "wrongshape":
			out := TensorDesc{Name: req.OutputName, DType: req.Input.DType, Shape: []uint64{1}}
			_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: true, Output: &out, DataBytes: 1})
			_, _ = os.Stdout.Write([]byte{0})
			os.Exit(0)
		}
		multi := len(req.Inputs) > 0 || len(req.Outputs) > 0
		if multi {
			if len(req.Outputs) > len(req.Inputs) {
				_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: false, ErrorCode: HelperErrOutputInvalid})
				os.Exit(2)
			}
			offsets := make([]int, len(req.Inputs)+1)
			for i := range req.Inputs {
				sz, ok := TensorDescBytes(req.Inputs[i])
				if !ok || sz == 0 {
					_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: false, ErrorCode: HelperErrInputInvalid})
					os.Exit(2)
				}
				offsets[i+1] = offsets[i] + int(sz)
			}
			var out []byte
			outs := make([]TensorDesc, 0, len(req.Outputs))
			for i, name := range req.Outputs {
				chunk := append([]byte(nil), data[offsets[i]:offsets[i+1]]...)
				for j := range chunk {
					chunk[j] ^= 0x5a
				}
				out = append(out, chunk...)
				outs = append(outs, TensorDesc{Name: name, DType: req.Inputs[i].DType, Shape: append([]uint64(nil), req.Inputs[i].Shape...)})
			}
			_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: true, Outputs: outs, DataBytes: uint64(len(out))})
			_, _ = os.Stdout.Write(out)
			continue
		}
		out := TensorDesc{Name: req.OutputName, DType: req.Input.DType, Shape: req.Input.Shape}
		for i := range data {
			data[i] ^= 0x5a
		}
		_ = WriteHeader(os.Stdout, HelperResponse{Schema: ProtocolSchema, OK: true, Output: &out, DataBytes: uint64(len(data))})
		_, _ = os.Stdout.Write(data)
	}
}

func testStage(t *testing.T) (*Stage, File) {
	t.Helper()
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
	file := File{Name: "stage.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}
	st := pipeline.Stage{
		ID: "stage-0", GraphFile: "stage.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Ops:     []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	t.Setenv("QM_FAKE_STAGE_EXEC", "1")
	stage, err := New(Config{ExecutorPath: os.Args[0], Timeout: 2 * time.Second}, "man:"+hex.EncodeToString(make([]byte, 32)), st, map[string]File{"stage.onnx": file})
	if err != nil {
		t.Fatalf("New stage: %v", err)
	}
	t.Cleanup(stage.Close)
	return stage, file
}

func testInput() (sharedproto.TensorSpec, []byte) {
	spec := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{3}}
	data := make([]byte, 24)
	for i := range data {
		data[i] = byte(i + 1)
	}
	return spec, data
}

func TestStageExecuteProtocolValidationAndOutput(t *testing.T) {
	stage, _ := testStage(t)
	if stage.Manifest() == "" || stage.ID() != "stage-0" || len(stage.EchoInput().Shape) != 1 || stage.EchoInput().Shape[0] != 3 {
		t.Fatalf("stage metadata/echo = %q %q %+v", stage.Manifest(), stage.ID(), stage.EchoInput())
	}
	in, data := testInput()
	if err := stage.ValidateInput(in); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	for name, mutate := range map[string]func(*sharedproto.TensorSpec){
		"name":  func(s *sharedproto.TensorSpec) { s.Name = "other" },
		"dtype": func(s *sharedproto.TensorSpec) { s.DType = "i32" },
		"shape": func(s *sharedproto.TensorSpec) { s.Shape = []uint64{4} },
		"rank":  func(s *sharedproto.TensorSpec) { s.Shape = []uint64{3, 1} },
	} {
		spec := in
		spec.Shape = append([]uint64(nil), in.Shape...)
		mutate(&spec)
		if err := stage.ValidateInput(spec); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("bad input %s error = %v", name, err)
		}
	}
	out, outData, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", in, data)
	if err != nil {
		t.Fatalf("execute stage: %v", err)
	}
	if out.Name != "y" || out.DType != "i64" || len(out.Shape) != 1 || out.Shape[0] != 3 || len(outData) != len(data) {
		t.Fatalf("stage output = %+v len=%d", out, len(outData))
	}
	for i := range data {
		if outData[i] != data[i]^0x5a {
			t.Fatalf("output byte %d = %x, want %x", i, outData[i], data[i]^0x5a)
		}
	}
	// Data-length mismatch and invalid input bounds fail before spawning.
	bogus := in
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", bogus, data[:8]); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("short input data error = %v", err)
	}
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", in, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty input data error = %v", err)
	}
	if _, _, err := stage.ExecuteStage(context.Background(), "", in, data); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing lease error = %v", err)
	}
}

func TestStageHelperMeasuredCPUUsage(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("process CPU accounting is implemented on Linux and Windows")
	}
	stage, _ := testStage(t)
	in, data := testInput()
	t.Setenv("QM_FAKE_STAGE_MODE", "spin")
	// First call may spawn a fresh helper; it should still report CPU.
	_, firstCPU, firstOK, err := stage.ExecuteStageTensorsMeasured(context.Background(), "lease-stage-0001",
		[]sharedproto.StageTensor{{Tensor: in, Data: data}})
	if err != nil {
		t.Fatalf("first measured execute: %v", err)
	}
	if !firstOK || firstCPU <= 0 {
		t.Fatalf("first helper CPU = %v sampled=%v, want >0 sampled", firstCPU, firstOK)
	}
	// Warm helper delta on the second request must also be positive.
	_, secondCPU, secondOK, err := stage.ExecuteStageTensorsMeasured(context.Background(), "lease-stage-0002",
		[]sharedproto.StageTensor{{Tensor: in, Data: data}})
	if err != nil {
		t.Fatalf("second measured execute: %v", err)
	}
	if !secondOK || secondCPU <= 0 {
		t.Fatalf("second helper CPU = %v sampled=%v, want >0 sampled", secondCPU, secondOK)
	}
}

func TestStageExecuteRejectsHelperErrorsWrongOutputAndTimeout(t *testing.T) {
	stage, _ := testStage(t)
	in, data := testInput()
	t.Setenv("QM_FAKE_STAGE_MODE", "error")
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", in, data); !errors.Is(err, ErrHelperRejected) {
		t.Fatalf("helper error = %v", err)
	}
	t.Setenv("QM_FAKE_STAGE_MODE", "wrongshape")
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", in, data); !errors.Is(err, ErrInvalidOutput) {
		t.Fatalf("wrong output spec error = %v", err)
	}
	// Output larger than configured limit fails closed.
	t.Setenv("QM_FAKE_STAGE_MODE", "")
	dir := t.TempDir()
	graph, _ := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	st := pipeline.Stage{
		ID: "stage-0", GraphFile: "stage.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Ops:     []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	small, err := New(Config{ExecutorPath: os.Args[0], MaxOutputBytes: 8}, "man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"stage.onnx": {Name: "stage.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	if _, _, err := small.ExecuteStage(context.Background(), "lease-stage-0001", in, data); !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("oversized output error = %v", err)
	}
	// Timeout kills the helper and fails closed.
	slow, err := New(Config{ExecutorPath: os.Args[0], Timeout: 100 * time.Millisecond}, "man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"stage.onnx": {Name: "stage.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(slow.Close)
	t.Setenv("QM_FAKE_STAGE_MODE", "sleep")
	if _, _, err := slow.ExecuteStage(context.Background(), "lease-stage-0001", in, data); !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout error = %v", err)
	}
}

func TestStageFileTamperAndGraphPolicyRejected(t *testing.T) {
	stage, file := testStage(t)
	in, data := testInput()
	// Same-size modification with changed mtime is detected before spawn.
	raw, err := os.ReadFile(file.Path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0x01
	if err := os.WriteFile(file.Path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	changed := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(file.Path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-0001", in, data); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("tampered stage file error = %v", err)
	}
	// Descriptor/graph mismatch and unsupported compression fail at load.
	dir := t.TempDir()
	graph, _ := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	files := map[string]File{"stage.onnx": {Name: "stage.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}}
	base := pipeline.Stage{
		ID: "stage-0", GraphFile: "stage.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
		Ops:     []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	for name, mutate := range map[string]func(*pipeline.Stage){
		"bad op":          func(s *pipeline.Stage) { s.Ops = []string{"Mul"} },
		"bad compression": func(s *pipeline.Stage) { s.Compression = "gzip" },
		"bad output":      func(s *pipeline.Stage) { s.Outputs[0].Shape = []pipeline.ShapeDim{{Fixed: 4}} },
		"multi input":     func(s *pipeline.Stage) { s.Inputs = append(s.Inputs, s.Inputs[0]) },
		"bad state": func(s *pipeline.Stage) {
			s.States = []pipeline.StateBinding{{Key: "s", Kind: pipeline.StateKindHidden, Input: "missing", Output: "y"}}
		},
	} {
		st := base
		st.Inputs = append([]pipeline.TensorSpec(nil), base.Inputs...)
		st.Outputs = append([]pipeline.TensorSpec(nil), base.Outputs...)
		mutate(&st)
		if _, err := New(Config{ExecutorPath: os.Args[0], Timeout: time.Second}, "man:"+hex.EncodeToString(make([]byte, 32)), st, files); err == nil {
			t.Fatalf("accepted invalid stage %s", name)
		}
	}
	// Declared manifest codecs are accepted; the raw-tensor executor remains
	// codec-agnostic and sharednode handles wire compression.
	for _, codec := range []string{"none", "zstd", "lz4"} {
		comp := base
		comp.Compression = codec
		st, err := New(Config{ExecutorPath: os.Args[0], Timeout: time.Second}, "man:"+hex.EncodeToString(make([]byte, 32)), comp, files)
		if err != nil {
			t.Fatalf("declared stage compression %q rejected: %v", codec, err)
		}
		st.Close()
	}
}

func TestStageExecuteLargeTensorUpToStageLimit(t *testing.T) {
	dir := t.TempDir()
	const elems = 140000 // 1.12 MB i64 tensor, encoded over multiple relay chunks.
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{elems})
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "big.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	st := pipeline.Stage{
		ID: "stage-big", GraphFile: "big.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: elems}}}},
		Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: elems}}}},
		Ops:     []string{"Add"}, MaxBatch: 1, ContextMax: 140000,
	}
	t.Setenv("QM_FAKE_STAGE_EXEC", "1")
	t.Setenv("QM_FAKE_STAGE_MODE", "")
	stage, err := New(Config{ExecutorPath: os.Args[0], Timeout: 5 * time.Second},
		"man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"big.onnx": {Name: "big.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatalf("New big stage: %v", err)
	}
	t.Cleanup(stage.Close)
	in := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{elems}}
	data := make([]byte, elems*8)
	for i := range data {
		data[i] = byte(i*17 + 3)
	}
	out, outData, err := stage.ExecuteStage(context.Background(), "lease-stage-big1", in, data)
	if err != nil {
		t.Fatalf("execute big stage: %v", err)
	}
	if out.Name != "y" || len(outData) != len(data) || outData[0] != data[0]^0x5a || outData[len(outData)-1] != data[len(data)-1]^0x5a {
		t.Fatalf("big stage output shape=%+v len=%d", out, len(outData))
	}
	if _, err := New(Config{ExecutorPath: os.Args[0], MaxOutputBytes: MaxStageTensorBytes + 1}, "man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"big.onnx": {Name: "big.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("oversized MaxOutputBytes error = %v", err)
	}
	for _, provider := range []string{"cuda", "tensorrt", "coreml", "dml", "openvino"} {
		if _, err := New(Config{ExecutorPath: os.Args[0], ExecutionProvider: provider}, "man:"+hex.EncodeToString(make([]byte, 32)), st,
			map[string]File{"big.onnx": {Name: "big.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}}); err != nil {
			t.Fatalf("allowlisted provider %q error = %v", provider, err)
		}
	}
	for _, provider := range []string{"gpu", "npu", "tpu", "cuda-evil"} {
		if _, err := New(Config{ExecutorPath: os.Args[0], ExecutionProvider: provider}, "man:"+hex.EncodeToString(make([]byte, 32)), st,
			map[string]File{"big.onnx": {Name: "big.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("unsupported provider %q error = %v", provider, err)
		}
	}
	// Helper requests accept the allowlist (including cpu, default, and
	// case-insensitive cpu) and reject unknown accelerators.
	inReq := HelperRequest{
		Schema: ProtocolSchema, GraphPath: graphPath,
		Input: TensorDesc{Name: "x", DType: "i64", Shape: []uint64{3}}, OutputName: "y",
		AllowedOps: []string{"Add"}, DataBytes: 24, MaxOutputBytes: 1 << 20,
		ExecutionProvider: "cpu",
	}
	if err := ValidateHelperRequest(&inReq); err != nil {
		t.Fatalf("cpu helper request rejected: %v", err)
	}
	for _, provider := range []string{"cuda", "tensorrt", "coreml", "dml", "openvino", "CPU", ""} {
		ok := inReq
		ok.ExecutionProvider = provider
		if err := ValidateHelperRequest(&ok); err != nil {
			t.Fatalf("rejected helper provider %q: %v", provider, err)
		}
	}
	for _, provider := range []string{"gpu", "npu", "tpu", "cuda0"} {
		bad := inReq
		bad.ExecutionProvider = provider
		if err := ValidateHelperRequest(&bad); err == nil {
			t.Fatalf("accepted helper provider %q", provider)
		}
	}
}

func TestStageExecuteMultiTensorInputsAndOutputs(t *testing.T) {
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddGraphModel(
		[]onnx.SyntheticTensorDesc{{Name: "a", DType: "i64", Shape: []int64{2}}, {Name: "b", DType: "i64", Shape: []int64{2}}},
		[]onnx.SyntheticTensorDesc{{Name: "x", DType: "i64", Shape: []int64{2}}, {Name: "y", DType: "i64", Shape: []int64{2}}},
		[]onnx.SyntheticAddNode{
			{Inputs: []string{"a", "zero"}, Outputs: []string{"x"}},
			{Inputs: []string{"b", "zero"}, Outputs: []string{"y"}},
		},
		[]onnx.SyntheticInit{{Name: "zero", DType: "i64", Shape: []int64{1}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "multi.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	st := pipeline.Stage{
		ID: "multi", GraphFile: "multi.onnx",
		Inputs: []pipeline.TensorSpec{
			{Name: "a", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
			{Name: "b", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
		},
		Outputs: []pipeline.TensorSpec{
			{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
			{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
		},
		Ops: []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	t.Setenv("QM_FAKE_STAGE_EXEC", "1")
	t.Setenv("QM_FAKE_STAGE_MODE", "")
	stage, err := New(Config{ExecutorPath: os.Args[0], Timeout: 3 * time.Second},
		"man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"multi.onnx": {Name: "multi.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatalf("New multi stage: %v", err)
	}
	t.Cleanup(stage.Close)
	aData := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	bData := make([]byte, 16)
	for i := range bData {
		bData[i] = byte(100 + i)
	}
	inputs := []sharedproto.StageTensor{
		{Tensor: sharedproto.TensorSpec{Name: "b", DType: "i64", Shape: []uint64{2}}, Data: bData}, // deliberately out of order
		{Tensor: sharedproto.TensorSpec{Name: "a", DType: "i64", Shape: []uint64{2}}, Data: aData},
	}
	if err := stage.ValidateInputs(inputs); err != nil {
		t.Fatalf("valid multi inputs rejected: %v", err)
	}
	if err := stage.ValidateInputs(inputs[:1]); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("incomplete multi inputs error = %v", err)
	}
	outs, err := stage.ExecuteStageTensors(context.Background(), "lease-stage-multi1", inputs)
	if err != nil {
		t.Fatalf("ExecuteStageTensors: %v", err)
	}
	if len(outs) != 2 || outs[0].Tensor.Name != "x" || outs[1].Tensor.Name != "y" {
		t.Fatalf("multi outputs = %+v", outs)
	}
	for i := range aData {
		if outs[0].Data[i] != aData[i]^0x5a || outs[1].Data[i] != bData[i]^0x5a {
			t.Fatalf("multi output byte %d mismatch", i)
		}
	}
}

func TestStageWarmHelperProcessReuseAndClose(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	t.Setenv("QM_FAKE_STAGE_PIDFILE", pidFile)
	stage, _ := testStage(t)
	in, data := testInput()
	for i := 0; i < 2; i++ {
		if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-warm1", in, data); err != nil {
			t.Fatalf("warm execute %d: %v", i, err)
		}
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || lines[0] != lines[1] || lines[0] == "" {
		t.Fatalf("warm helper pids = %q, want same process for both requests", raw)
	}
	firstPID := lines[0]
	stage.Close()
	// After Close the next execution starts a fresh helper process.
	if _, _, err := stage.ExecuteStage(context.Background(), "lease-stage-warm2", in, data); err != nil {
		t.Fatalf("post-close execute: %v", err)
	}
	raw, err = os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 || lines[2] == firstPID {
		t.Fatalf("post-close helper pids = %q (first %s)", raw, firstPID)
	}
}

func TestStageExplicitStateBindingsValidatedAndExecuted(t *testing.T) {
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddGraphModel(
		[]onnx.SyntheticTensorDesc{
			{Name: "state_in", DType: "u8", Shape: []int64{2}},
			{Name: "x", DType: "i64", Shape: []int64{3}},
		},
		[]onnx.SyntheticTensorDesc{
			{Name: "state_out", DType: "u8", Shape: []int64{2}},
			{Name: "y", DType: "i64", Shape: []int64{3}},
		},
		[]onnx.SyntheticAddNode{
			{Inputs: []string{"state_in", "zero_u8"}, Outputs: []string{"state_out"}},
			{Inputs: []string{"x", "zero_i64"}, Outputs: []string{"y"}},
		},
		[]onnx.SyntheticInit{
			{Name: "zero_u8", DType: "u8", Shape: []int64{1}},
			{Name: "zero_i64", DType: "i64", Shape: []int64{1}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "state.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	st := pipeline.Stage{
		ID: "state-stage", GraphFile: "state.onnx",
		Inputs: []pipeline.TensorSpec{
			{Name: "state_in", DType: "u8", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
			{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}},
		},
		Outputs: []pipeline.TensorSpec{
			{Name: "state_out", DType: "u8", Shape: []pipeline.ShapeDim{{Fixed: 2}}},
			{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}},
		},
		States: []pipeline.StateBinding{{Key: "h", Kind: pipeline.StateKindHidden, Input: "state_in", Output: "state_out"}},
		Ops:    []string{"Add"}, MaxBatch: 1, ContextMax: 16,
	}
	t.Setenv("QM_FAKE_STAGE_EXEC", "1")
	t.Setenv("QM_FAKE_STAGE_MODE", "")
	stage, err := New(Config{ExecutorPath: os.Args[0], Timeout: 2 * time.Second},
		"man:"+hex.EncodeToString(make([]byte, 32)), st,
		map[string]File{"state.onnx": {Name: "state.onnx", Path: graphPath, Size: uint64(len(graph)), SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatalf("New state stage: %v", err)
	}
	t.Cleanup(stage.Close)
	// EchoInput picks the non-state tensor even when a state input is first.
	if echo := stage.EchoInput(); echo.Name != "x" || echo.DType != "i64" || len(echo.Shape) != 1 || echo.Shape[0] != 3 {
		t.Fatalf("state stage echo = %+v, want non-state x", echo)
	}
	stateIn := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "state_in", DType: "u8", Shape: []uint64{2}},
		Data:   []byte{7, 9},
	}
	xIn := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{3}},
		Data:   make([]byte, 24),
	}
	for i := range xIn.Data {
		xIn.Data[i] = byte(i + 1)
	}
	outputs, err := stage.ExecuteStageTensors(context.Background(), "lease-state-0001", []sharedproto.StageTensor{xIn, stateIn})
	if err != nil {
		t.Fatalf("execute state stage: %v", err)
	}
	if len(outputs) != 2 || outputs[0].Tensor.Name != "state_out" || outputs[1].Tensor.Name != "y" {
		t.Fatalf("state stage outputs = %+v", outputs)
	}
	for i := range stateIn.Data {
		if outputs[0].Data[i] != stateIn.Data[i]^0x5a {
			t.Fatalf("state_out[%d] = %x want %x", i, outputs[0].Data[i], stateIn.Data[i]^0x5a)
		}
	}
	for i := range xIn.Data {
		if outputs[1].Data[i] != xIn.Data[i]^0x5a {
			t.Fatalf("y[%d] = %x want %x", i, outputs[1].Data[i], xIn.Data[i]^0x5a)
		}
	}
}
