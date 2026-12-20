//go:build cgo

package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

// TestAttentionBlockCompositionHiddenKVEquivalence is a deeper,
// attention-shaped stand-in for the real-model hidden/KV gate (05 Phase 3b).
//
// Each layer is single-head self-attention + residual MLP with an
// accumulating KV state:
//
//	q = x @ Wq
//	k = k_in + x @ Wk
//	v = v_in + x @ Wv
//	scores = q @ transpose(k)          # [s,s]
//	ctx = softmax(scores, axis=-1) @ v
//	h = x + ctx @ Wo
//	y = h + (h @ W1) @ W2
//
// Two layers are run as split stages carrying the KV state binding, then as
// one fused graph; hidden and KV outputs must match within 1e-5, and both
// must match an independent float reference.
func TestAttentionBlockCompositionHiddenKVEquivalence(t *testing.T) {
	lib := findTestOnnxRuntime(t)
	dir := t.TempDir()
	const s = 2
	const d = 4

	wq := randMat(d, 11)
	wk := randMat(d, 22)
	wv := randMat(d, 33)
	wo := randMat(d, 44)
	w1 := randMat(d, 55)
	w2 := randMat(d, 66)
	wq2 := randMat(d, 77)
	wk2 := randMat(d, 88)
	wv2 := randMat(d, 99)
	wo2 := randMat(d, 101)
	w1b := randMat(d, 112)
	w2b := randMat(d, 123)

	vec2 := func(name string) onnx.SyntheticTensorDesc {
		return onnx.SyntheticTensorDesc{Name: name, DType: "f32", Shape: []int64{s, d}}
	}

	layerOps := func(p string, q, k, v, wo, wa, wb, kIn, vIn, xName, yName, kOut, vOut string) []onnx.SyntheticOp {
		// Prefix intermediate names with p so two layers can share a fused graph.
		n := func(base string) string { return p + base }
		return []onnx.SyntheticOp{
			{Op: "MatMul", Inputs: []string{xName, q}, Outputs: []string{n("q")}},
			{Op: "MatMul", Inputs: []string{xName, k}, Outputs: []string{n("kpart")}},
			{Op: "Add", Inputs: []string{kIn, n("kpart")}, Outputs: []string{kOut}},
			{Op: "MatMul", Inputs: []string{xName, v}, Outputs: []string{n("vpart")}},
			{Op: "Add", Inputs: []string{vIn, n("vpart")}, Outputs: []string{vOut}},
			{Op: "Transpose", Inputs: []string{kOut}, Outputs: []string{n("kt")}, Perm: []int64{1, 0}},
			{Op: "MatMul", Inputs: []string{n("q"), n("kt")}, Outputs: []string{n("scores")}},
			{Op: "Softmax", Inputs: []string{n("scores")}, Outputs: []string{n("attn")}, Axis: 1},
			{Op: "MatMul", Inputs: []string{n("attn"), vOut}, Outputs: []string{n("ctx")}},
			{Op: "MatMul", Inputs: []string{n("ctx"), wo}, Outputs: []string{n("attnout")}},
			{Op: "Add", Inputs: []string{xName, n("attnout")}, Outputs: []string{n("h")}},
			{Op: "MatMul", Inputs: []string{n("h"), wa}, Outputs: []string{n("m1")}},
			{Op: "MatMul", Inputs: []string{n("m1"), wb}, Outputs: []string{n("m2")}},
			{Op: "Add", Inputs: []string{n("h"), n("m2")}, Outputs: []string{yName}},
		}
	}

	layerWeights := func(q, k, v, wo, wa, wb string, wqD, wkD, wvD, woD, waD, wbD []byte) []onnx.SyntheticWeight {
		w := func(name string, data []byte) onnx.SyntheticWeight {
			return onnx.SyntheticWeight{Name: name, DType: "f32", Shape: []int64{d, d}, Data: data}
		}
		return []onnx.SyntheticWeight{
			w(q, wqD), w(k, wkD), w(v, wvD), w(wo, woD), w(wa, waD), w(wb, wbD),
		}
	}

	// Layer 0.
	block0, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec2("x"), vec2("k_in"), vec2("v_in")},
		[]onnx.SyntheticTensorDesc{vec2("y"), vec2("k_out"), vec2("v_out")},
		layerOps("L0_", "Wq", "Wk", "Wv", "Wo", "W1", "W2", "k_in", "v_in", "x", "y", "k_out", "v_out"),
		layerWeights("Wq", "Wk", "Wv", "Wo", "W1", "W2", wq, wk, wv, wo, w1, w2),
	)
	if err != nil {
		t.Fatalf("block0: %v", err)
	}

	// Layer 1 (same shapes; different weights).
	block1, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec2("x"), vec2("k_in"), vec2("v_in")},
		[]onnx.SyntheticTensorDesc{vec2("y"), vec2("k_out"), vec2("v_out")},
		layerOps("L1_", "Wq2", "Wk2", "Wv2", "Wo2", "W1b", "W2b", "k_in", "v_in", "x", "y", "k_out", "v_out"),
		layerWeights("Wq2", "Wk2", "Wv2", "Wo2", "W1b", "W2b", wq2, wk2, wv2, wo2, w1b, w2b),
	)
	if err != nil {
		t.Fatalf("block1: %v", err)
	}

	// Fused: layer0 then layer1, sharing one weight set, carrying KV between
	// the layers exactly as the state binding does in the split path.
	var fusedOps []onnx.SyntheticOp
	fusedOps = append(fusedOps, layerOps("F0_", "Wq", "Wk", "Wv", "Wo", "W1", "W2", "k_in", "v_in", "x", "h0", "k0", "v0")...)
	fusedOps = append(fusedOps, layerOps("F1_", "Wq2", "Wk2", "Wv2", "Wo2", "W1b", "W2b", "k0", "v0", "h0", "y", "k_out", "v_out")...)
	fusedWeights := append(
		layerWeights("Wq", "Wk", "Wv", "Wo", "W1", "W2", wq, wk, wv, wo, w1, w2),
		layerWeights("Wq2", "Wk2", "Wv2", "Wo2", "W1b", "W2b", wq2, wk2, wv2, wo2, w1b, w2b)...,
	)
	fused, err := onnx.SyntheticGraphModel(
		[]onnx.SyntheticTensorDesc{vec2("x"), vec2("k_in"), vec2("v_in")},
		[]onnx.SyntheticTensorDesc{vec2("y"), vec2("k_out"), vec2("v_out")},
		fusedOps, fusedWeights,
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
	p0 := writeGraph("attn0.onnx", block0)
	p1 := writeGraph("attn1.onnx", block1)
	pf := writeGraph("attn_fused.onnx", fused)

	x := []float32{
		1.0, 0.5, -0.25, 2.0,
		0.0, -1.0, 1.5, 0.25,
	}
	k0 := []float32{
		0.1, 0.2, 0.3, 0.4,
		-0.2, 0.0, 0.5, -0.1,
	}
	v0 := []float32{
		0.05, -0.05, 0.15, 0.25,
		0.35, 0.45, -0.15, 0.0,
	}
	inData := concatF32(x, k0, v0)

	run := func(graphPath string, inNames, outNames []string, data []byte) [][]float32 {
		t.Helper()
		var inputs []stageexec.TensorDesc
		for _, n := range inNames {
			inputs = append(inputs, stageexec.TensorDesc{Name: n, DType: "f32", Shape: []uint64{s, d}})
		}
		req := stageexec.HelperRequest{
			Schema: stageexec.ProtocolSchema, GraphPath: graphPath,
			Inputs: inputs, Outputs: outNames,
			// AllowedOps must match the ops the graph uses exactly.
			AllowedOps:     []string{"Add", "MatMul", "Softmax", "Transpose"},
			DataBytes:      uint64(len(data)),
			MaxOutputBytes: 1 << 20,
			ExecutionProvider: "cpu",
		}
		resp, out, code := runStageHelperProcess(t, lib, req, data)
		want := uint64(len(outNames)) * s * d * 4
		if code != 0 || !resp.OK || uint64(len(out)) != want {
			t.Fatalf("run %s: code=%d resp=%+v out=%d want=%d", filepath.Base(graphPath), code, resp, len(out), want)
		}
		var tensors [][]float32
		for i := 0; i < len(outNames); i++ {
			tensors = append(tensors, f32s(out[i*s*d*4:(i+1)*s*d*4]))
		}
		return tensors
	}

	// Split: layer0 then layer1 carrying the KV state binding.
	b0 := run(p0, []string{"x", "k_in", "v_in"}, []string{"y", "k_out", "v_out"}, inData)
	h0, k1, v1 := b0[0], b0[1], b0[2]
	b1 := run(p1, []string{"x", "k_in", "v_in"}, []string{"y", "k_out", "v_out"},
		concatF32(h0, k1, v1))
	splitY, splitK, splitV := b1[0], b1[1], b1[2]

	// Fused: same initial x/k0/v0.
	fo := run(pf, []string{"x", "k_in", "v_in"}, []string{"y", "k_out", "v_out"}, inData)
	fusedY, fusedK, fusedV := fo[0], fo[1], fo[2]

	if err := f32Close("hidden y", splitY, fusedY, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("k_out", splitK, fusedK, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("v_out", splitV, fusedV, 1e-5); err != nil {
		t.Fatal(err)
	}

	// Independent reference (single-head attention + residual MLP).
	refY, refK, refV := refAttentionStack(x, k0, v0, s, d,
		wq, wk, wv, wo, w1, w2, wq2, wk2, wv2, wo2, w1b, w2b)
	if err := f32Close("y vs reference", splitY, refY, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("k vs reference", splitK, refK, 1e-5); err != nil {
		t.Fatal(err)
	}
	if err := f32Close("v vs reference", splitV, refV, 1e-5); err != nil {
		t.Fatal(err)
	}
}

func concatF32(parts ...[]float32) []byte {
	var all []float32
	for _, p := range parts {
		all = append(all, p...)
	}
	return f32bytes(all)
}

// randMat builds a deterministic d×d f32 matrix in column-major-free row-major
// little-endian order used by MatMul (v @ W).
func randMat(d int, seed int64) []byte {
	out := make([]float32, d*d)
	for i := range out {
		// Deterministic pseudo-random in (-0.5, 0.5)
		seed = seed*1103515245 + 12345
		out[i] = float32(float64(int64(uint64(seed)>>16)&0x7fff)/32768.0-0.5) * 0.6
	}
	return f32bytes(out)
}

func matMul(v []float32, w []byte, s, d int) []float32 {
	wf := f32s(w)
	out := make([]float32, s*d)
	for r := 0; r < s; r++ {
		for j := 0; j < d; j++ {
			var acc float32
			for k := 0; k < d; k++ {
				acc += v[r*d+k] * wf[k*d+j]
			}
			out[r*d+j] = acc
		}
	}
	return out
}

func transpose(a []float32, s, d int) []float32 {
	out := make([]float32, s*d)
	for i := 0; i < s; i++ {
		for j := 0; j < d; j++ {
			out[j*s+i] = a[i*d+j]
		}
	}
	return out
}

// softmaxRows applies softmax to each row of a [s,s] matrix.
func softmaxRows(a []float32, s int) []float32 {
	out := make([]float32, s*s)
	for i := 0; i < s; i++ {
		max := a[i*s]
		for j := 1; j < s; j++ {
			if a[i*s+j] > max {
				max = a[i*s+j]
			}
		}
		var sum float64
		for j := 0; j < s; j++ {
			e := math.Exp(float64(a[i*s+j] - max))
			out[i*s+j] = float32(e)
			sum += e
		}
		for j := 0; j < s; j++ {
			out[i*s+j] /= float32(sum)
		}
	}
	return out
}

func matMulAB(a, b []float32, s, d int) []float32 {
	// a [s,d] @ b [d,s] is not used; this is a [s,s] @ b [s,d] -> [s,d].
	out := make([]float32, s*d)
	for i := 0; i < s; i++ {
		for j := 0; j < d; j++ {
			var acc float32
			for k := 0; k < s; k++ {
				acc += a[i*s+k] * b[k*d+j]
			}
			out[i*d+j] = acc
		}
	}
	return out
}

func addVec(a, b []float32) []float32 {
	out := make([]float32, len(a))
	for i := range a {
		out[i] = a[i] + b[i]
	}
	return out
}

func attnLayer(x, kIn, vIn []float32, s, d int, wq, wk, wv, wo, w1, w2 []byte) (y, kOut, vOut []float32) {
	q := matMul(x, wq, s, d)
	kOut = addVec(kIn, matMul(x, wk, s, d))
	vOut = addVec(vIn, matMul(x, wv, s, d))
	scores := matMulQK(q, kOut, s, d) // q @ k^T -> [s,s]
	attn := softmaxRows(scores, s)
	ctx := matMulAV(attn, vOut, s) // [s,s] @ [s,d] -> [s,d]
	attnOut := matMul(ctx, wo, s, d)
	h := addVec(x, attnOut)
	m1 := matMul(h, w1, s, d)
	m2 := matMul(m1, w2, s, d)
	y = addVec(h, m2)
	return y, kOut, vOut
}

// matMulQK computes q [s,d] @ k^T (k is [s,d]) -> [s,s].
func matMulQK(q, k []float32, s, d int) []float32 {
	out := make([]float32, s*s)
	for i := 0; i < s; i++ {
		for j := 0; j < s; j++ {
			var acc float32
			for t := 0; t < d; t++ {
				acc += q[i*d+t] * k[j*d+t]
			}
			out[i*s+j] = acc
		}
	}
	return out
}

// matMulAV computes attn [s,s] @ v [s,d] -> [s,d].
func matMulAV(attn, v []float32, s int) []float32 {
	d := len(v) / s
	out := make([]float32, s*d)
	for i := 0; i < s; i++ {
		for j := 0; j < d; j++ {
			var acc float32
			for k := 0; k < s; k++ {
				acc += attn[i*s+k] * v[k*d+j]
			}
			out[i*d+j] = acc
		}
	}
	return out
}

func refAttentionStack(x, k0, v0 []float32, s, d int, wq, wk, wv, wo, w1, w2, wq2, wk2, wv2, wo2, w1b, w2b []byte) (y, kOut, vOut []float32) {
	h0, k1, v1 := attnLayer(x, k0, v0, s, d, wq, wk, wv, wo, w1, w2)
	y, kOut, vOut = attnLayer(h0, k1, v1, s, d, wq2, wk2, wv2, wo2, w1b, w2b)
	return y, kOut, vOut
}

