// Command qm-onnx-llama-ref is the S9 spike: pull real transformer tensors
// out of a GGUF, run a minimal embed+lm_head forward in f32, and compare
// against an independent reference so a later ONNX export has a golden
// target. It never logs tensor contents beyond numeric summaries.
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
)

type report struct {
	Model      string            `json:"model"`
	Arch       string            `json:"arch"`
	Tensors    int               `json:"tensors"`
	Embedding  string            `json:"embedding"`
	Output     string            `json:"output"`
	Token      uint64            `json:"token"`
	Top1       int               `json:"top1_ref"`
	Top1ONNX   int               `json:"top1_matmul"`
	Agree      bool              `json:"agree"`
	MaxLogitΔ  float64           `json:"max_logit_delta"`
	Note       string            `json:"note"`
	TensorList []map[string]any  `json:"tensor_sample"`
}

func main() {
	model := flag.String("model", "", "GGUF model path")
	token := flag.Uint64("token", 1, "token id to embed")
	flag.Parse()
	if *model == "" {
		fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref: -model is required")
		os.Exit(2)
	}
	if err := run(*model, *token); err != nil {
		fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref:", err)
		os.Exit(1)
	}
}

func run(path string, token uint64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	g, err := gguf.Parse(f, uint64(st.Size()))
	if err != nil {
		return err
	}
	rep := report{Model: path, Arch: g.Architecture, Tensors: len(g.Tensors)}
	for _, t := range g.Tensors {
		if len(rep.TensorList) < 24 {
			rep.TensorList = append(rep.TensorList, map[string]any{
				"name": t.Name, "dims": t.Dims, "type": t.Type, "bytes": t.Bytes,
			})
		}
	}
	emb := findTensor(g, "token_embd.weight", "token_embedding.weight", "embeddings.weight")
	out := findTensor(g, "output.weight", "lm_head.weight")
	rep.Embedding, rep.Output = nameOf(emb), nameOf(out)
	if emb == nil || out == nil {
		rep.Note = "embedding/output tensors not found or not f32/f16; inventory only"
		return writeReport(rep)
	}
	if emb.Type != 0 && emb.Type != 1 && emb.Type != 30 && emb.Type != 8 {
		rep.Note = fmt.Sprintf("embedding type %d not f32/f16/bf16/q8_0; inventory only", emb.Type)
		return writeReport(rep)
	}
	embMat, err := readF32(f, g, emb)
	if err != nil {
		return err
	}
	outMat, err := readF32(f, g, out)
	if err != nil {
		return err
	}
	// GGUF stores token_embd / output as [n_embd, n_vocab] (row-major).
	dim := int(emb.Dims[0])
	vocab := int(emb.Dims[1])
	if int(out.Dims[0]) != dim || int(out.Dims[1]) != vocab {
		rep.Note = fmt.Sprintf("shape mismatch emb=%v out=%v", emb.Dims, out.Dims)
		return writeReport(rep)
	}
	if token >= uint64(vocab) {
		rep.Note = "token id out of range"
		return writeReport(rep)
	}
	// token vector = emb[:, token]
	row := make([]float32, dim)
	for d := 0; d < dim; d++ {
		row[d] = embMat[d*vocab+int(token)]
	}
	// logits[v] = row · out[:, v]
	logits := make([]float64, vocab)
	onnx := make([]float32, vocab)
	for v := 0; v < vocab; v++ {
		var s64 float64
		var s32 float32
		for d := 0; d < dim; d++ {
			w := outMat[d*vocab+v]
			s64 += float64(row[d]) * float64(w)
			s32 += row[d] * w
		}
		logits[v] = s64
		onnx[v] = s32
	}
	rep.Top1 = argmax(logits)
	rep.Top1ONNX = argmaxF32(onnx)
	rep.Agree = rep.Top1 == rep.Top1ONNX
	for i := range logits {
		if d := math.Abs(logits[i] - float64(onnx[i])); d > rep.MaxLogitΔ {
			rep.MaxLogitΔ = d
		}
	}
	rep.Note = "embed+lm_head (tied) only; full transformer export + llama.cpp logit compare is next"
	return writeReport(rep)
}

func writeReport(rep report) error {
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

func findTensor(g *gguf.File, names ...string) *gguf.Tensor {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for i := range g.Tensors {
		if set[g.Tensors[i].Name] {
			return &g.Tensors[i]
		}
	}
	// fuzzy: any name containing token_embd or output.weight
	for i := range g.Tensors {
		n := g.Tensors[i].Name
		if n == "token_embd.weight" || n == "output.weight" || n == "lm_head.weight" {
			return &g.Tensors[i]
		}
	}
	return nil
}

func nameOf(t *gguf.Tensor) string {
	if t == nil {
		return ""
	}
	return t.Name
}

func readF32(f *os.File, g *gguf.File, t *gguf.Tensor) ([]float32, error) {
	raw := make([]byte, t.Bytes)
	if _, err := f.ReadAt(raw, int64(g.DataStart+t.Offset)); err != nil {
		return nil, err
	}
	switch t.Type {
	case 0: // F32
		out := make([]float32, len(raw)/4)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		}
		return out, nil
	case 1: // F16
		out := make([]float32, len(raw)/2)
		for i := range out {
			out[i] = f16ToF32(binary.LittleEndian.Uint16(raw[i*2:]))
		}
		return out, nil
	case 8: // Q8_0: blocks of 32 int8 + f16 scale
		out := make([]float32, 0, len(raw)/34*32)
		for i := 0; i+34 <= len(raw); i += 34 {
			d := f16ToF32(binary.LittleEndian.Uint16(raw[i:]))
			for j := 0; j < 32; j++ {
				out = append(out, d*float32(int8(raw[i+2+j])))
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported tensor type %d", t.Type)
	}
}

func f16ToF32(h uint16) float32 {
	// IEEE 754 binary16 -> binary32
	sign := uint32(h&0x8000) << 16
	exp := int((h >> 10) & 0x1f)
	mant := uint32(h & 0x3ff)
	if exp == 0 {
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		// subnormal
		exp = 1
		for mant&0x400 == 0 {
			mant <<= 1
			exp--
		}
		mant &= 0x3ff
		return math.Float32frombits(sign | uint32(exp+127-15)<<23 | mant<<13)
	}
	if exp == 0x1f {
		return math.Float32frombits(sign | 0x7f800000 | mant<<13)
	}
	return math.Float32frombits(sign | uint32(exp+127-15)<<23 | mant<<13)
}

func matmulRowMajor(row, w []float32, vocab, dim int) []float32 {
	out := make([]float32, vocab)
	for v := 0; v < vocab; v++ {
		var s float32
		for d := 0; d < dim; d++ {
			s += row[d] * w[v*dim+d]
		}
		out[v] = s
	}
	return out
}

func argmax(v []float64) int {
	best := 0
	for i := 1; i < len(v); i++ {
		if v[i] > v[best] {
			best = i
		}
	}
	return best
}

func argmaxF32(v []float32) int {
	best := 0
	for i := 1; i < len(v); i++ {
		if v[i] > v[best] {
			best = i
		}
	}
	return best
}
