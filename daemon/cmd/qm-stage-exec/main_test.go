//go:build cgo

package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

func TestMain(m *testing.M) {
	if os.Getenv("QM_STAGE_HELPER_TEST") == "1" {
		lib := ""
		for i, arg := range os.Args {
			if arg == "-onnxruntime" && i+1 < len(os.Args) {
				lib = os.Args[i+1]
			}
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
}
