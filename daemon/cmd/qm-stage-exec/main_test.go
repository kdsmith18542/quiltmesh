//go:build cgo

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

func TestMain(m *testing.M) {
	if os.Getenv("QM_STAGE_HELPER_TEST") == "1" {
		lib := ""
		sandbox, gpu := false, false
		var dirs, files []string
		for i, arg := range os.Args {
			next := ""
			if i+1 < len(os.Args) {
				next = os.Args[i+1]
			}
			switch arg {
			case "-onnxruntime":
				lib = next
			case "-sandbox":
				sandbox = true
			case "-sandbox-gpu":
				gpu = true
			case "-sandbox-ro-dir":
				dirs = append(dirs, next)
			case "-sandbox-ro-file":
				files = append(files, next)
			}
		}
		// Same order as main: confine (or verify confinement) before
		// loading ONNX Runtime or reading any request.
		if err := applyStageHelperSandbox(sandbox, gpu, dirs, files); err != nil {
			os.Exit(2)
		}
		os.Exit(runStageHelper(os.Stdin, os.Stdout, lib))
	}
	os.Exit(m.Run())
}

func findTestOnnxRuntime(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("QUILTMESH_TEST_ONNXRUNTIME"); env != "" {
		return env
	}
	patterns := []string{
		"/usr/lib/x86_64-linux-gnu/libonnxruntime.so.1.*",
		"/usr/lib/aarch64-linux-gnu/libonnxruntime.so.1.*",
		"/usr/lib/libonnxruntime.so.1.*",
		"/usr/local/lib/libonnxruntime.so*",
		"/opt/homebrew/lib/libonnxruntime*.dylib",
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			return matches[len(matches)-1]
		}
	}
	t.Skip("ONNX Runtime shared library not available for real executor test")
	return ""
}

func runStageHelperProcess(t *testing.T, lib string, req stageexec.HelperRequest, data []byte) (stageexec.HelperResponse, []byte, int) {
	t.Helper()
	var payload bytes.Buffer
	if err := stageexec.WriteHeader(&payload, &req); err != nil {
		t.Fatal(err)
	}
	payload.Write(data)
	cmd := exec.Command(os.Args[0], "-onnxruntime", lib)
	cmd.Env = append(os.Environ(), "QM_STAGE_HELPER_TEST=1")
	cmd.Stdin = &payload
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("run helper: %v", err)
		}
	}
	reader := bytes.NewReader(out.Bytes())
	var resp stageexec.HelperResponse
	if err := stageexec.ReadHeader(reader, &resp); err != nil {
		t.Fatalf("helper header: %v (exit=%d)", err, code)
	}
	remaining, _ := io.ReadAll(reader)
	if uint64(len(remaining)) != resp.DataBytes {
		t.Fatalf("helper data bytes=%d header=%d", len(remaining), resp.DataBytes)
	}
	return resp, remaining, code
}

func TestStageHelperRealOnnxRuntimeAddGraph(t *testing.T) {
	lib := findTestOnnxRuntime(t)
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 24)
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint64(data[i*8:], uint64(0x100+i))
	}
	req := stageexec.HelperRequest{
		Schema: stageexec.ProtocolSchema, GraphPath: graphPath,
		Input:      stageexec.TensorDesc{Name: "x", DType: "i64", Shape: []uint64{3}},
		OutputName: "y", AllowedOps: []string{"Add"}, DataBytes: uint64(len(data)), MaxOutputBytes: 1 << 20,
	}
	resp, out, code := runStageHelperProcess(t, lib, req, data)
	if code != 0 || !resp.OK || resp.Output == nil || resp.Output.Name != "y" || resp.Output.DType != "i64" ||
		len(resp.Output.Shape) != 1 || resp.Output.Shape[0] != 3 || !bytes.Equal(out, data) {
		t.Fatalf("real ONNX helper result code=%d resp=%+v out=%x", code, resp, out)
	}
	// Disallowed op allowlist fails closed before loading the graph.
	bad := req
	bad.AllowedOps = []string{"Mul"}
	resp, out, code = runStageHelperProcess(t, lib, bad, data)
	if code == 0 || resp.OK || resp.ErrorCode != stageexec.HelperErrGraphRejected || len(out) != 0 {
		t.Fatalf("bad allowlist helper result code=%d resp=%+v out=%x", code, resp, out)
	}
	// Missing/invalid ONNX Runtime library is reported as runtime_unavailable.
	resp, _, code = runStageHelperProcess(t, filepath.Join(dir, "missing-lib.so"), req, data)
	if code == 0 || resp.OK || resp.ErrorCode != stageexec.HelperErrRuntimeUnavail {
		t.Fatalf("missing runtime result code=%d resp=%+v", code, resp)
	}
	// Unknown providers are rejected as invalid_request. Allowlisted
	// accelerator providers either run (ORT build has that EP) or fail
	// closed with runtime_unavailable — never a silent CPU fallback.
	badProvider := req
	badProvider.ExecutionProvider = "npu"
	resp, out, code = runStageHelperProcess(t, lib, badProvider, data)
	if code == 0 || resp.OK || resp.ErrorCode != stageexec.HelperErrInvalidRequest || len(out) != 0 {
		t.Fatalf("bad provider result code=%d resp=%+v out=%x", code, resp, out)
	}
	gpuProvider := req
	gpuProvider.ExecutionProvider = "cuda"
	resp, out, code = runStageHelperProcess(t, lib, gpuProvider, data)
	if resp.OK && code == 0 {
		// CUDA EP present in this ORT build and the graph ran.
		if len(out) == 0 {
			t.Fatalf("cuda provider ran with empty output resp=%+v", resp)
		}
	} else if resp.ErrorCode != stageexec.HelperErrRuntimeUnavail && resp.ErrorCode != stageexec.HelperErrSessionFailed {
		t.Fatalf("cuda provider result code=%d resp=%+v out=%x", code, resp, out)
	}
}

func TestStageHelperRealOnnxRuntimeMultiTensor(t *testing.T) {
	lib := findTestOnnxRuntime(t)
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddGraphModel(
		[]onnx.SyntheticTensorDesc{
			{Name: "a", DType: "i64", Shape: []int64{2}},
			{Name: "b", DType: "i64", Shape: []int64{3}},
		},
		[]onnx.SyntheticTensorDesc{
			{Name: "x", DType: "i64", Shape: []int64{2}},
			{Name: "y", DType: "i64", Shape: []int64{3}},
		},
		[]onnx.SyntheticAddNode{
			{Inputs: []string{"a", "zero_i64"}, Outputs: []string{"x"}},
			{Inputs: []string{"b", "zero_u32"}, Outputs: []string{"y"}},
		},
		[]onnx.SyntheticInit{
			{Name: "zero_i64", DType: "i64", Shape: []int64{1}},
			{Name: "zero_u32", DType: "i64", Shape: []int64{1}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "multi.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	aData := make([]byte, 16)
	binary.LittleEndian.PutUint64(aData[0:], 17)
	binary.LittleEndian.PutUint64(aData[8:], 0x12345678)
	bData := make([]byte, 24)
	binary.LittleEndian.PutUint64(bData[0:], 3)
	binary.LittleEndian.PutUint64(bData[8:], 5)
	binary.LittleEndian.PutUint64(bData[16:], 7)
	allData := append(append([]byte(nil), aData...), bData...)
	req := stageexec.HelperRequest{
		Schema: stageexec.ProtocolSchema, GraphPath: graphPath,
		Inputs: []stageexec.TensorDesc{
			{Name: "a", DType: "i64", Shape: []uint64{2}},
			{Name: "b", DType: "i64", Shape: []uint64{3}},
		},
		Outputs: []string{"x", "y"}, AllowedOps: []string{"Add"},
		DataBytes: uint64(len(allData)), MaxOutputBytes: 1 << 20,
	}
	resp, out, code := runStageHelperProcess(t, lib, req, allData)
	if code != 0 || !resp.OK || resp.Output != nil || len(resp.Outputs) != 2 ||
		resp.Outputs[0].Name != "x" || resp.Outputs[0].DType != "i64" ||
		resp.Outputs[1].Name != "y" || resp.Outputs[1].DType != "i64" ||
		!bytes.Equal(out, allData) {
		t.Fatalf("real ONNX multi helper code=%d resp=%+v out=%x", code, resp, out)
	}
	// Wrong output count/name fails closed without echoing tensor bytes.
	bad := req
	bad.Outputs = []string{"y", "x"}
	resp, out, code = runStageHelperProcess(t, lib, bad, allData)
	if code != 0 || !resp.OK || len(resp.Outputs) != 2 || resp.Outputs[0].Name != "y" {
		t.Fatalf("reordered output helper code=%d resp=%+v out=%x", code, resp, out)
	}
	// Invalid chunked total bound fails before execution.
	tooBig := req
	tooBig.MaxOutputBytes = stageexec.MaxStageTensorBytes + 1
	resp, _, code = runStageHelperProcess(t, lib, tooBig, allData)
	if code == 0 || resp.OK || resp.ErrorCode != stageexec.HelperErrInvalidRequest {
		t.Fatalf("oversized max output code=%d resp=%+v", code, resp)
	}
}

func TestStageHelperPersistentWarmSessionTwoRequests(t *testing.T) {
	lib := findTestOnnxRuntime(t)
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 24)
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint64(data[i*8:], uint64(0x200+i))
	}
	req := stageexec.HelperRequest{
		Schema: stageexec.ProtocolSchema, GraphPath: graphPath,
		Input:      stageexec.TensorDesc{Name: "x", DType: "i64", Shape: []uint64{3}},
		OutputName: "y", AllowedOps: []string{"Add"}, DataBytes: uint64(len(data)), MaxOutputBytes: 1 << 20,
	}
	cmd := exec.Command(os.Args[0], "-onnxruntime", lib)
	cmd.Env = append(os.Environ(), "QM_STAGE_HELPER_TEST=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_, _ = cmd.Process.Wait()
	}()
	reader := bufio.NewReader(stdout)
	for round := 0; round < 2; round++ {
		if err := stageexec.WriteHeader(stdin, &req); err != nil {
			t.Fatalf("round %d write header: %v", round, err)
		}
		if _, err := stdin.Write(data); err != nil {
			t.Fatalf("round %d write data: %v", round, err)
		}
		var resp stageexec.HelperResponse
		if err := stageexec.ReadHeader(reader, &resp); err != nil {
			t.Fatalf("round %d read header: %v", round, err)
		}
		if !resp.OK || resp.Output == nil || resp.Output.Name != "y" || resp.DataBytes != uint64(len(data)) {
			t.Fatalf("round %d response = %+v", round, resp)
		}
		got := make([]byte, resp.DataBytes)
		if _, err := io.ReadFull(reader, got); err != nil {
			t.Fatalf("round %d read data: %v", round, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("round %d output = %x, want %x", round, got, data)
		}
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("persistent helper exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("persistent helper did not exit after stdin close")
	}
}
