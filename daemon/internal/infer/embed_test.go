package infer

import (
	"encoding/json"
	"math"
	"testing"
)

func TestPoolTokenHiddens(t *testing.T) {
	h := [][]float32{
		{1, 2, 3, 4},
		{3, 2, 1, 0},
		{5, 1, 2, 8},
	}
	mean, err := PoolTokenHiddens(PoolingMean, h)
	if err != nil {
		t.Fatal(err)
	}
	wantMean := []float32{3, 5.0 / 3.0, 2, 4}
	for i := range mean {
		if math.Abs(float64(mean[i]-wantMean[i])) > 1e-6 {
			t.Fatalf("mean[%d]=%v want %v", i, mean[i], wantMean[i])
		}
	}
	cls, _ := PoolTokenHiddens(PoolingCLS, h)
	if cls[0] != 1 || cls[3] != 4 {
		t.Fatalf("cls=%v", cls)
	}
	last, _ := PoolTokenHiddens(PoolingLast, h)
	if last[0] != 5 || last[3] != 8 {
		t.Fatalf("last=%v", last)
	}
	mx, _ := PoolTokenHiddens(PoolingMax, h)
	wantMax := []float32{5, 2, 3, 8}
	for i := range mx {
		if mx[i] != wantMax[i] {
			t.Fatalf("max[%d]=%v want %v", i, mx[i], wantMax[i])
		}
	}
	if _, err := PoolTokenHiddens("avg", h); err == nil {
		t.Fatal("accepted bad pooling")
	}
	if _, err := PoolTokenHiddens(PoolingMean, nil); err == nil {
		t.Fatal("accepted empty hidden")
	}
}

func TestTruncateHidden(t *testing.T) {
	h := [][]float32{{1}, {2}, {3}}
	got, ok := TruncateHidden(h, 2, true)
	if !ok || len(got) != 2 {
		t.Fatalf("truncate=true got %v ok=%v", got, ok)
	}
	if _, ok := TruncateHidden(h, 2, false); ok {
		t.Fatal("truncate=false should reject overlong input")
	}
	got, ok = TruncateHidden(h, 10, false)
	if !ok || len(got) != 3 {
		t.Fatalf("under-length should pass, got %d", len(got))
	}
}

func TestL2Normalize(t *testing.T) {
	v := []float32{3, 4}
	L2Normalize(v)
	if math.Abs(float64(v[0]-0.6)) > 1e-6 || math.Abs(float64(v[1]-0.8)) > 1e-6 {
		t.Fatalf("L2Normalize=%v", v)
	}
	z := []float32{0, 0}
	L2Normalize(z)
	if z[0] != 0 || z[1] != 0 {
		t.Fatalf("zero vector changed: %v", z)
	}
}

func TestParseEmbedResponseShapes(t *testing.T) {
	cases := map[string]struct {
		raw  string
		want int // hidden states
		dim  int
	}{
		"top-level array rows": {`[{"index":0,"embedding":[[1,2,3]]}]`, 1, 3},
		"object flat vector":   {`{"embedding":[1,2,3]}`, 1, 3},
		"object nested":        {`{"embedding":[[1,2],[3,4]]}`, 2, 2},
		"openai data":          {`{"object":"list","data":[{"embedding":[1,2,3,4]}]}`, 1, 4},
		"embeddings plural":    {`{"embeddings":[[1,2],[3,4],[5,6]]}`, 3, 2},
	}
	for name, tc := range cases {
		seq, err := parseEmbedResponse(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(seq) != tc.want || len(seq[0]) != tc.dim {
			t.Fatalf("%s: seq=%v want %d x %d", name, seq, tc.want, tc.dim)
		}
	}
	if _, err := parseEmbedResponse(json.RawMessage(`{"object":"list","data":[]}`)); err == nil {
		t.Fatal("accepted empty openai data")
	}
}
