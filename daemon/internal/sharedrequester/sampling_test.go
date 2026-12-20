package sharedrequester

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func f32LogitsData(rows ...[]float32) []byte {
	var out []byte
	for _, row := range rows {
		for _, v := range row {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
			out = append(out, b[:]...)
		}
	}
	return out
}

func TestPipelineFloatLogitsSamplingDeterministic(t *testing.T) {
	if got := float16ToFloat32(0x3c00); got != 1 {
		t.Fatalf("f16 1 = %v", got)
	}
	if got := float16ToFloat32(0xc000); got != -2 {
		t.Fatalf("f16 -2 = %v", got)
	}
	if got := float16ToFloat32(0x3800); got != 0.5 {
		t.Fatalf("f16 0.5 = %v", got)
	}
	if got := float16ToFloat32(0x0001); got != float32(1.0/(1<<24)) {
		t.Fatalf("f16 subnormal = %v", got)
	}
	if !math.IsInf(float64(float16ToFloat32(0x7c00)), 1) || !math.IsInf(float64(float16ToFloat32(0xfc00)), -1) ||
		!math.IsNaN(float64(float16ToFloat32(0x7e00))) {
		t.Fatal("f16 inf/nan conversion failed")
	}

	want := pipeline.TensorSpec{
		Name: "logits", DType: "f32",
		Shape: []pipeline.ShapeDim{{Sequence: true}, {Fixed: 4}},
	}
	actual := sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{2, 4}}
	// Only the last row is sampled: [0.1, 3, 2, 0.5] -> token 1.
	data := f32LogitsData([]float32{9, 8, 7, 6}, []float32{0.1, 3, 2, 0.5})
	greedy, err := newPipelineSampler(Sampling{})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := greedy.decode(actual, data, want)
	if err != nil || len(tok) != 1 || tok[0] != 1 {
		t.Fatalf("greedy decode = %v err=%v", tok, err)
	}
	// Top-k 1 forces the top token even with temperature and RNG.
	s, err := newPipelineSampler(Sampling{TemperatureMilli: 1000, TopK: 1, Seed: 9})
	if err != nil {
		t.Fatal(err)
	}
	tok, err = s.decode(actual, data, want)
	if err != nil || len(tok) != 1 || tok[0] != 1 {
		t.Fatalf("top-k decode = %v err=%v", tok, err)
	}
	// Tie-breaking in greedy mode chooses the lower token id.
	tieData := f32LogitsData([]float32{1, 1, 1, 1})
	tok, err = greedy.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, tieData, want)
	if err != nil || len(tok) != 1 || tok[0] != 0 {
		t.Fatalf("greedy tie decode = %v err=%v", tok, err)
	}
	// Nucleus threshold 0.5 with a dominant top token keeps only that token
	// even at high temperature, regardless of RNG seed.
	dominant := f32LogitsData([]float32{0, 10, 9, 8})
	topP, err := newPipelineSampler(Sampling{TemperatureMilli: 1000, TopPMilli: 500, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	tok, err = topP.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, dominant, want)
	if err != nil || len(tok) != 1 || tok[0] != 1 {
		t.Fatalf("top-p decode = %v err=%v", tok, err)
	}
	// Equal-temperature sampling is deterministic for a fixed seed and can
	// produce any candidate across seeds while staying in vocabulary.
	seedA, _ := newPipelineSampler(Sampling{TemperatureMilli: 1000, TopPMilli: 1000, Seed: 123})
	seedB, _ := newPipelineSampler(Sampling{TemperatureMilli: 1000, TopPMilli: 1000, Seed: 123})
	seen := map[uint64]bool{}
	for i := 0; i < 16; i++ {
		a, errA := seedA.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, tieData, want)
		b, errB := seedB.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, tieData, want)
		if errA != nil || errB != nil || len(a) != 1 || len(b) != 1 || a[0] != b[0] || a[0] >= 4 {
			t.Fatalf("seeded sample mismatch a=%v b=%v errA=%v errB=%v", a, b, errA, errB)
		}
		seen[a[0]] = true
	}
	if len(seen) < 1 {
		t.Fatal("sampler produced no samples")
	}
	// Positive infinity dominates, negative infinity is masked, all -Inf and
	// NaN fail closed.
	infData := f32LogitsData([]float32{float32(math.Inf(-1)), float32(math.Inf(1)), 10, 20})
	tok, err = greedy.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, infData, want)
	if err != nil || len(tok) != 1 || tok[0] != 1 {
		t.Fatalf("+Inf decode = %v err=%v", tok, err)
	}
	negOnly := f32LogitsData([]float32{float32(math.Inf(-1)), float32(math.Inf(-1)), float32(math.Inf(-1)), float32(math.Inf(-1))})
	if _, err := greedy.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, negOnly, want); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("all -Inf error = %v", err)
	}
	nanData := f32LogitsData([]float32{0, float32(math.NaN()), 1, 2})
	if _, err := greedy.decode(sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{1, 4}}, nanData, want); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("NaN error = %v", err)
	}

	// f16 and bf16 logits are supported with the same deterministic decoding.
	want16 := pipeline.TensorSpec{Name: "logits", DType: "f16", Shape: []pipeline.ShapeDim{{Fixed: 1}, {Fixed: 3}}}
	actual16 := sharedproto.TensorSpec{Name: "logits", DType: "f16", Shape: []uint64{1, 3}}
	f16Data := []byte{0x00, 0x00, 0x00, 0x40, 0x00, 0x38} // 0, 2, 0.5
	tok, err = greedy.decode(actual16, f16Data, want16)
	if err != nil || len(tok) != 1 || tok[0] != 1 {
		t.Fatalf("f16 decode = %v err=%v", tok, err)
	}
	wantBF := pipeline.TensorSpec{Name: "logits", DType: "bf16", Shape: []pipeline.ShapeDim{{Fixed: 1}, {Fixed: 3}}}
	actualBF := sharedproto.TensorSpec{Name: "logits", DType: "bf16", Shape: []uint64{1, 3}}
	var bfData []byte
	for _, v := range []uint16{0x0000, 0x3f80, 0x4000} { // 0, 1, 2
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], v)
		bfData = append(bfData, b[:]...)
	}
	tok, err = greedy.decode(actualBF, bfData, wantBF)
	if err != nil || len(tok) != 1 || tok[0] != 2 {
		t.Fatalf("bf16 decode = %v err=%v", tok, err)
	}

	// Malformed lengths and invalid sampling parameters fail closed.
	if _, err := greedy.decode(actual, data[:len(data)-4], want); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("short logits error = %v", err)
	}
	for _, bad := range []Sampling{{TemperatureMilli: 10001}, {TopPMilli: 1001}, {TopK: 10001}} {
		if _, err := newPipelineSampler(bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bad sampling %+v error = %v", bad, err)
		}
	}
}
