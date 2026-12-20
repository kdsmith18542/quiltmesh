package pipeline

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func seqShape(extra ...ShapeDim) []ShapeDim {
	return append([]ShapeDim{{Sequence: true}}, extra...)
}

func baseDescriptor() *Descriptor {
	hidden := seqShape(ShapeDim{Fixed: 8})
	return &Descriptor{
		Schema: SchemaVersion, VariantFormat: VariantFormat,
		AllowedCompression: []string{"none", "zstd"},
		Stages: []Stage{
			{
				ID: "embed", Order: 0, GraphFile: "embed.onnx", WeightFiles: []string{"embed.bin"},
				Inputs:  []TensorSpec{{Name: "input_ids", DType: "i64", Shape: []ShapeDim{{Sequence: true}}}},
				Outputs: []TensorSpec{{Name: "hidden", DType: "f16", Shape: hidden}},
				Ops:     []string{"Gather", "Add"}, MaxBatch: 4, ContextMax: 2048,
			},
			{
				ID: "layer-0", Order: 1, GraphFile: "layer0.onnx", WeightFiles: []string{"layer0.bin"},
				Inputs:  []TensorSpec{{Name: "hidden", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "hidden0", DType: "f16", Shape: hidden}},
				Ops:     []string{"MatMul", "Softmax", "Silu"}, Compression: "zstd", MaxBatch: 4, ContextMax: 2048,
			},
			{
				ID: "head", Order: 2, GraphFile: "head.onnx",
				Inputs:  []TensorSpec{{Name: "hidden0", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "logits", DType: "f16", Shape: seqShape(ShapeDim{Fixed: 16})}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 2048,
			},
		},
		Edges: []Edge{{From: "embed", To: "layer-0"}, {From: "layer-0", To: "head"}},
	}
}

func baseOpts() ValidateOptions {
	return ValidateOptions{AllowedFiles: map[string]uint64{
		"embed.onnx": 100, "embed.bin": 1000, "layer0.onnx": 200, "layer0.bin": 2000, "head.onnx": 300,
	}}
}

func TestPipelineDescriptorValidationDigestAndFootprints(t *testing.T) {
	d := baseDescriptor()
	if err := Validate(d, baseOpts()); err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}
	fp, err := StageFootprints(d, baseOpts().AllowedFiles)
	if err != nil || fp["embed"] != 1100 || fp["layer-0"] != 2200 || fp["head"] != 300 {
		t.Fatalf("footprints = %v err=%v", fp, err)
	}
	digest1, err := Digest(d)
	if err != nil {
		t.Fatal(err)
	}
	d2 := baseDescriptor()
	digest2, _ := Digest(d2)
	if digest1 != digest2 || !strings.HasPrefix(digest1, "sha256:") {
		t.Fatalf("digest not deterministic: %s vs %s", digest1, digest2)
	}
	d2.Stages[0].Ops = []string{"Gather"}
	digest3, _ := Digest(d2)
	if digest3 == digest1 {
		t.Fatal("digest did not bind payload")
	}
	// Strict JSON decoding rejects unknown fields/canary/trailing data.
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(raw); err != nil {
		t.Fatalf("decode valid descriptor: %v", err)
	}
	var generic map[string]any
	_ = json.Unmarshal(raw, &generic)
	generic["prompt"] = "QM-PIPELINE-CANARY"
	bad, _ := json.Marshal(generic)
	if _, err := Decode(bad); err == nil {
		t.Fatal("accepted unknown descriptor field")
	}
	if _, err := Decode(append(raw, []byte("{}")...)); err == nil {
		t.Fatal("accepted trailing descriptor JSON")
	}
	if _, err := Decode(nil); err == nil {
		t.Fatal("accepted empty descriptor")
	}
}

func TestPipelineRejectsUnsafeOpsFilesCompressionAndDAGErrors(t *testing.T) {
	for name, mutate := range map[string]func(*Descriptor){
		"control flow op": func(d *Descriptor) { d.Stages[0].Ops = []string{"If"} },
		"unknown op":      func(d *Descriptor) { d.Stages[0].Ops = []string{"CustomKernel"} },
		"duplicate op":    func(d *Descriptor) { d.Stages[0].Ops = []string{"Add", "Add"} },
		"empty ops":       func(d *Descriptor) { d.Stages[0].Ops = nil },
	} {
		d := baseDescriptor()
		mutate(d)
		if err := Validate(d, baseOpts()); !errors.Is(err, ErrDisallowedOp) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	// Contrib ops require explicit allowlist.
	d := baseDescriptor()
	d.Stages[1].Ops = append(d.Stages[1].Ops, "com.microsoft:Attention")
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrDisallowedOp) {
		t.Fatalf("contrib op without allowlist error = %v", err)
	}
	opts := baseOpts()
	opts.AllowedContribOps = []string{"com.microsoft:Attention"}
	if err := Validate(d, opts); err != nil {
		t.Fatalf("allowlisted contrib op rejected: %v", err)
	}
	// The descriptor itself can carry the signed-manifest-bound allowlist.
	bound := baseDescriptor()
	bound.Stages[1].Ops = append(bound.Stages[1].Ops, "com.microsoft:Attention")
	bound.AllowedContribOps = []string{"com.microsoft:Attention"}
	if err := Validate(bound, baseOpts()); err != nil {
		t.Fatalf("descriptor-bound contrib op rejected: %v", err)
	}
	// Contrib entries must be namespaced, unique, bounded and never include
	// standard/forbidden ops.
	for name, list := range map[string][]string{
		"no domain":    {"Attention"},
		"double colon": {"com.microsoft:Attention:Extra"},
		"standard op":  {"ai.onnx:Add"},
		"forbidden op": {"ai.onnx:If"},
		"duplicate":    {"com.microsoft:Attention", "com.microsoft:Attention"},
		"too many entries": func() []string {
			out := make([]string, MaxContribOps+1)
			for i := range out {
				out[i] = "com.microsoft:Op" + string(rune('A'+i%26))
				out[i] += string(rune('a' + i/26))
			}
			return out
		}(),
	} {
		bad := baseDescriptor()
		bad.AllowedContribOps = list
		if err := Validate(bad, baseOpts()); !errors.Is(err, ErrDisallowedOp) {
			t.Fatalf("bad descriptor contrib allowlist %s error = %v", name, err)
		}
	}
	// Missing graph/weight file and bad filename.
	optsMiss := baseOpts()
	delete(optsMiss.AllowedFiles, "layer0.bin")
	if err := Validate(baseDescriptor(), optsMiss); !errors.Is(err, ErrMissingFile) {
		t.Fatalf("missing file error = %v", err)
	}
	d = baseDescriptor()
	d.Stages[0].WeightFiles = []string{"../escape.bin"}
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("path traversal weight error = %v", err)
	}
	// Compression must be in descriptor allowlist.
	d = baseDescriptor()
	d.Stages[1].Compression = "lz4"
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrCompression) {
		t.Fatalf("compression error = %v", err)
	}
	// Tensor mismatch across edge and no matching tensor.
	d = baseDescriptor()
	d.Stages[1].Inputs[0].DType = "f32"
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrTensorMismatch) {
		t.Fatalf("dtype mismatch error = %v", err)
	}
	d = baseDescriptor()
	d.Edges[0] = Edge{From: "embed", To: "head"}
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrTensorMismatch) {
		t.Fatalf("unmatched edge error = %v", err)
	}
	// Cycle rejected.
	d = baseDescriptor()
	d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "hidden0", DType: "f16", Shape: seqShape(ShapeDim{Fixed: 8})})
	d.Edges = append(d.Edges, Edge{From: "head", To: "embed"})
	// head output is logits with different shape than hidden0 input; make an
	// explicit back-edge with matching tensor to test the DAG cycle check.
	d.Stages[2].Outputs = append(d.Stages[2].Outputs, TensorSpec{Name: "back", DType: "f16", Shape: seqShape(ShapeDim{Fixed: 8})})
	d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "back", DType: "f16", Shape: seqShape(ShapeDim{Fixed: 8})})
	d.Edges = append(d.Edges, Edge{From: "head", To: "embed"})
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrInvalidDAG) {
		t.Fatalf("cycle error = %v", err)
	}
	// Self-edge/duplicate stage/missing endpoint.
	d = baseDescriptor()
	d.Edges = []Edge{{From: "embed", To: "embed"}}
	if err := Validate(d, baseOpts()); !errors.Is(err, ErrInvalidDAG) {
		t.Fatalf("self-edge error = %v", err)
	}
}

func TestPipelineExpertGroupValidation(t *testing.T) {
	hidden := seqShape(ShapeDim{Fixed: 8})
	moe := &Descriptor{
		Schema: SchemaVersion, VariantFormat: VariantFormat,
		Stages: []Stage{
			{ID: "router", GraphFile: "router.onnx", Inputs: []TensorSpec{{Name: "hidden", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "routed", DType: "f16", Shape: hidden}}, Ops: []string{"MatMul"}, MaxBatch: 2, ContextMax: 1024},
			{ID: "expert-a", GraphFile: "ea.onnx", Inputs: []TensorSpec{{Name: "routed", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "ea", DType: "f16", Shape: hidden}}, Ops: []string{"MatMul"}, MaxBatch: 2, ContextMax: 1024},
			{ID: "expert-b", GraphFile: "eb.onnx", Inputs: []TensorSpec{{Name: "routed", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "eb", DType: "f16", Shape: hidden}}, Ops: []string{"MatMul"}, MaxBatch: 2, ContextMax: 1024},
			{ID: "combine", GraphFile: "combine.onnx", Inputs: []TensorSpec{
				{Name: "ea", DType: "f16", Shape: hidden}, {Name: "eb", DType: "f16", Shape: hidden}},
				Outputs: []TensorSpec{{Name: "final", DType: "f16", Shape: hidden}}, Ops: []string{"Add"}, MaxBatch: 2, ContextMax: 1024},
		},
		Edges: []Edge{
			{From: "router", To: "expert-a"}, {From: "router", To: "expert-b"},
			{From: "expert-a", To: "combine"}, {From: "expert-b", To: "combine"},
		},
		Experts: []ExpertGroup{{
			Layer: "moe-0", RouterStage: "router", CombineStage: "combine",
			ExpertCount: 4, GroupSize: 2,
			Slices: []ExpertSlice{{StageID: "expert-a", ExpertFrom: 0, ExpertTo: 2}, {StageID: "expert-b", ExpertFrom: 2, ExpertTo: 4}},
		}},
	}
	opts := ValidateOptions{AllowedFiles: map[string]uint64{
		"router.onnx": 10, "ea.onnx": 10, "eb.onnx": 10, "combine.onnx": 10,
	}}
	if err := Validate(moe, opts); err != nil {
		t.Fatalf("valid MoE descriptor rejected: %v", err)
	}
	// Optional routing_tensor/top_k metadata validates integer router outputs.
	routed := *moe
	routed.Stages = append([]Stage(nil), moe.Stages...)
	routed.Stages[0].Outputs = append(append([]TensorSpec(nil), moe.Stages[0].Outputs...),
		TensorSpec{Name: "route", DType: "u32", Shape: hidden})
	routed.Experts = append([]ExpertGroup(nil), moe.Experts...)
	routed.Experts[0].RoutingTensor = "route"
	routed.Experts[0].TopK = 2
	if err := Validate(&routed, opts); err != nil {
		t.Fatalf("valid MoE routing tensor rejected: %v", err)
	}
	for name, mutate := range map[string]func(*Descriptor){
		"missing routing tensor": func(d *Descriptor) { d.Experts[0].RoutingTensor = "missing" },
		"float routing tensor":   func(d *Descriptor) { d.Experts[0].RoutingTensor = "routed" },
		"topk out of range":      func(d *Descriptor) { d.Experts[0].TopK = 5 },
		"gap":                    func(d *Descriptor) { d.Experts[0].Slices[1].ExpertFrom = 3 },
		"overlap":                func(d *Descriptor) { d.Experts[0].Slices[1].ExpertFrom = 1 },
		"undercovered":           func(d *Descriptor) { d.Experts[0].Slices = d.Experts[0].Slices[:1] },
		"router missing":         func(d *Descriptor) { d.Experts[0].RouterStage = "nope" },
		"group too big":          func(d *Descriptor) { d.Experts[0].GroupSize = 5 },
		"duplicate slice":        func(d *Descriptor) { d.Experts[0].Slices[1].StageID = "expert-a" },
	} {
		d := *moe
		d.Experts = append([]ExpertGroup(nil), moe.Experts...)
		d.Experts[0].Slices = append([]ExpertSlice(nil), moe.Experts[0].Slices...)
		mutate(&d)
		if err := Validate(&d, opts); !errors.Is(err, ErrInvalidExpert) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
}

func TestPipelineStateTensorBindingsValidationAndDigest(t *testing.T) {
	withStates := func() *Descriptor {
		d := baseDescriptor()
		fixed := []ShapeDim{{Fixed: 8}}
		d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "hidden_state", DType: "f16", Shape: fixed})
		d.Stages[0].Outputs = append(d.Stages[0].Outputs, TensorSpec{Name: "hidden_state_out", DType: "f16", Shape: fixed})
		d.Stages[0].States = []StateBinding{{Key: "h0", Kind: StateKindHidden, Input: "hidden_state", Output: "hidden_state_out"}}
		d.Stages[2].Inputs = append(d.Stages[2].Inputs, TensorSpec{Name: "kv_in", DType: "f16", Shape: fixed})
		d.Stages[2].Outputs = append(d.Stages[2].Outputs, TensorSpec{Name: "kv_out", DType: "f16", Shape: fixed})
		d.Stages[2].States = []StateBinding{{Key: "kv0", Kind: StateKindKV, Input: "kv_in", Output: "kv_out"}}
		return d
	}
	d := withStates()
	if err := Validate(d, baseOpts()); err != nil {
		t.Fatalf("valid stateful descriptor rejected: %v", err)
	}
	baseDigest, err := Digest(baseDescriptor())
	if err != nil {
		t.Fatal(err)
	}
	stateDigest, err := Digest(d)
	if err != nil || stateDigest == baseDigest {
		t.Fatalf("state bindings not bound into digest: base=%s state=%s err=%v", baseDigest, stateDigest, err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(raw)
	if err != nil || len(decoded.Stages[0].States) != 1 || decoded.Stages[0].States[0].Kind != StateKindHidden ||
		decoded.Stages[2].States[0].Key != "kv0" {
		t.Fatalf("stateful descriptor decode = %+v err=%v", decoded, err)
	}

	badCases := map[string]func(*Descriptor){
		"duplicate key": func(d *Descriptor) {
			d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "dup_in", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].Outputs = append(d.Stages[0].Outputs, TensorSpec{Name: "dup_out", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].States = append(d.Stages[0].States, StateBinding{Key: "h0", Kind: StateKindKV, Input: "dup_in", Output: "dup_out"})
		},
		"bad key":        func(d *Descriptor) { d.Stages[0].States[0].Key = "../bad" },
		"bad kind":       func(d *Descriptor) { d.Stages[0].States[0].Kind = "activation" },
		"missing input":  func(d *Descriptor) { d.Stages[0].States[0].Input = "missing" },
		"missing output": func(d *Descriptor) { d.Stages[0].States[0].Output = "missing" },
		"dtype mismatch": func(d *Descriptor) { d.Stages[0].Outputs[len(d.Stages[0].Outputs)-1].DType = "f32" },
		"shape mismatch": func(d *Descriptor) {
			d.Stages[0].Outputs[len(d.Stages[0].Outputs)-1].Shape = []ShapeDim{{Fixed: 4}}
		},
		"sequence state": func(d *Descriptor) {
			d.Stages[0].Inputs[len(d.Stages[0].Inputs)-1].Shape = seqShape(ShapeDim{Fixed: 8})
			d.Stages[0].Outputs[len(d.Stages[0].Outputs)-1].Shape = seqShape(ShapeDim{Fixed: 8})
		},
		"duplicate output binding": func(d *Descriptor) {
			d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "state_in2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].Outputs = append(d.Stages[0].Outputs, TensorSpec{Name: "state_out2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].States = append(d.Stages[0].States, StateBinding{Key: "h1", Kind: StateKindHidden, Input: "state_in2", Output: "hidden_state_out"})
		},
		"duplicate input binding": func(d *Descriptor) {
			d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "state_in2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].Outputs = append(d.Stages[0].Outputs, TensorSpec{Name: "state_out2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].States = append(d.Stages[0].States, StateBinding{Key: "h1", Kind: StateKindHidden, Input: "hidden_state", Output: "state_out2"})
		},
		"duplicate key binding": func(d *Descriptor) {
			d.Stages[0].Inputs = append(d.Stages[0].Inputs, TensorSpec{Name: "state_in2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].Outputs = append(d.Stages[0].Outputs, TensorSpec{Name: "state_out2", DType: "f16", Shape: []ShapeDim{{Fixed: 8}}})
			d.Stages[0].States = append(d.Stages[0].States, StateBinding{Key: "h0", Kind: StateKindKV, Input: "state_in2", Output: "state_out2"})
		},
		"state cap exceeded": func(d *Descriptor) {
			shape := []ShapeDim{{Fixed: 8_388_609}}
			d.Stages[0].Inputs[len(d.Stages[0].Inputs)-1] = TensorSpec{Name: "hidden_state", DType: "f32", Shape: shape}
			d.Stages[0].Outputs[len(d.Stages[0].Outputs)-1] = TensorSpec{Name: "hidden_state_out", DType: "f32", Shape: shape}
		},
	}
	for name, mutate := range badCases {
		bad := withStates()
		mutate(bad)
		if err := Validate(bad, baseOpts()); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("%s error = %v, want ErrInvalidState", name, err)
		}
	}

	// An edge that only matches state-bound tensor names is not a data edge.
	stateEdge := &Descriptor{
		Schema: SchemaVersion, VariantFormat: VariantFormat,
		Stages: []Stage{
			{ID: "a", GraphFile: "a.onnx", Ops: []string{"Add"}, MaxBatch: 1, ContextMax: 8,
				Inputs: []TensorSpec{
					{Name: "x", DType: "u8", Shape: []ShapeDim{{Fixed: 1}}},
					{Name: "sa_in", DType: "u8", Shape: []ShapeDim{{Fixed: 1}}},
				},
				Outputs: []TensorSpec{{Name: "sa_out", DType: "u8", Shape: []ShapeDim{{Fixed: 1}}}},
				States:  []StateBinding{{Key: "s", Kind: StateKindHidden, Input: "sa_in", Output: "sa_out"}},
			},
			{ID: "b", GraphFile: "b.onnx", Ops: []string{"Add"}, MaxBatch: 1, ContextMax: 8,
				Inputs:  []TensorSpec{{Name: "sa_out", DType: "u8", Shape: []ShapeDim{{Fixed: 1}}}},
				Outputs: []TensorSpec{{Name: "sb_out", DType: "u8", Shape: []ShapeDim{{Fixed: 1}}}},
				States:  []StateBinding{{Key: "s", Kind: StateKindHidden, Input: "sa_out", Output: "sb_out"}},
			},
		},
		Edges: []Edge{{From: "a", To: "b"}},
	}
	if err := Validate(stateEdge, ValidateOptions{AllowedFiles: map[string]uint64{"a.onnx": 1, "b.onnx": 1}}); !errors.Is(err, ErrTensorMismatch) {
		t.Fatalf("state-only edge error = %v, want ErrTensorMismatch", err)
	}
}
