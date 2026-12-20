package onnx

import (
	"bytes"
	"errors"
	"testing"
)

func addOpts() ValidateOptions {
	return ValidateOptions{AllowedOps: []string{"Add"}}
}

func TestValidateModelSyntheticAddGraph(t *testing.T) {
	raw, err := SyntheticAddModel("input_ids", "hidden", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	info, err := ValidateModel(raw, addOpts())
	if err != nil {
		t.Fatalf("validate valid model: %v", err)
	}
	if info.IRVersion != 7 || len(info.Ops) != 1 || info.Ops[0] != "Add" || info.Nodes != 1 || info.Initializers != 1 {
		t.Fatalf("model info = %+v", info)
	}
	if len(info.Inputs) != 1 || info.Inputs[0].Name != "input_ids" || info.Inputs[0].DType != "i64" ||
		len(info.Inputs[0].Shape) != 1 || info.Inputs[0].Shape[0].Fixed != 3 || info.Inputs[0].Shape[0].Dynamic {
		t.Fatalf("inputs = %+v", info.Inputs)
	}
	if len(info.Outputs) != 1 || info.Outputs[0].Name != "hidden" {
		t.Fatalf("outputs = %+v", info.Outputs)
	}
	if len(info.ExternalWeights) != 0 {
		t.Fatalf("unexpected external weights: %+v", info.ExternalWeights)
	}
}

func TestValidateModelRejectsOpsOpsetsAndMalformedEncoding(t *testing.T) {
	raw, err := SyntheticAddModel("x", "y", "f32", []int64{2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"Mul"}}); !errors.Is(err, ErrDisallowedOp) {
		t.Fatalf("wrong op allowlist error = %v", err)
	}
	if _, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"Add", "Mul"}}); !errors.Is(err, ErrDisallowedOp) {
		t.Fatalf("allowlist/graph op mismatch error = %v", err)
	}
	if _, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"If"}}); !errors.Is(err, ErrDisallowedOp) {
		t.Fatalf("control-flow allowlist error = %v", err)
	}
	if _, err := ValidateModel(nil, addOpts()); !errors.Is(err, ErrInvalidGraph) {
		t.Fatalf("empty graph error = %v", err)
	}
	// Truncated/corrupted protobuf bytes fail closed.
	for _, cut := range []int{1, len(raw) / 2, len(raw) - 1} {
		if _, err := ValidateModel(raw[:cut], addOpts()); err == nil {
			t.Fatalf("accepted truncated graph at %d", cut)
		}
	}
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 0xff
	if _, err := ValidateModel(bad, addOpts()); err == nil {
		t.Fatal("accepted corrupted graph")
	}
	// Model with training_info (field 20) is rejected.
	withTraining := concat(raw, msgFieldBytes(20, []byte{0x08, 0x01}))
	if _, err := ValidateModel(withTraining, addOpts()); !errors.Is(err, ErrDisallowedNode) {
		t.Fatalf("training_info error = %v", err)
	}
	// Model exceeding the bounded graph size is rejected before parsing.
	if _, err := ValidateModel(make([]byte, MaxGraphBytes+1), addOpts()); !errors.Is(err, ErrGraphTooLarge) {
		t.Fatalf("oversized graph error = %v", err)
	}
}

func syntheticModelWithNode(node, extraGraph []byte, opts ...[]byte) []byte {
	typeProto := msgFieldBytes(1, concat(varintField(1, 7), msgFieldBytes(2, shapeProto([]int64{2}))))
	valueInfo := func(name string) []byte {
		return concat(msgFieldBytes(1, []byte(name)), msgFieldBytes(2, typeProto))
	}
	graph := concat(msgFieldBytes(1, node), msgFieldBytes(2, []byte("stage")), extraGraph,
		msgFieldBytes(11, valueInfo("x")), msgFieldBytes(12, valueInfo("y")))
	model := concat(varintField(1, 7), msgFieldBytes(7, graph), msgFieldBytes(8, varintField(2, 13)))
	for _, e := range opts {
		model = append(model, e...)
	}
	return model
}

func nodeWithOp(op, domain string) []byte {
	parts := [][]byte{msgFieldBytes(1, []byte("x")), msgFieldBytes(2, []byte("y")), msgFieldBytes(4, []byte(op))}
	if domain != "" {
		parts = append(parts, msgFieldBytes(7, []byte(domain)))
	}
	return concat(parts...)
}

func TestValidateModelRejectsSubgraphsSparseAndEmbeddedWeights(t *testing.T) {
	// A graph-valued attribute (control flow/subgraph) is rejected even if the
	// op name were somehow allowlisted. onnx.proto3: g = 6, ref_attr_name = 21.
	attr := concat(msgFieldBytes(1, []byte("body")), msgFieldBytes(6, []byte{0x0a, 0x00}))
	nodeWithAttr := concat(nodeWithOp("Add", ""), msgFieldBytes(5, attr))
	raw := syntheticModelWithNode(nodeWithAttr, nil)
	if _, err := ValidateModel(raw, addOpts()); !errors.Is(err, ErrDisallowedNode) {
		t.Fatalf("graph attribute error = %v", err)
	}
	// Reference attributes (function bodies) are rejected.
	refAttr := concat(msgFieldBytes(1, []byte("a")), msgFieldBytes(21, []byte("outer")))
	nodeRef := concat(nodeWithOp("Add", ""), msgFieldBytes(5, refAttr))
	if _, err := ValidateModel(syntheticModelWithNode(nodeRef, nil), addOpts()); !errors.Is(err, ErrDisallowedNode) {
		t.Fatalf("ref_attr error = %v", err)
	}
	// Sparse initializer field 15 is rejected.
	sparse := msgFieldBytes(15, []byte{0x08, 0x01})
	if _, err := ValidateModel(syntheticModelWithNode(nodeWithOp("Add", ""), sparse), addOpts()); !errors.Is(err, ErrUnsupportedTensor) {
		t.Fatalf("sparse initializer error = %v", err)
	}
	// Oversized embedded initializer data is rejected.
	huge := concat(
		msgFieldBytes(1, varint(8)),
		varintField(2, 7),
		msgFieldBytes(8, []byte("zero")),
		msgFieldBytes(9, make([]byte, MaxEmbeddedTensorBytes+1)),
	)
	if _, err := ValidateModel(syntheticModelWithNode(nodeWithOp("Add", ""), msgFieldBytes(5, huge)), addOpts()); !errors.Is(err, ErrEmbeddedWeights) {
		t.Fatalf("embedded weights error = %v", err)
	}
	// Node overload/metadata fields that indicate non-standard node shapes.
	overload := concat(nodeWithOp("Add", ""), msgFieldBytes(8, []byte("o")))
	if _, err := ValidateModel(syntheticModelWithNode(overload, nil), addOpts()); !errors.Is(err, ErrDisallowedNode) {
		t.Fatalf("overload error = %v", err)
	}
}

func externalInitializer(location string, extra map[string]string, embedded []byte) []byte {
	parts := [][]byte{
		msgFieldBytes(1, varint(2)),
		varintField(2, 7),
		msgFieldBytes(8, []byte("weight")),
		varintField(14, 1),
	}
	if len(embedded) > 0 {
		parts = append(parts, msgFieldBytes(9, embedded))
	}
	parts = append(parts, msgFieldBytes(13, concat(msgFieldBytes(1, []byte("location")), msgFieldBytes(2, []byte(location)))))
	for k, v := range extra {
		parts = append(parts, msgFieldBytes(13, concat(msgFieldBytes(1, []byte(k)), msgFieldBytes(2, []byte(v)))))
	}
	return concat(parts...)
}

func TestValidateModelExternalWeightPolicy(t *testing.T) {
	init := externalInitializer("layer0.bin", map[string]string{"offset": "0", "length": "16", "checksum": "sha256:abcd"}, nil)
	raw := syntheticModelWithNode(nodeWithOp("Add", ""), msgFieldBytes(5, init))
	opts := addOpts()
	opts.AllowedWeightFiles = []string{"layer0.bin"}
	info, err := ValidateModel(raw, opts)
	if err != nil {
		t.Fatalf("valid external model rejected: %v", err)
	}
	if len(info.ExternalWeights) != 1 || info.ExternalWeights[0] != "layer0.bin" {
		t.Fatalf("external weights = %+v", info.ExternalWeights)
	}
	// Unlisted external file fails.
	optsBad := addOpts()
	optsBad.AllowedWeightFiles = []string{"other.bin"}
	if _, err := ValidateModel(raw, optsBad); !errors.Is(err, ErrExternalWeight) {
		t.Fatalf("unlisted external weight error = %v", err)
	}
	// Traversal/path/basepath/external+embedded combinations fail closed.
	cases := []map[string]string{
		{"location": "../escape.bin"},
		{"location": "sub/dir.bin"},
		{"basepath": "/tmp"},
		{"offset": "-1"},
		{"offset": "abc"},
		{"checksum": "bad checksum"},
	}
	for _, c := range cases {
		loc := "layer0.bin"
		if v, ok := c["location"]; ok {
			loc = v
		}
		extra := map[string]string{}
		for k, v := range c {
			if k != "location" {
				extra[k] = v
			}
		}
		badInit := externalInitializer(loc, extra, nil)
		badRaw := syntheticModelWithNode(nodeWithOp("Add", ""), msgFieldBytes(5, badInit))
		if _, err := ValidateModel(badRaw, opts); !errors.Is(err, ErrExternalWeight) {
			t.Fatalf("external case %v error = %v", c, err)
		}
	}
	withEmbedded := externalInitializer("layer0.bin", nil, []byte{1, 2, 3})
	if _, err := ValidateModel(syntheticModelWithNode(nodeWithOp("Add", ""), msgFieldBytes(5, withEmbedded)), opts); !errors.Is(err, ErrExternalWeight) {
		t.Fatalf("external initializer with embedded data error = %v", err)
	}
	// Allowed weight names cannot contain traversal or duplicates.
	if _, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"Add"}, AllowedWeightFiles: []string{"../x"}}); !errors.Is(err, ErrExternalWeight) {
		t.Fatalf("bad allowed weight error = %v", err)
	}
}

func TestValidateModelContribOpsRequireOpsetAndAllowlist(t *testing.T) {
	// Contrib op requires explicit domain:op allowlist and matching opset.
	domainOpset := msgFieldBytes(8, concat(msgFieldBytes(1, []byte("com.microsoft")), varintField(2, 1)))
	raw := syntheticModelWithNode(nodeWithOp("Attention", "com.microsoft"), nil, domainOpset)
	if _, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"Add"}}); !errors.Is(err, ErrDisallowedOp) {
		t.Fatalf("unlisted contrib op error = %v", err)
	}
	info, err := ValidateModel(raw, ValidateOptions{AllowedOps: []string{"com.microsoft:Attention"}})
	if err != nil {
		t.Fatalf("allowlisted contrib op rejected: %v", err)
	}
	if len(info.Ops) != 1 || info.Ops[0] != "com.microsoft:Attention" {
		t.Fatalf("contrib ops = %+v", info.Ops)
	}
	// Missing contrib opset import fails closed even when allowlisted.
	noOpset := syntheticModelWithNode(nodeWithOp("Attention", "com.microsoft"), nil)
	if _, err := ValidateModel(noOpset, ValidateOptions{AllowedOps: []string{"com.microsoft:Attention"}}); !errors.Is(err, ErrInvalidGraph) {
		t.Fatalf("missing contrib opset error = %v", err)
	}
	// Dynamic dim params are accepted for graph inputs.
	dynType := msgFieldBytes(1, concat(varintField(1, 7), msgFieldBytes(2, msgFieldBytes(1, msgFieldBytes(2, []byte("seq"))))))
	dynVI := concat(msgFieldBytes(1, []byte("x")), msgFieldBytes(2, dynType))
	fixedType := msgFieldBytes(1, concat(varintField(1, 7), msgFieldBytes(2, shapeProto([]int64{2}))))
	outVI := concat(msgFieldBytes(1, []byte("y")), msgFieldBytes(2, fixedType))
	graph := concat(msgFieldBytes(1, nodeWithOp("Add", "")), msgFieldBytes(2, []byte("g")), msgFieldBytes(11, dynVI), msgFieldBytes(12, outVI))
	model := concat(varintField(1, 7), msgFieldBytes(7, graph), msgFieldBytes(8, varintField(2, 13)))
	info, err = ValidateModel(model, addOpts())
	if err != nil {
		t.Fatalf("dynamic dim model rejected: %v", err)
	}
	if len(info.Inputs) != 1 || !info.Inputs[0].Shape[0].Dynamic || info.Inputs[0].Shape[0].Param != "seq" {
		t.Fatalf("dynamic input = %+v", info.Inputs)
	}
	// Unsupported tensor dtypes (bool/double/string) fail closed.
	for _, et := range []uint64{8, 9, 11} {
		badType := msgFieldBytes(1, concat(varintField(1, et), msgFieldBytes(2, shapeProto([]int64{2}))))
		badGraph := concat(msgFieldBytes(1, nodeWithOp("Add", "")), msgFieldBytes(2, []byte("g")),
			msgFieldBytes(11, concat(msgFieldBytes(1, []byte("x")), msgFieldBytes(2, badType))), msgFieldBytes(12, outVI))
		badModel := concat(varintField(1, 7), msgFieldBytes(7, badGraph), msgFieldBytes(8, varintField(2, 13)))
		if _, err := ValidateModel(badModel, addOpts()); !errors.Is(err, ErrUnsupportedTensor) {
			t.Fatalf("elem type %d error = %v", et, err)
		}
	}
	if !bytes.Contains(raw, []byte("com.microsoft")) {
		t.Fatal("test fixture missing domain")
	}
}
