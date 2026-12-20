//go:build cgo

package main

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

// TestTransformerCompositionHiddenKVEquivalence checks that a two-block
// "transformer-like" stage pipeline (residual MatMul+Add blocks with an
// explicit KV state binding that accumulates) produces the same hidden and
// KV tensors as the equivalent fused single graph. This is the synthetic
// stand-in for the real-model hidden/KV tolerance gate (05 Phase 3b).
func TestTransformerCompositionHiddenKVEquivalence(t *testing.T) {
	lib := findTestOnnxRuntime(t)
	dir := t.TempDir()
	const d = 4

	// Deterministic weights so the test is not a zero-graph no-op.
	w0 := onnx.F32LE(
		0.5, 0.1, 0.0, 0.0,
		0.0, 0.4, 0.2, 0.0,
		0.0, 0.0, 0.3, 0.1,
		0.1, 0.0, 0.0, 0.6,
	)
	w1 := onnx.F32LE(
		0.2, 0.0, 0.1, 0.0,
		0.0, 0.5, 0.0, 0.1,
		0.1, 0.0, 0.4, 0.0,
		0.0, 0.2, 0.0, 0.3,
	)
	wkv := onnx.F32LE(
		0.25, 0.0, 0.0, 0.0,
		0.0, 0.25, 0.0, 0.0,
		0.0, 0.0, 0.25, 0.0,
		0.0, 0.0, 0.0, 0.25,
	)
	wkv2 := onnx.F32LE(
		0.1, 0.0, 0.0, 0.0,
		0.0, 0.1, 0.0, 0.0,
		0.0, 0.0, 0.1, 0.0,
		0.0, 0.0, 0.0, 0.1,
	)

	vec := func(name string) onnx.SyntheticTensorDesc {
		return onnx.SyntheticTensorDesc{Name: name, DType: "f32", Shape: []int64{1, d}}
	}

	// Block 0 (layer 0): h1 = x + x@W0;  kv1 = kv_in + x@Wkv
	block0, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec("x"), vec("kv_in")},
		[]onnx.SyntheticTensorDesc{vec("h1"), vec("kv1")},
		[]onnx.SyntheticOp{
			{Op: "MatMul", Inputs: []string{"x", "W0"}, Outputs: []string{"dx"}},
			{Op: "Add", Inputs: []string{"x", "dx"}, Outputs: []string{"h1"}},
			{Op: "MatMul", Inputs: []string{"x", "Wkv"}, Outputs: []string{"kv_part"}},
			{Op: "Add", Inputs: []string{"kv_in", "kv_part"}, Outputs: []string{"kv1"}},
		},
		[]onnx.SyntheticWeight{
			{Name: "W0", DType: "f32", Shape: []int64{d, d}, Data: w0},
			{Name: "Wkv", DType: "f32", Shape: []int64{d, d}, Data: wkv},
		},
	)
	if err != nil {
		t.Fatalf("block0: %v", err)
	}

	// Block 1 (layer 1): h2 = h1 + h1@W1;  kv2 = kv_in + h1@Wkv2
	// The KV state binding carries block0's kv1 into block1's kv_in.
	block1, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec("h1"), vec("kv_in")},
		[]onnx.SyntheticTensorDesc{vec("h2"), vec("kv2")},
		[]onnx.SyntheticOp{
			{Op: "MatMul", Inputs: []string{"h1", "W1"}, Outputs: []string{"dh"}},
			{Op: "Add", Inputs: []string{"h1", "dh"}, Outputs: []string{"h2"}},
			{Op: "MatMul", Inputs: []string{"h1", "Wkv2"}, Outputs: []string{"kv_part"}},
			{Op: "Add", Inputs: []string{"kv_in", "kv_part"}, Outputs: []string{"kv2"}},
		},
		[]onnx.SyntheticWeight{
			{Name: "W1", DType: "f32", Shape: []int64{d, d}, Data: w1},
			{Name: "Wkv2", DType: "f32", Shape: []int64{d, d}, Data: wkv2},
		},
	)
	if err != nil {
		t.Fatalf("block1: %v", err)
	}

	// Fused: both blocks in one graph with the same weights and the same
	// KV accumulation (kv1 then kv2).
	fused, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec("x"), vec("kv_in")},
		[]onnx.SyntheticTensorDesc{vec("h2"), vec("kv2")},
		[]onnx.SyntheticOp{
			{Op: "MatMul", Inputs: []string{"x", "W0"}, Outputs: []string{"dx"}},
			{Op: "Add", Inputs: []string{"x", "dx"}, Outputs: []string{"h1"}},
			{Op: "MatMul", Inputs: []string{"x", "Wkv"}, Outputs: []string{"kv_part0"}},
			{Op: "Add", Inputs: []string{"kv_in", "kv_part0"}, Outputs: []string{"kv1"}},
			{Op: "MatMul", Inputs: []string{"h1", "W1"}, Outputs: []string{"dh"}},
			{Op: "Add", Inputs: []string{"h1", "dh"}, Outputs: []string{"h2"}},
			{Op: "MatMul", Inputs: []string{"h1", "Wkv2"}, Outputs: []string{"kv_part1"}},
			{Op: "Add", Inputs: []string{"kv1", "kv_part1"}, Outputs: []string{"kv2"}},
		},
		[]onnx.SyntheticWeight{
			{Name: "W0", DType: "f32", Shape: []int64{d, d}, Data: w0},
			{Name: "W1", DType: "f32", Shape: []int64{d, d}, Data: w1},
			{Name: "Wkv", DType: "f32", Shape: []int64{d, d}, Data: wkv},
			{Name: "Wkv2", DType: "f32", Shape: []int64{d, d}, Data: wkv2},
		},
	)
	if err != nil {
		t.Fatalf("fused: %v", err)
	}

	writeGraph := func(name string, raw []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p0 := writeGraph("block0.onnx", block0)
	p1 := writeGraph("block1.onnx", block1)
	pf := writeGraph("fused.onnx", fused)

	// Inputs: token hidden state and a KV cache that already has one step.
	x := []float32{1, 2, 3, 4}
	kv0 := []float32{0.5, -0.5, 0.25, 0.75}
	inData := append(f32bytes(x), f32bytes(kv0)...)

	run := func(graphPath string, inNames, outNames []string, data []byte) [][]float32 {
		t.Helper()
		var inputs []stageexec.TensorDesc
		for _, n := range inNames {
			inputs = append(inputs, stageexec.TensorDesc{Name: n, DType: "f32", Shape: []uint64{1, d}})
		}
		req := stageexec.HelperRequest{
			Schema: stageexec.ProtocolSchema, GraphPath: graphPath,
			Inputs: inputs, Outputs: outNames,
			AllowedOps: []string{"Add", "MatMul"}, DataBytes: uint64(len(data)),
			MaxOutputBytes: 1 << 20, ExecutionProvider: "cpu",
		}
		resp, out, code := runStageHelperProcess(t, lib, req, data)
		if code != 0 || !resp.OK || uint64(len(out)) != uint64(len(outNames))*d*4 {
			t.Fatalf("run %s: code=%d resp=%+v out=%d", filepath.Base(graphPath), code, resp, len(out))
		}
		var tensors [][]float32
		for i := 0; i < len(outNames); i++ {
			tensors = append(tensors, f32s(out[i*d*4:(i+1)*d*4]))
		}
		return tensors
	}

	// Split path: block0, then block1 carrying the KV state binding.
	b0 := run(p0, []string{"x", "kv_in"}, []string{"h1", "kv1"}, inData)
	h1, kv1 := b0[0], b0[1]
	b1 := run(p1, []string{"h1", "kv_in"}, []string{"h2", "kv2"},
		append(f32bytes(h1), f32bytes(kv1)...))
	splitH2, splitKV2 := b1[0], b1[1]

	// Fused path: one graph, same initial x/kv_in.
	fusedOut := run(pf, []string{"x", "kv_in"}, []string{"h2", "kv2"}, inData)
	fusedH2, fusedKV2 := fusedOut[0], fusedOut[1]

	if err := f32Close("hidden h2", splitH2, fusedH2, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("kv2", splitKV2, fusedKV2, 1e-5); err != nil {
		t.Fatal(err)
	}

	// Independent reference: h1 = x + x@W0; kv1 = kv0 + x@Wkv;
	// h2 = h1 + h1@W1; kv2 = kv1 + h1@Wkv2.
	refH1 := residualMatMul(x, w0, d)
	refKV1 := addF32(kv0, matMulVec(x, wkv, d))
	refH2 := residualMatMul(refH1, w1, d)
	refKV2 := addF32(refKV1, matMulVec(refH1, wkv2, d))
	if err := f32Close("h1 vs reference", h1, refH1, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("kv1 vs reference", kv1, refKV1, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("h2 vs reference", splitH2, refH2, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("kv2 vs reference", splitKV2, refKV2, 1e-5); err != nil {
		t.Fatal(err)
	}
}

func f32bytes(v []float32) []byte {
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(x))
	}
	return out
}

func f32s(b []byte) []float32 {
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

func f32Close(name string, got, want []float32, eps float64) error {
	if len(got) != len(want) {
		return &f32Err{name + ": length mismatch"}
	}
	for i := range got {
		if math.Abs(float64(got[i]-want[i])) > eps {
			return &f32Err{name + ": mismatch"}
		}
	}
	return nil
}

type f32Err struct{ msg string }

func (e *f32Err) Error() string { return e.msg }

func addF32(a, b []float32) []float32 {
	out := make([]float32, len(a))
	for i := range a {
		out[i] = a[i] + b[i]
	}
	return out
}

// matMulVec computes row-vector v [1,d] times matrix w [d,d] (little-endian f32).
func matMulVec(v []float32, w []byte, d int) []float32 {
	wf := f32s(w)
	out := make([]float32, d)
	for j := 0; j < d; j++ {
		var s float32
		for k := 0; k < d; k++ {
			s += v[k] * wf[k*d+j]
		}
		out[j] = s
	}
	return out
}

// residualMatMul computes v + v@w.
func residualMatMul(v []float32, w []byte, d int) []float32 {
	return addF32(v, matMulVec(v, w, d))
}
