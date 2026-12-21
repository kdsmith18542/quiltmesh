//go:build cgo

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

func stageTestProvider() string {
	return strings.TrimSpace(os.Getenv("QM_STAGE_PROVIDER"))
}

// TestRealModelQwen3StatefulStageSlices runs the stateful Qwen3 export once
// over the prompt through all 9 real stage helpers, then checks the prefill
// hidden state, per-layer KV-cache slots and final top logits against the S9
// reference. Multi-step decode is covered by the daemon relay pipeline test.
func TestRealModelQwen3StatefulStageSlices(t *testing.T) {
	dir := os.Getenv("QM_REAL_MODEL_STATEFUL_ONNX_DIR")
	if dir == "" {
		t.Skip("QM_REAL_MODEL_STATEFUL_ONNX_DIR not set")
	}
	refPath := os.Getenv("QM_REAL_MODEL_REFERENCE_JSON")
	if refPath == "" {
		t.Skip("QM_REAL_MODEL_REFERENCE_JSON not set")
	}
	executor := os.Getenv("QM_STAGE_EXECUTOR")
	if executor == "" {
		t.Skip("QM_STAGE_EXECUTOR not set")
	}
	lib := findTestOnnxRuntime(t)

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
	allowed := make(map[string]uint64, len(files))
	byName := make(map[string]stageexec.File, len(files))
	for _, f := range files {
		allowed[f.Path] = f.Size
		byName[f.Path] = stageexec.File{
			Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256,
		}
	}
	if err := pipeline.Validate(&desc, pipeline.ValidateOptions{AllowedFiles: allowed}); err != nil {
		t.Fatalf("descriptor validation: %v", err)
	}
	statefulStages := 0
	for _, st := range desc.Stages {
		if len(st.States) > 0 {
			statefulStages++
		}
	}
	if statefulStages == 0 {
		t.Fatal("stateful export has no descriptor state bindings")
	}
	rawRef, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read reference: %v", err)
	}
	var ref realModelReference
	if err := json.Unmarshal(rawRef, &ref); err != nil {
		t.Fatalf("decode reference: %v", err)
	}
	if len(ref.Tokens) == 0 || len(ref.Tokens) != len(ref.Last) {
		t.Fatal("reference has no token hidden states")
	}
	seq := uint64(len(ref.Tokens))

	// Root input tensor: prompt token IDs [1, seq] i64.
	root := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1, seq}},
		Data:   make([]byte, len(ref.Tokens)*8),
	}
	for i, tok := range ref.Tokens {
		binary.LittleEndian.PutUint64(root.Data[i*8:], uint64(tok))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const manifestRef = "man:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	stateByKey := map[string]map[string]sharedproto.StageTensor{}
	var hidden sharedproto.StageTensor
	var logits sharedproto.StageTensor
	outputsByLayer := map[int]map[string]sharedproto.StageTensor{}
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
		stateInputs := map[string]pipeline.StateBinding{}
		for _, b := range st.States {
			stateInputs[b.Input] = b
		}
		inputs := make([]sharedproto.StageTensor, 0, len(st.Inputs))
		for _, in := range st.Inputs {
			if _, isState := stateInputs[in.Name]; isState {
				b := stateInputs[in.Name]
				spec := sharedproto.TensorSpec{Name: in.Name, DType: in.DType, Shape: fixedShape(in.Shape)}
				if prev := stateByKey[st.ID][b.Key]; prev.Tensor.Name != "" {
					inputs = append(inputs, sharedproto.StageTensor{Tensor: spec, Data: append([]byte(nil), prev.Data...)})
				} else {
					inputs = append(inputs, sharedproto.StageTensor{Tensor: spec, Data: make([]byte, tensorBytes(spec))})
				}
				continue
			}
			switch in.Name {
			case "input_ids":
				inputs = append(inputs, root)
			default:
				if hidden.Tensor.Name != in.Name {
					t.Fatalf("stage %s input %s has no producer (have %s)", st.ID, in.Name, hidden.Tensor.Name)
				}
				inputs = append(inputs, sharedproto.StageTensor{
					Tensor: sharedproto.TensorSpec{Name: in.Name, DType: "f32", Shape: []uint64{1, seq, 1024}},
					Data:   append([]byte(nil), hidden.Data...),
				})
			}
		}
		start := time.Now()
		outs, err := runner.ExecuteStageTensors(ctx, "lease-stateful-test", inputs)
		runner.Close()
		if err != nil {
			t.Fatalf("stage %s execute: %v", st.ID, err)
		}
		if len(outs) != len(st.Outputs) {
			t.Fatalf("stage %s outputs %d want %d", st.ID, len(outs), len(st.Outputs))
		}
		outByName := map[string]sharedproto.StageTensor{}
		for i, out := range outs {
			if out.Tensor.Name != st.Outputs[i].Name {
				t.Fatalf("stage %s output order %d = %s want %s", st.ID, i, out.Tensor.Name, st.Outputs[i].Name)
			}
			outByName[out.Tensor.Name] = out
		}
		t.Logf("stage %s: %d outputs in %s", st.ID, len(outs), time.Since(start).Round(time.Millisecond))

		if st.ID == "head" {
			logits = outByName["logits"]
			continue
		}
		for _, outSpec := range st.Outputs {
			out := outByName[outSpec.Name]
			if out.Tensor.Name == "" {
				t.Fatalf("stage %s missing output %s", st.ID, outSpec.Name)
			}
			if isStateOutput := func(name string) bool {
				for _, b := range st.States {
					if b.Output == name {
						return true
					}
				}
				return false
			}(outSpec.Name); !isStateOutput {
				hidden = out
			}
		}
		nextState := map[string]sharedproto.StageTensor{}
		for _, b := range st.States {
			out, ok := outByName[b.Output]
			if !ok {
				t.Fatalf("stage %s missing state output %s", st.ID, b.Output)
			}
			nextState[b.Key] = out
		}
		stateByKey[st.ID] = nextState
		if strings.HasPrefix(st.ID, "layers-") {
			layerOut := map[string]sharedproto.StageTensor{}
			for name, out := range outByName {
				if strings.HasPrefix(name, "k_out_l") || strings.HasPrefix(name, "v_out_l") {
					layerOut[name] = out
				}
			}
			// Record per-layer cache outputs keyed by numeric layer suffix.
			for k, v := range layerOut {
				suffix := strings.TrimPrefix(strings.TrimPrefix(k, "k_out_l"), "v_out_l")
				layer := 0
				if suffix == "" {
					t.Fatalf("bad layer suffix in %s", k)
				}
				for _, c := range suffix {
					if c < '0' || c > '9' {
						t.Fatalf("bad layer suffix in %s", k)
					}
					layer = layer*10 + int(c-'0')
				}
				if outputsByLayer[layer] == nil {
					outputsByLayer[layer] = map[string]sharedproto.StageTensor{}
				}
				outputsByLayer[layer][k] = v
			}
		}
	}

	if logits.Tensor.Name == "" {
		t.Fatal("pipeline produced no logits")
	}
	for _, out := range []sharedproto.StageTensor{hidden, logits} {
		if err := sharedproto.ValidateStageTensorData(out.Tensor, out.Data); err != nil {
			t.Fatalf("final output validation: %v", err)
		}
	}

	// Prefill hidden comparison against the S9 reference.
	hiddenVals := f32FromBytes(hidden.Data)
	minHiddenCos, maxHiddenAbs := 1.0, 0.0
	for tok := 0; tok < len(ref.Tokens); tok++ {
		got := hiddenVals[tok*1024 : (tok+1)*1024]
		cos, ok := cosF32(got, ref.Last[tok])
		if !ok {
			t.Fatalf("non-finite hidden token %d", tok)
		}
		if cos < minHiddenCos {
			minHiddenCos = cos
		}
		if m, ok := maxAbsF32(got, ref.Last[tok]); ok && m > maxHiddenAbs {
			maxHiddenAbs = m
		}
	}

	// Stateful KV cache comparison: cache layout [1, kv_heads, cache_len, hd];
	// the first seq slots must match the reference's post-RoPE K/V layout
	// [kv_heads][seq][hd] (tolerant to F32 vs Q8 activation math).
	minKVCos, maxKVAbs := 1.0, 0.0
	kvChecked := 0
	var cacheLen uint64
	for _, st := range desc.Stages {
		for _, b := range st.States {
			if b.Kind == pipeline.StateKindKV {
				for _, in := range st.Inputs {
					if in.Name == b.Input {
						cacheLen = in.Shape[2].Fixed
					}
				}
			}
		}
	}
	if cacheLen == 0 {
		t.Fatal("no KV cache state length found")
	}
	for layer, outMap := range outputsByLayer {
		refLayer, ok := ref.KV[intString(layer)]
		if !ok {
			t.Fatalf("reference missing layer %d KV", layer)
		}
		for kp, refT := range map[string][][][]float32{"k_out": refLayer.K, "v_out": refLayer.V} {
			out, ok := outMap[map[string]string{"k_out": "k_out_l", "v_out": "v_out_l"}[kp]+intString(layer)]
			if !ok {
				t.Fatalf("layer %d missing %s cache output", layer, kp)
			}
			got := f32FromBytes(out.Data)
			var want []float32
			for kvh := 0; kvh < len(refT); kvh++ {
				for tok := 0; tok < len(ref.Tokens); tok++ {
					want = append(want, refT[kvh][tok]...)
				}
			}
			// Extract slots 0..seq-1 for every head from the fixed cache.
			var gotPrefix []float32
			headStride := int(cacheLen) * 128
			for kvh := 0; kvh < len(refT); kvh++ {
				base := kvh * headStride
				gotPrefix = append(gotPrefix, got[base:base+int(seq)*128]...)
			}
			cos, ok := cosF32(gotPrefix, want)
			if !ok {
				t.Fatalf("layer %d %s cache non-finite/shape mismatch", layer, kp)
			}
			if cos < minKVCos {
				minKVCos = cos
			}
			if m, ok := maxAbsF32(gotPrefix, want); ok && m > maxKVAbs {
				maxKVAbs = m
			}
			kvChecked++
		}
	}
	if kvChecked != len(ref.KV)*2 {
		t.Fatalf("KV cache comparison checked %d tensors, want %d", kvChecked, len(ref.KV)*2)
	}

	// Position state should equal the number of prompt tokens after prefill.
	posState := stateByKey["layers-00-03"]["pos"]
	posVal := int64(binary.LittleEndian.Uint64(posState.Data))
	if posVal != int64(seq) {
		t.Fatalf("prefill position state = %d, want %d", posVal, seq)
	}
	// Prefill only touches cache slots 0..seq-1; unwritten slots in a larger
	// fixed cache must stay zero rather than inheriting stale values.
	nonZeroTail := 0
	for layer, outMap := range outputsByLayer {
		for _, cmp := range []struct {
			key string
			kp  string
		}{{"k_out_l" + intString(layer), "k_out"}, {"v_out_l" + intString(layer), "v_out"}} {
			out, ok := outMap[cmp.key]
			if !ok {
				t.Fatalf("layer %d missing %s cache output", layer, cmp.kp)
			}
			if len(out.Tensor.Shape) != 4 || out.Tensor.Shape[2] != cacheLen {
				t.Fatalf("layer %d %s cache shape = %v, want fixed len %d", layer, cmp.kp, out.Tensor.Shape, cacheLen)
			}
			got := f32FromBytes(out.Data)
			headStride := int(cacheLen) * 128
			for kvh := 0; kvh < int(out.Tensor.Shape[1]); kvh++ {
				for slot := seq; slot < cacheLen; slot++ {
					base := kvh*headStride + int(slot)*128
					for _, v := range got[base : base+128] {
						if v != 0 {
							nonZeroTail++
						}
					}
				}
			}
		}
	}
	if nonZeroTail != 0 {
		t.Fatalf("prefill KV cache unwritten tail slots contain %d non-zero values (cache_len=%d seq=%d)", nonZeroTail, cacheLen, seq)
	}
	stageStateBytes := 0
	for _, st := range desc.Stages {
		if len(st.States) == 0 {
			continue
		}
		for _, b := range st.States {
			for _, in := range st.Inputs {
				if in.Name == b.Input {
					spec := sharedproto.TensorSpec{Name: in.Name, DType: in.DType, Shape: fixedShape(in.Shape)}
					stageStateBytes += tensorBytes(spec)
				}
			}
		}
		break
	}
	provider := stageTestProvider()
	if provider == "" {
		provider = "cpu"
	}
	t.Logf("stateful KV cache layout: cache_len=%d used_prefix=%d zero_tail_slots=%d per_layer_stage_state_bytes=%d provider=%s",
		cacheLen, seq, cacheLen-seq, stageStateBytes, provider)

	const vocab = 151936
	logitVals := f32FromBytes(logits.Data)
	base := int(seq-1) * vocab
	lastLogits := logitVals[base : base+vocab]
	bestID, bestLogit := 0, lastLogits[0]
	for i, v := range lastLogits {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			t.Fatalf("non-finite logit at %d", i)
		}
		if v > bestLogit {
			bestID, bestLogit = i, v
		}
	}
	_ = bestLogit
	if len(ref.Top) == 0 || bestID != ref.Top[0].ID {
		t.Fatalf("top-1 token %d != reference %v", bestID, ref.Top)
	}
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
	maxDeltaID := 0
	maxDeltaRefLogProb := 0.0
	for _, rt := range ref.Top {
		onnxLogProb := float64(lastLogits[rt.ID]) - maxL - math.Log(sumExp)
		d := math.Abs(onnxLogProb - rt.LogProb)
		sumΔ += d
		if d > maxΔ {
			maxΔ = d
			maxDeltaID = rt.ID
			maxDeltaRefLogProb = rt.LogProb
		}
	}
	meanΔ := sumΔ / float64(len(ref.Top))
	// Short-context calibration (P3b/P3c) used max 0.15, mean 0.06. At longer
	// prompts the S9 reference's Q8 activation rounding accumulates slightly
	// more drift against F32 ONNX weights; P3j calibrated max 0.20 beyond 128
	// tokens, and P3k calibrated max 0.30 at >=256 tokens (where the worst
	// delta can sit on a very low-probability top-15 tail token while hidden/
	// KV/mean/top-1 bounds stay unchanged).
	maxLogprobDelta := 0.15
	if seq >= 256 {
		maxLogprobDelta = 0.30
	} else if seq > 128 {
		maxLogprobDelta = 0.20
	}
	t.Logf("stateful prefill hidden vs S9 ref: min_cos=%.6f max_abs=%.4f", minHiddenCos, maxHiddenAbs)
	t.Logf("stateful KV cache vs S9 ref: tensors=%d min_cos=%.6f max_abs=%.4f", kvChecked, minKVCos, maxKVAbs)
	t.Logf("stateful top-15 logprob delta vs S9 ref: mean=%.4f max=%.4f max_limit=%.2f worst_id=%d worst_ref_logprob=%.4f",
		meanΔ, maxΔ, maxLogprobDelta, maxDeltaID, maxDeltaRefLogProb)
	if minHiddenCos < 0.985 {
		t.Fatalf("stateful hidden cosine %.6f below 0.985", minHiddenCos)
	}
	if minKVCos < 0.999 {
		t.Fatalf("stateful KV cosine %.6f below 0.999", minKVCos)
	}
	if meanΔ > 0.06 || maxΔ > maxLogprobDelta {
		t.Fatalf("stateful logprob delta mean=%.4f max=%.4f above tolerance (mean<=0.06 max<=%.2f)", meanΔ, maxΔ, maxLogprobDelta)
	}
}

func fixedShape(shape []pipeline.ShapeDim) []uint64 {
	out := make([]uint64, len(shape))
	for i, d := range shape {
		if d.Sequence || d.Fixed == 0 {
			return nil
		}
		out[i] = d.Fixed
	}
	return out
}

func tensorBytes(spec sharedproto.TensorSpec) int {
	esize := map[string]int{"f32": 4, "i64": 8, "u64": 8, "f16": 2, "u8": 1}[spec.DType]
	n := esize
	for _, d := range spec.Shape {
		n *= int(d)
	}
	return n
}

func intString(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
