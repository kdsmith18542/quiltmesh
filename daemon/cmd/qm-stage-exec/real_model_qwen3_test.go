//go:build cgo

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

type realModelRefKV struct {
	K [][][]float32 `json:"k"` // [kv_head][seq][head_dim]
	V [][][]float32 `json:"v"`
}

type realModelRefTop struct {
	ID      int     `json:"id"`
	Logit   float64 `json:"logit"`
	LogProb float64 `json:"logprob"`
}

type realModelReference struct {
	Tokens []int                     `json:"tokens"`
	Norm   [][]float32               `json:"norm"`
	Last   [][]float32               `json:"last"`
	KV     map[string]realModelRefKV `json:"kv"`
	Top    []realModelRefTop         `json:"top"`
}

type realModelFile struct {
	Path   string `json:"path"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256"`
}

func cosF32(a, b []float32) (float64, bool) {
	if len(a) != len(b) || len(a) == 0 {
		return 0, false
	}
	var dot, na, nb float64
	for i := range a {
		av, bv := float64(a[i]), float64(b[i])
		if math.IsNaN(av) || math.IsNaN(bv) || math.IsInf(av, 0) || math.IsInf(bv, 0) {
			return 0, false
		}
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	if na == 0 || nb == 0 {
		return 0, false
	}
	return dot / math.Sqrt(na*nb), true
}

func maxAbsF32(a, b []float32) (float64, bool) {
	if len(a) != len(b) {
		return 0, false
	}
	var m float64
	for i := range a {
		if math.IsNaN(float64(a[i])) || math.IsNaN(float64(b[i])) {
			return 0, false
		}
		d := math.Abs(float64(a[i] - b[i]))
		if d > m {
			m = d
		}
	}
	return m, true
}

// TestRealModelQwen3OnnxStageSlices runs the exported Qwen3 0.6B ONNX stage
// graph slices through the real qm-stage-exec helper and compares the hidden
// states, per-layer post-RoPE K/V and final top logits with the S9 reference
// oracle. It only runs when QM_REAL_MODEL_ONNX_DIR points at an export produced
// by infra/onnx/export_qwen3.py:
//
//	QM_REAL_MODEL_ONNX_DIR=... \
//	QM_STAGE_EXECUTOR=/path/to/qm-stage-exec \
//	QM_REAL_MODEL_REFERENCE_JSON=... \
//	go test ./cmd/qm-stage-exec -run TestRealModelQwen3OnnxStageSlices -v
func TestRealModelQwen3OnnxStageSlices(t *testing.T) {
	dir := os.Getenv("QM_REAL_MODEL_ONNX_DIR")
	if dir == "" {
		t.Skip("QM_REAL_MODEL_ONNX_DIR not set")
	}
	lib := findTestOnnxRuntime(t)
	executor := os.Getenv("QM_STAGE_EXECUTOR")
	if executor == "" {
		t.Skip("QM_STAGE_EXECUTOR not set")
	}
	var desc pipeline.Descriptor
	rawDesc, err := os.ReadFile(filepath.Join(dir, "descriptor.json"))
	if err != nil {
		t.Fatalf("read descriptor: %v", err)
	}
	if err := json.Unmarshal(rawDesc, &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	var files []realModelFile
	rawFiles, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if err != nil {
		t.Fatalf("read files.json: %v", err)
	}
	if err := json.Unmarshal(rawFiles, &files); err != nil {
		t.Fatalf("decode files.json: %v", err)
	}
	allowedFiles := make(map[string]uint64, len(files))
	byName := make(map[string]stageexec.File, len(files))
	for _, f := range files {
		allowedFiles[f.Path] = f.Size
		byName[f.Path] = stageexec.File{
			Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256,
		}
	}
	if err := pipeline.Validate(&desc, pipeline.ValidateOptions{AllowedFiles: allowedFiles}); err != nil {
		t.Fatalf("descriptor validation: %v", err)
	}

	tokens := []int{9707, 198, 9}
	if env := os.Getenv("QM_REAL_MODEL_ONNX_TOKENS"); env != "" {
		tokens = tokens[:0]
		for _, part := range strings.Split(env, ",") {
			v, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				t.Fatalf("bad QM_REAL_MODEL_ONNX_TOKENS: %v", err)
			}
			tokens = append(tokens, v)
		}
	}
	var ref *realModelReference
	if refPath := os.Getenv("QM_REAL_MODEL_REFERENCE_JSON"); refPath != "" {
		raw, err := os.ReadFile(refPath)
		if err != nil {
			t.Fatalf("read reference: %v", err)
		}
		var r realModelReference
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("decode reference: %v", err)
		}
		if len(r.Tokens) != len(tokens) {
			t.Fatalf("reference tokens %v do not match %v", r.Tokens, tokens)
		}
		ref = &r
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const manifestRef = "man:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// Initial root tensor: token IDs [1, seq] i64.
	seq := uint64(len(tokens))
	input := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1, seq}},
		Data:   make([]byte, len(tokens)*8),
	}
	for i, tok := range tokens {
		binary.LittleEndian.PutUint64(input.Data[i*8:], uint64(tok))
	}

	minHiddenCos := 1.0
	maxHiddenAbs := 0.0
	minKVCos := 1.0
	maxKVAbs := 0.0
	hiddenChecked := false
	kvChecked := 0
	var finalHidden []float32
	var finalLogits []float32
	var hiddenData []byte
	hiddenName := ""
	lastLayerID := desc.Stages[len(desc.Stages)-2].ID

	for _, st := range desc.Stages {
		stageFiles := make(map[string]stageexec.File, 1+len(st.WeightFiles))
		stageFiles[st.GraphFile] = byName[st.GraphFile]
		for _, wf := range st.WeightFiles {
			stageFiles[wf] = byName[wf]
		}
		runner, err := stageexec.New(stageexec.Config{
			ExecutorPath: executor, OnnxRuntimePath: lib, Timeout: 120 * time.Second,
			ExecutionProvider: stageTestProvider(),
		}, manifestRef, st, stageFiles)
		if err != nil {
			t.Fatalf("stage %s init: %v", st.ID, err)
		}
		inputs := make([]sharedproto.StageTensor, 0, len(st.Inputs))
		for _, in := range st.Inputs {
			switch in.Name {
			case "input_ids":
				inputs = append(inputs, input)
			case hiddenName:
				inputs = append(inputs, sharedproto.StageTensor{
					Tensor: sharedproto.TensorSpec{Name: hiddenName, DType: "f32", Shape: []uint64{1, seq, 1024}},
					Data:   append([]byte(nil), hiddenData...),
				})
			default:
				t.Fatalf("stage %s unexpected input %s (want %s)", st.ID, in.Name, hiddenName)
			}
		}
		start := time.Now()
		outs, err := runner.ExecuteStageTensors(ctx, "lease-test", inputs)
		elapsed := time.Since(start)
		runner.Close()
		if err != nil {
			t.Fatalf("stage %s execute: %v", st.ID, err)
		}
		if len(outs) != len(st.Outputs) {
			t.Fatalf("stage %s outputs %d want %d", st.ID, len(outs), len(st.Outputs))
		}
		outByName := make(map[string]sharedproto.StageTensor, len(outs))
		for i, out := range outs {
			if out.Tensor.Name != st.Outputs[i].Name {
				t.Fatalf("stage %s output order %d = %s want %s", st.ID, i, out.Tensor.Name, st.Outputs[i].Name)
			}
			outByName[out.Tensor.Name] = out
		}
		t.Logf("stage %s: %d outputs in %s", st.ID, len(outs), elapsed.Round(time.Millisecond))

		if logits, ok := outByName["logits"]; ok {
			if err := sharedproto.ValidateStageTensorData(logits.Tensor, logits.Data); err != nil {
				t.Fatalf("logits validation: %v", err)
			}
			finalLogits = f32FromBytes(logits.Data)
		} else {
			var hidden sharedproto.StageTensor
			for name, out := range outByName {
				if strings.HasPrefix(name, "hidden") && len(out.Tensor.Shape) == 3 {
					hidden = out
					hiddenName = name
					hiddenData = append([]byte(nil), out.Data...)
					break
				}
			}
			if hidden.Tensor.Name == "" {
				t.Fatalf("stage %s missing hidden output", st.ID)
			}
			finalHidden = f32FromBytes(hidden.Data)
			if ref != nil && st.ID == lastLayerID {
				for tok := 0; tok < len(tokens); tok++ {
					got := finalHidden[tok*1024 : (tok+1)*1024]
					want := ref.Last[tok]
					cos, ok := cosF32(got, want)
					if !ok {
						t.Fatalf("non-finite final hidden token %d", tok)
					}
					if cos < minHiddenCos {
						minHiddenCos = cos
					}
					if m, ok := maxAbsF32(got, want); ok && m > maxHiddenAbs {
						maxHiddenAbs = m
					}
					hiddenChecked = true
				}
			}
		}
		if ref != nil {
			for name, out := range outByName {
				if !strings.HasPrefix(name, "k_l") && !strings.HasPrefix(name, "v_l") {
					continue
				}
				layerStr := strings.TrimPrefix(strings.TrimPrefix(name, "k_l"), "v_l")
				layer, err := strconv.Atoi(layerStr)
				if err != nil {
					t.Fatalf("stage %s bad KV name %s", st.ID, name)
				}
				refLayer, ok := ref.KV[strconv.Itoa(layer)]
				if !ok {
					t.Fatalf("reference missing layer %d KV", layer)
				}
				got := f32FromBytes(out.Data)
				// ONNX shape [1, kv_heads, seq, head_dim] flattens as
				// [kv_head][seq][head_dim], matching reference JSON layout.
				var wantFlat []float32
				if strings.HasPrefix(name, "k_l") {
					for kvh := 0; kvh < len(refLayer.K); kvh++ {
						for tok := 0; tok < len(tokens); tok++ {
							wantFlat = append(wantFlat, refLayer.K[kvh][tok]...)
						}
					}
				} else {
					for kvh := 0; kvh < len(refLayer.V); kvh++ {
						for tok := 0; tok < len(tokens); tok++ {
							wantFlat = append(wantFlat, refLayer.V[kvh][tok]...)
						}
					}
				}
				cos, ok := cosF32(got, wantFlat)
				if !ok {
					t.Fatalf("%s non-finite or wrong size got=%d want=%d", name, len(got), len(wantFlat))
				}
				if cos < minKVCos {
					minKVCos = cos
				}
				if m, ok := maxAbsF32(got, wantFlat); ok && m > maxKVAbs {
					maxKVAbs = m
				}
				kvChecked++
			}
		}
	}

	if len(finalLogits) == 0 {
		t.Fatal("pipeline produced no logits")
	}
	const vocab = 151936
	base := (len(tokens) - 1) * vocab
	lastLogits := finalLogits[base : base+vocab]
	for i, v := range lastLogits {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			t.Fatalf("non-finite logit at %d", i)
		}
	}
	type ranked struct {
		id    int
		logit float32
	}
	top := make([]ranked, 0, 15)
	for i, v := range lastLogits {
		if len(top) < 15 {
			top = append(top, ranked{i, v})
			for j := len(top) - 1; j > 0 && top[j].logit > top[j-1].logit; j-- {
				top[j], top[j-1] = top[j-1], top[j]
			}
		} else if v > top[len(top)-1].logit {
			top[len(top)-1] = ranked{i, v}
			for j := len(top) - 1; j > 0 && top[j].logit > top[j-1].logit; j-- {
				top[j], top[j-1] = top[j-1], top[j]
			}
		}
	}
	ids := make([]int, len(top))
	for i := range top {
		ids[i] = top[i].id
	}
	t.Logf("top-15 token ids: %v", ids)

	if ref != nil {
		if len(ref.Top) > 0 && top[0].id != ref.Top[0].ID {
			t.Fatalf("top-1 token %d != reference %d", top[0].id, ref.Top[0].ID)
		}
		// The top-15 token set must match the S9 reference (order may swap a
		// near-tied tail token between F32 dequant and Q8_0 activation math).
		gotSet := make(map[int]bool, len(top))
		for _, t := range top {
			gotSet[t.id] = true
		}
		refSet := make(map[int]bool, len(ref.Top))
		for _, t := range ref.Top {
			refSet[t.ID] = true
		}
		if len(ref.Top) != 0 && len(ref.Top) != len(top) {
			t.Fatalf("top-%d length mismatch: got %v ref %v", len(top), ids, ref.Top)
		}
		for id := range refSet {
			if !gotSet[id] {
				t.Fatalf("top-15 token set mismatch: missing %d (got %v, ref %v)", id, ids, ref.Top)
			}
		}
		// Log-softmax the ONNX last-position logits and compare the reference
		// top-15 logprob deltas (S9 tolerance metric).
		maxL := float64(lastLogits[0])
		for _, v := range lastLogits {
			if float64(v) > maxL {
				maxL = float64(v)
			}
		}
		var sumExp float64
		for _, v := range lastLogits {
			sumExp += math.Exp(float64(v) - maxL)
		}
		var sumΔ, maxΔ float64
		for _, rt := range ref.Top {
			onnxLogProb := float64(lastLogits[rt.ID]) - maxL - math.Log(sumExp)
			d := math.Abs(onnxLogProb - rt.LogProb)
			sumΔ += d
			if d > maxΔ {
				maxΔ = d
			}
		}
		meanΔ := sumΔ / float64(len(ref.Top))
		t.Logf("hidden vs S9 ref: checked=%v min_cos=%.6f max_abs=%.4f", hiddenChecked, minHiddenCos, maxHiddenAbs)
		t.Logf("KV vs S9 ref: tensors=%d min_cos=%.6f max_abs=%.4f", kvChecked, minKVCos, maxKVAbs)
		t.Logf("top-15 logprob delta vs S9 ref: mean=%.4f max=%.4f", meanΔ, maxΔ)
		if !hiddenChecked || kvChecked == 0 {
			t.Fatal("reference comparison did not check hidden/KV outputs")
		}
		// Calibrated real-model tolerances on Qwen3 0.6B: the ONNX stages use
		// F32 dequantized weights while the S9 oracle uses Q8_0 activation
		// quantization, so tail logits and final hidden vectors differ slightly
		// even though top-1 and the top-15 token set agree. Tighten these only
		// with new measured evidence.
		if minHiddenCos < 0.985 {
			t.Fatalf("hidden cosine %.6f below 0.985", minHiddenCos)
		}
		if minKVCos < 0.999 {
			t.Fatalf("KV cosine %.6f below 0.999", minKVCos)
		}
		if meanΔ > 0.06 || maxΔ > 0.15 {
			t.Fatalf("logprob delta mean=%.4f max=%.4f above calibrated tolerance", meanΔ, maxΔ)
		}
	}
}

func f32FromBytes(b []byte) []float32 {
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}
