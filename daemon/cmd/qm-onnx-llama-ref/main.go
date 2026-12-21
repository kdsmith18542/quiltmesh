// Command qm-onnx-llama-ref is the S9 spike: run a real Qwen3 GGUF through a
// single-token forward (embed → all blocks → tied lm_head) and compare the
// resulting logits with llama-server's first-token logprobs.
//
// GGUF/ggml layout: dim0 is contiguous. token_embd is [n_embd, n_vocab],
// weight matrices are [n_in, n_out] (y = Wᵀ x in row-major terms).
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
)

type tensorMap map[string]*gguf.Tensor

type report struct {
	Model     string        `json:"model"`
	Arch      string        `json:"arch"`
	Layers    int           `json:"layers"`
	Dim       int           `json:"dim"`
	Heads     int           `json:"heads"`
	KVHeads   int           `json:"kv_heads"`
	HeadDim   int           `json:"head_dim"`
	Token     int           `json:"token"`
	Top1Ref   int           `json:"top1_ref"`
	Top1LLama int           `json:"top1_llama,omitempty"`
	Agree     bool          `json:"agree"`
	Compare   *logitCompare `json:"llama_compare,omitempty"`
	Note      string        `json:"note"`
}

type logitCompare struct {
	PromptToken  int              `json:"prompt_token"`
	LlamaTop1    int              `json:"llama_top1"`
	OursTop1     int              `json:"ours_top1"`
	Top1Match    bool             `json:"top1_match"`
	N            int              `json:"n_compared"`
	MeanAbsΔ     float64          `json:"mean_abs_logprob_delta"`
	MaxAbsΔ      float64          `json:"max_abs_logprob_delta"`
	SpearmanTopK float64          `json:"spearman_topk"`
	LlamaTop     []map[string]any `json:"llama_top"`
	OursTop      []map[string]any `json:"ours_top"`
}

func main() {
	model := flag.String("model", "", "GGUF model path")
	token := flag.Int("token", 9707, "prompt token id (single-token forward)")
	tokens := flag.String("tokens", "", "comma-separated token ids (multi-token forward; with -dump-layers writes NORM@i per token)")
	seqJSON := flag.String("seq-json", "", "multi-token forward: write NORM/last hidden, per-layer KV and last-token top logits JSON to this path")
	generateSteps := flag.Int("generate-steps", 0, "greedy autoregressive decode steps to run from -tokens")
	generateJSON := flag.String("generate-json", "", "write generated tokens and per-step top logits JSON to this path")
	ropeTheta := flag.Float64("rope-theta", 1e6, "RoPE theta (Qwen3 default 1e6)")
	llama := flag.String("llama-logprobs", "", "optional JSON file with llama-server top_logprobs")
	dump := flag.String("dump-layers", "", "write per-layer hidden (L0..Ln) to this file and exit")
	eps := flag.Float64("rms-eps", 1e-6, "RMSNorm epsilon")
	list := flag.Bool("list-tensors", false, "print all tensor names and exit")
	q8in := flag.Bool("q8-input", true, "round-trip activations through Q8_0 before matmul (ggml Q8_0 gemv parity)")
	blk := flag.Int("dump-block", -1, "dump intermediates for one block and exit")
	rows := flag.String("dump-emb-rows", "", "comma-separated token ids; print their embedding rows as JSON and exit")
	flag.Parse()
	if *model == "" {
		fmt.Fprintln(os.Stderr, "usage: qm-onnx-llama-ref -model file.gguf [-token N] [-llama-logprobs top.json]")
		os.Exit(2)
	}
	rmsNormEps = float32(*eps)
	q8InputRoundTrip = *q8in
	if *blk >= 0 {
		f, err := os.Open(*model)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		st, _ := f.Stat()
		g, err := gguf.Parse(f, uint64(st.Size()))
		if err != nil {
			panic(err)
		}
		tensors := tensorMap{}
		for i := range g.Tensors {
			tensors[g.Tensors[i].Name] = &g.Tensors[i]
		}
		embT := tensors["token_embd.weight"]
		dim := int(embT.Dims[0])
		emb, err := readF32(f, g, embT)
		if err != nil {
			panic(err)
		}
		qT := tensors["blk.0.attn_q.weight"]
		kT := tensors["blk.0.attn_k.weight"]
		qN := tensors["blk.0.attn_q_norm.weight"]
		headDim := int(qN.Dims[0])
		nHead := int(qT.Dims[1]) / headDim
		nKV := int(kT.Dims[1]) / headDim
		h := make([]float32, dim)
		copy(h, emb[*token*dim:(*token+1)*dim])
		for layer := 0; layer < *blk; layer++ {
			h, err = forwardBlock(f, g, tensors, layer, h, dim, nHead, nKV, headDim)
			if err != nil {
				panic(err)
			}
		}
		// intermediates of block *blk
		get := func(name string) []float32 {
			v, err := readF32(f, g, tensors[name])
			if err != nil {
				panic(err)
			}
			return v
		}
		ln := rmsNorm(h, get(fmt.Sprintf("blk.%d.attn_norm.weight", *blk)))
		writeLine := func(name string, v []float32) {
			fmt.Printf("%s", name)
			for _, x := range v {
				fmt.Printf(" %.6f", x)
			}
			fmt.Println()
		}
		writeLine("IN", h)
		writeLine("attn_norm", ln)
		wq2 := get(fmt.Sprintf("blk.%d.attn_q.weight", *blk))
		wk2 := get(fmt.Sprintf("blk.%d.attn_k.weight", *blk))
		wv2 := get(fmt.Sprintf("blk.%d.attn_v.weight", *blk))
		wo2 := get(fmt.Sprintf("blk.%d.attn_output.weight", *blk))
		qNw := get(fmt.Sprintf("blk.%d.attn_q_norm.weight", *blk))
		kNw := get(fmt.Sprintf("blk.%d.attn_k_norm.weight", *blk))
		q := matVec(ln, wq2, dim, nHead*headDim)
		k := matVec(ln, wk2, dim, nKV*headDim)
		v := matVec(ln, wv2, dim, nKV*headDim)
		writeLine("Q_pre", q)
		for hh := 0; hh < nHead; hh++ {
			off := hh * headDim
			copy(q[off:off+headDim], rmsNorm(q[off:off+headDim], qNw))
		}
		for hh := 0; hh < nKV; hh++ {
			off := hh * headDim
			copy(k[off:off+headDim], rmsNorm(k[off:off+headDim], kNw))
		}
		writeLine("Q_post", q)
		writeLine("K_post", k)
		writeLine("V", v)
		ctx := make([]float32, nHead*headDim)
		for hh := 0; hh < nHead; hh++ {
			kvh := hh * nKV / nHead
			copy(ctx[hh*headDim:(hh+1)*headDim], v[kvh*headDim:(kvh+1)*headDim])
		}
		attnOut := matVec(ctx, wo2, nHead*headDim, dim)
		writeLine("attn_out", attnOut)
		sa := make([]float32, dim)
		for i := range sa {
			sa[i] = h[i] + attnOut[i]
		}
		writeLine("ffn_inp", sa)
		wg := get(fmt.Sprintf("blk.%d.ffn_gate.weight", *blk))
		wu := get(fmt.Sprintf("blk.%d.ffn_up.weight", *blk))
		wd := get(fmt.Sprintf("blk.%d.ffn_down.weight", *blk))
		fn := rmsNorm(sa, get(fmt.Sprintf("blk.%d.ffn_norm.weight", *blk)))
		writeLine("ffn_norm", fn)
		hidden := int(tensors[fmt.Sprintf("blk.%d.ffn_gate.weight", *blk)].Dims[1])
		gate := matVec(fn, wg, dim, hidden)
		up := matVec(fn, wu, dim, hidden)
		writeLine("ffn_gate", gate)
		writeLine("ffn_up", up)
		for i := range gate {
			gate[i] = silu(gate[i]) * up[i]
		}
		writeLine("ffn_swiglu", gate)
		down := matVec(gate, wd, hidden, dim)
		writeLine("ffn_out", down)
		for i := range sa {
			sa[i] += down[i]
		}
		writeLine("l_out", sa)
		return
	}
	if *rows != "" {
		f, err := os.Open(*model)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		st, _ := f.Stat()
		g, err := gguf.Parse(f, uint64(st.Size()))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		embT := g.Tensors
		var emb *gguf.Tensor
		for i := range embT {
			if embT[i].Name == "token_embd.weight" {
				emb = &embT[i]
			}
		}
		dim := int(emb.Dims[0])
		mat, err := readF32(f, g, emb)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		out := map[string][]float32{}
		for _, part := range strings.Split(*rows, ",") {
			id, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				continue
			}
			out[strconv.Itoa(id)] = mat[id*dim : (id+1)*dim]
		}
		raw, _ := json.Marshal(out)
		fmt.Println(string(raw))
		return
	}
	if *list {
		f, err := os.Open(*model)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		st, _ := f.Stat()
		g, err := gguf.Parse(f, uint64(st.Size()))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, tt := range g.Tensors {
			fmt.Printf("%s\t%v\ttype=%d\tbytes=%d\toff=%d\n", tt.Name, tt.Dims, tt.Type, tt.Bytes, tt.Offset)
		}
		return
	}
	if *dump != "" {
		toks := []int{*token}
		if *tokens != "" {
			toks = parseIntList(*tokens)
			if len(toks) == 0 {
				fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref: empty -tokens")
				os.Exit(1)
			}
		}
		if err := dumpLayers(*model, toks, *dump, float32(*ropeTheta)); err != nil {
			fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref:", err)
			os.Exit(1)
		}
		return
	}
	if *tokens != "" {
		toks := parseIntList(*tokens)
		if len(toks) == 0 {
			fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref: empty -tokens")
			os.Exit(1)
		}
		if *generateSteps > 0 {
			if err := generateSeq(*model, toks, *generateSteps, float32(*ropeTheta), *generateJSON, *seqJSON); err != nil {
				fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref:", err)
				os.Exit(1)
			}
			return
		}
		if err := runSeq(*model, toks, *llama, float32(*ropeTheta), *seqJSON); err != nil {
			fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*model, *token, *llama); err != nil {
		fmt.Fprintln(os.Stderr, "qm-onnx-llama-ref:", err)
		os.Exit(1)
	}
}

func parseIntList(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.Atoi(part)
		if err != nil {
			continue
		}
		out = append(out, id)
	}
	return out
}

func run(path string, token int, llamaPath string) error {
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
	tensors := tensorMap{}
	for i := range g.Tensors {
		tensors[g.Tensors[i].Name] = &g.Tensors[i]
	}
	embT := tensors["token_embd.weight"]
	if embT == nil {
		return fmt.Errorf("missing token_embd.weight")
	}
	dim := int(embT.Dims[0])
	vocab := int(embT.Dims[1])
	if token < 0 || token >= vocab {
		return fmt.Errorf("token %d out of range %d", token, vocab)
	}
	// Infer GQA layout from blk.0.
	qT := tensors["blk.0.attn_q.weight"]
	kT := tensors["blk.0.attn_k.weight"]
	qNorm := tensors["blk.0.attn_q_norm.weight"]
	if qT == nil || kT == nil || qNorm == nil {
		return fmt.Errorf("missing blk.0 attention tensors")
	}
	headDim := int(qNorm.Dims[0])
	nHead := int(qT.Dims[1]) / headDim
	nKV := int(kT.Dims[1]) / headDim
	nLayers := 0
	for name := range tensors {
		if strings.HasPrefix(name, "blk.") && strings.HasSuffix(name, ".attn_norm.weight") {
			nLayers++
		}
	}

	load := func(t *gguf.Tensor) ([]float32, error) {
		return readF32(f, g, t)
	}
	emb, err := load(embT)
	if err != nil {
		return err
	}
	outNormT := tensors["output_norm.weight"]
	if outNormT == nil {
		return fmt.Errorf("missing output_norm.weight")
	}
	outNorm, err := load(outNormT)
	if err != nil {
		return err
	}

	// Single-token hidden state from the embedding table.
	h := make([]float32, dim)
	copy(h, emb[token*dim:(token+1)*dim])

	for layer := 0; layer < nLayers; layer++ {
		h, err = forwardBlock(f, g, tensors, layer, h, dim, nHead, nKV, headDim)
		if err != nil {
			return fmt.Errorf("blk.%d: %w", layer, err)
		}
	}

	// output_norm + tied lm_head
	h = rmsNorm(h, outNorm)
	logits := make([]float64, vocab)
	for v := 0; v < vocab; v++ {
		var s float64
		for d := 0; d < dim; d++ {
			s += float64(h[d]) * float64(emb[v*dim+d])
		}
		logits[v] = s
	}
	// log-softmax for logprob comparison
	maxL := logits[0]
	for _, x := range logits {
		if x > maxL {
			maxL = x
		}
	}
	var sumExp float64
	for _, x := range logits {
		sumExp += math.Exp(x - maxL)
	}
	logProb := make([]float64, vocab)
	for i, x := range logits {
		logProb[i] = x - maxL - math.Log(sumExp)
	}

	top := topK(logProb, 15)
	rep := report{
		Model: path, Arch: g.Architecture, Layers: nLayers, Dim: dim,
		Heads: nHead, KVHeads: nKV, HeadDim: headDim, Token: token,
		Top1Ref: top[0].id,
	}
	rep.Note = fmt.Sprintf("single-token forward (pos-0 RoPE is identity), %d layers", nLayers)

	if llamaPath != "" {
		cmp, err := compareLlama(llamaPath, logProb, top)
		if err != nil {
			return err
		}
		rep.Compare = cmp
		rep.Top1LLama = cmp.LlamaTop1
		rep.Agree = cmp.Top1Match
	}

	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	if llamaPath != "" {
		// Also dump our top-k for the compare field.
		var extra struct {
			OursTop []map[string]any `json:"ours_top"`
		}
		for _, e := range top {
			extra.OursTop = append(extra.OursTop, map[string]any{"id": e.id, "logprob": e.lp})
		}
		// Print a side table on stderr for humans.
		fmt.Fprintln(os.Stderr, "ours top:", extra.OursTop)
	}
	return nil
}

func forwardBlock(f *os.File, g *gguf.File, ts tensorMap, layer int, x []float32, dim, nHead, nKV, headDim int) ([]float32, error) {
	get := func(name string) ([]float32, error) {
		t := ts[name]
		if t == nil {
			return nil, fmt.Errorf("missing tensor %s", name)
		}
		return readF32(f, g, t)
	}
	getQ8 := func(name string) []byte {
		t := ts[name]
		if t == nil || t.Type != 8 {
			return nil
		}
		raw, err := readQ8Raw(f, g, t)
		if err != nil {
			return nil
		}
		return raw
	}
	// Prefer ggml Q8_0×Q8_0 integer gemv when the weight is packed Q8_0.
	mv := func(x, w []float32, raw []byte, nIn, nOut int) []float32 {
		if raw != nil {
			return matVecQ8Int(x, raw, nIn, nOut)
		}
		return matVec(x, w, nIn, nOut)
	}
	attnNorm, err := get(fmt.Sprintf("blk.%d.attn_norm.weight", layer))
	if err != nil {
		return nil, err
	}
	wq, err := get(fmt.Sprintf("blk.%d.attn_q.weight", layer))
	if err != nil {
		return nil, err
	}
	wk, err := get(fmt.Sprintf("blk.%d.attn_k.weight", layer))
	if err != nil {
		return nil, err
	}
	wv, err := get(fmt.Sprintf("blk.%d.attn_v.weight", layer))
	if err != nil {
		return nil, err
	}
	wo, err := get(fmt.Sprintf("blk.%d.attn_output.weight", layer))
	if err != nil {
		return nil, err
	}
	qNorm, err := get(fmt.Sprintf("blk.%d.attn_q_norm.weight", layer))
	if err != nil {
		return nil, err
	}
	kNorm, err := get(fmt.Sprintf("blk.%d.attn_k_norm.weight", layer))
	if err != nil {
		return nil, err
	}

	// RMSNorm then QKV. Weight layout [n_in, n_out] with n_in contiguous.
	n := rmsNorm(x, attnNorm)
	q := mv(n, wq, getQ8(fmt.Sprintf("blk.%d.attn_q.weight", layer)), dim, nHead*headDim)
	k := mv(n, wk, getQ8(fmt.Sprintf("blk.%d.attn_k.weight", layer)), dim, nKV*headDim)
	v := mv(n, wv, getQ8(fmt.Sprintf("blk.%d.attn_v.weight", layer)), dim, nKV*headDim)

	// Per-head QK norm, then RoPE at position 0 (identity).
	for h := 0; h < nHead; h++ {
		off := h * headDim
		copy(q[off:off+headDim], rmsNorm(q[off:off+headDim], qNorm))
	}
	for h := 0; h < nKV; h++ {
		off := h * headDim
		copy(k[off:off+headDim], rmsNorm(k[off:off+headDim], kNorm))
	}
	// pos=0: cos=1, sin=0 → no rotation.

	// Single token: attention weights are softmax([score]) = 1, so each head
	// returns its V. Expand KV heads to Q heads (GQA).
	ctx := make([]float32, nHead*headDim)
	for h := 0; h < nHead; h++ {
		kvh := h * nKV / nHead
		copy(ctx[h*headDim:(h+1)*headDim], v[kvh*headDim:(kvh+1)*headDim])
	}
	// Output projection [n_in=n_head*head_dim, n_out=dim]
	attnOut := mv(ctx, wo, getQ8(fmt.Sprintf("blk.%d.attn_output.weight", layer)), nHead*headDim, dim)
	for i := range x {
		x[i] += attnOut[i]
	}

	// MLP
	ffnNorm, err := get(fmt.Sprintf("blk.%d.ffn_norm.weight", layer))
	if err != nil {
		return nil, err
	}
	wg, err := get(fmt.Sprintf("blk.%d.ffn_gate.weight", layer))
	if err != nil {
		return nil, err
	}
	wu, err := get(fmt.Sprintf("blk.%d.ffn_up.weight", layer))
	if err != nil {
		return nil, err
	}
	wd, err := get(fmt.Sprintf("blk.%d.ffn_down.weight", layer))
	if err != nil {
		return nil, err
	}
	n2 := rmsNorm(x, ffnNorm)
	hidden := 0
	if t := ts[fmt.Sprintf("blk.%d.ffn_gate.weight", layer)]; t != nil {
		hidden = int(t.Dims[1])
	}
	gate := mv(n2, wg, getQ8(fmt.Sprintf("blk.%d.ffn_gate.weight", layer)), dim, hidden)
	up := mv(n2, wu, getQ8(fmt.Sprintf("blk.%d.ffn_up.weight", layer)), dim, hidden)
	for i := range gate {
		gate[i] = silu(gate[i]) * up[i]
	}
	down := mv(gate, wd, getQ8(fmt.Sprintf("blk.%d.ffn_down.weight", layer)), hidden, dim)
	for i := range x {
		x[i] += down[i]
	}
	return x, nil
}

func readF32(f *os.File, g *gguf.File, t *gguf.Tensor) ([]float32, error) {
	raw := make([]byte, t.Bytes)
	if _, err := f.ReadAt(raw, int64(g.DataStart+t.Offset)); err != nil {
		return nil, err
	}
	switch t.Type {
	case 0:
		out := make([]float32, len(raw)/4)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		}
		return out, nil
	case 1:
		out := make([]float32, len(raw)/2)
		for i := range out {
			out[i] = f16ToF32(binary.LittleEndian.Uint16(raw[i*2:]))
		}
		return out, nil
	case 8: // Q8_0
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

// f16ToF32 is a bit-exact port of ggml_compute_fp16_to_fp32 (ggml-impl.h).
// The previous hand-rolled exp/mant path could disagree with ggml on
// subnormals and some mid-range values, which showed up as Q8_0 scale error.
func f16ToF32(h uint16) float32 {
	w := uint32(h) << 16
	sign := w & 0x80000000
	twoW := w + w

	const expOffset = 0xE0 << 23
	expScale := math.Float32frombits(0x7800000) // 0x1.0p-112
	normalized := math.Float32frombits((twoW>>4)+expOffset) * expScale

	const magicMask = 126 << 23
	magicBias := float32(0.5)
	denormalized := math.Float32frombits((twoW>>17)|magicMask) - magicBias

	const denormalizedCutoff = 1 << 27
	var result uint32
	if twoW < denormalizedCutoff {
		result = sign | math.Float32bits(denormalized)
	} else {
		result = sign | math.Float32bits(normalized)
	}
	return math.Float32frombits(result)
}

// matVec computes y = Wᵀ x for a GGUF weight packed as [n_in, n_out] with
// n_in contiguous: W[i + j*n_in] multiplies x[i] into y[j].
// quantizeQ8 packs x into Q8_0 blocks the way quantize_row_q8_0_ref does.
func quantizeQ8(x []float32) (d []float32, qs []int8) {
	const qk = 32
	nb := (len(x) + qk - 1) / qk
	d = make([]float32, nb)
	qs = make([]int8, nb*qk)
	for b := 0; b < nb; b++ {
		amax := float32(0)
		for j := 0; j < qk && b*qk+j < len(x); j++ {
			v := x[b*qk+j]
			if v < 0 {
				v = -v
			}
			if v > amax {
				amax = v
			}
		}
		scale := amax / 127
		var id float32
		if scale != 0 {
			id = 1 / scale
		}
		d[b] = scale
		for j := 0; j < qk && b*qk+j < len(x); j++ {
			qs[b*qk+j] = int8(math.Round(float64(x[b*qk+j] * id)))
		}
	}
	return d, qs
}

// quantizeQ8RoundTrip quantizes and dequantizes x like a Q8_0 gemm input.
// readQ8Raw returns packed Q8_0 bytes (34 bytes per 32 values).
func readQ8Raw(f *os.File, g *gguf.File, t *gguf.Tensor) ([]byte, error) {
	if t.Type != 8 {
		return nil, fmt.Errorf("tensor %s type %d is not Q8_0", t.Name, t.Type)
	}
	raw := make([]byte, t.Bytes)
	if _, err := f.ReadAt(raw, int64(g.DataStart+t.Offset)); err != nil {
		return nil, err
	}
	return raw, nil
}

// matVecQ8Int is ggml Q8_0×Q8_0 gemv: activation quantized to Q8_0,
// weights left packed (nIn contiguous per output). w is raw Q8_0 bytes
// (34 bytes/block). nIn must be a multiple of 32 (pad in the caller).
func matVecQ8Int(x []float32, w []byte, nIn, nOut int) []float32 {
	const qk = 32
	nb := (nIn + qk - 1) / qk
	xd, xq := quantizeQ8(x)
	y := make([]float32, nOut)
	for j := 0; j < nOut; j++ {
		var acc float64
		base := j * nIn
		for b := 0; b < nb; b++ {
			off := (base/qk + b) * 34
			if off+34 > len(w) {
				break
			}
			wd := f16ToF32(binary.LittleEndian.Uint16(w[off:]))
			var dot int32
			for i := 0; i < qk && b*qk+i < nIn; i++ {
				dot += int32(xq[b*qk+i]) * int32(int8(w[off+2+i]))
			}
			acc += float64(xd[b]) * float64(wd) * float64(dot)
		}
		y[j] = float32(acc)
	}
	return y
}

func quantizeQ8RoundTrip(x []float32) []float32 {
	d, qs := quantizeQ8(x)
	out := make([]float32, len(x))
	for i := range x {
		out[i] = d[i/32] * float32(qs[i])
	}
	return out
}

var q8InputRoundTrip = false

func matVec(x, w []float32, nIn, nOut int) []float32 {
	if q8InputRoundTrip {
		x = quantizeQ8RoundTrip(x)
	}
	y := make([]float32, nOut)
	for j := 0; j < nOut; j++ {
		var s float32
		base := j * nIn
		for i := 0; i < nIn; i++ {
			s += x[i] * w[base+i]
		}
		y[j] = s
	}
	return y
}

var rmsNormEps = float32(1e-6)

func rmsNorm(x, w []float32) []float32 {
	var ss float32
	for _, v := range x {
		ss += v * v
	}
	scale := 1 / float32(math.Sqrt(float64(ss)/float64(len(x))+float64(rmsNormEps)))
	out := make([]float32, len(x))
	for i := range x {
		out[i] = x[i] * scale * w[i]
	}
	return out
}

func silu(x float32) float32 {
	return x / (1 + float32(math.Exp(float64(-x))))
}

type scored struct {
	id int
	lp float64
}

func topK(lp []float64, k int) []scored {
	out := make([]scored, 0, k)
	for i, v := range lp {
		out = append(out, scored{i, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lp > out[j].lp })
	if len(out) > k {
		out = out[:k]
	}
	return out
}

func compareLlama(path string, logProb []float64, oursTop []scored) (*logitCompare, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var payload struct {
		TopLogprobs []struct {
			ID      int     `json:"id"`
			Logprob float64 `json:"logprob"`
		} `json:"top_logprobs"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		// also accept a bare array
		var arr []struct {
			ID      int     `json:"id"`
			Logprob float64 `json:"logprob"`
		}
		if err2 := json.Unmarshal(raw, &arr); err2 != nil {
			return nil, fmt.Errorf("parse llama logprobs: %v / %v", err, err2)
		}
		payload.TopLogprobs = arr
	}
	cmp := &logitCompare{}
	var sumΔ, maxΔ float64
	rankOurs := map[int]int{}
	for i, e := range oursTop {
		rankOurs[e.id] = i + 1
	}
	n := 0
	intersect := 0
	for _, e := range payload.TopLogprobs {
		if e.ID < 0 || e.ID >= len(logProb) {
			continue
		}
		ours := logProb[e.ID]
		d := math.Abs(ours - e.Logprob)
		sumΔ += d
		if d > maxΔ {
			maxΔ = d
		}
		n++
		if _, ok := rankOurs[e.ID]; ok {
			intersect++
		}
		cmp.LlamaTop = append(cmp.LlamaTop, map[string]any{"id": e.ID, "logprob": e.Logprob, "ours": ours})
	}
	for _, e := range oursTop {
		cmp.OursTop = append(cmp.OursTop, map[string]any{"id": e.id, "logprob": e.lp})
	}
	if len(payload.TopLogprobs) > 0 {
		cmp.LlamaTop1 = payload.TopLogprobs[0].ID
	}
	if len(oursTop) > 0 {
		cmp.OursTop1 = oursTop[0].id
	}
	cmp.Top1Match = cmp.LlamaTop1 == cmp.OursTop1
	cmp.N = n
	if n > 0 {
		cmp.MeanAbsΔ = sumΔ / float64(n)
	}
	cmp.MaxAbsΔ = maxΔ
	if len(payload.TopLogprobs) > 0 {
		cmp.SpearmanTopK = float64(intersect) / float64(len(payload.TopLogprobs))
	}
	_ = strconv.Itoa
	_ = strings.TrimSpace
	return cmp, nil
}

// dumpLayers is used when -dump-layers is set: print our per-layer hidden
// (after each block) and the embedding, one line per vector.
// Single-token: L0..Ln, NORM (llama FINAL tap). Multi-token: NORM@i per token.
func dumpLayers(path string, tokens []int, outFile string, ropeTheta float32) error {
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
	tensors := tensorMap{}
	for i := range g.Tensors {
		tensors[g.Tensors[i].Name] = &g.Tensors[i]
	}
	embT := tensors["token_embd.weight"]
	dim := int(embT.Dims[0])
	vocab := int(embT.Dims[1])
	for _, token := range tokens {
		if token < 0 || token >= vocab {
			return fmt.Errorf("token %d out of range %d", token, vocab)
		}
	}
	emb, err := readF32(f, g, embT)
	if err != nil {
		return err
	}
	qT := tensors["blk.0.attn_q.weight"]
	kT := tensors["blk.0.attn_k.weight"]
	qNorm := tensors["blk.0.attn_q_norm.weight"]
	headDim := int(qNorm.Dims[0])
	nHead := int(qT.Dims[1]) / headDim
	nKV := int(kT.Dims[1]) / headDim
	nLayers := 0
	for name := range tensors {
		if strings.HasPrefix(name, "blk.") && strings.HasSuffix(name, ".attn_norm.weight") {
			nLayers++
		}
	}
	var buf []byte
	writeLine := func(name string, v []float32) {
		buf = append(buf, name...)
		for _, x := range v {
			buf = append(buf, []byte(fmt.Sprintf(" %.6f", x))...)
		}
		buf = append(buf, '\n')
	}

	// Multi-token sequence: causal attention + RoPE, dump NORM@i per token.
	if len(tokens) > 1 {
		xs := make([][]float32, len(tokens))
		for t, tok := range tokens {
			xs[t] = make([]float32, dim)
			copy(xs[t], emb[tok*dim:(tok+1)*dim])
		}
		for layer := 0; layer < nLayers; layer++ {
			if err := forwardBlockSeq(f, g, tensors, layer, xs, dim, nHead, nKV, headDim, ropeTheta); err != nil {
				return err
			}
		}
		outNormT := tensors["output_norm.weight"]
		if outNormT == nil {
			return fmt.Errorf("missing output_norm.weight")
		}
		on, err := readF32(f, g, outNormT)
		if err != nil {
			return err
		}
		for t := range xs {
			writeLine(fmt.Sprintf("NORM@%d", t), rmsNorm(xs[t], on))
		}
		if outFile != "" {
			return os.WriteFile(outFile, buf, 0o600)
		}
		os.Stdout.Write(buf)
		return nil
	}

	token := tokens[0]
	h := make([]float32, dim)
	copy(h, emb[token*dim:(token+1)*dim])
	writeLine("L0", h) // embedding = llama layer-0 input
	for layer := 0; layer < nLayers; layer++ {
		h, err = forwardBlock(f, g, tensors, layer, h, dim, nHead, nKV, headDim)
		if err != nil {
			return err
		}
		writeLine(fmt.Sprintf("L%d", layer+1), h)
	}
	// post-block residual (L28) and post-output_norm (NORM) for llama FINAL.
	if outNormT := tensors["output_norm.weight"]; outNormT != nil {
		on, err := readF32(f, g, outNormT)
		if err != nil {
			return err
		}
		writeLine("NORM", rmsNorm(h, on))
	}
	if outFile != "" {
		return os.WriteFile(outFile, buf, 0o600)
	}
	os.Stdout.Write(buf)
	return nil
}

// runSeq runs a multi-token forward and prints per-token NORM hidden states
// as JSON (used by the embedding eval harness).
// seqCapture collects per-layer post-RoPE K/V token vectors during a
// multi-token reference forward so stage outputs can be compared against the
// S9 reference oracle. It is nil outside -seq-json runs.
type seqCapture struct {
	k [][][]float32 // [layer][token][nKV*headDim]
	v [][][]float32
}

var activeSeqCapture *seqCapture

// generateSeq runs greedy autoregressive decode from prompt token IDs by
// recomputing the full causal sequence each step with the S9 reference oracle.
// It is used to validate stateful ONNX stage decode/cache behavior.
func generateSeq(path string, prompt []int, steps int, ropeTheta float32, outPath string, kvJSONPath string) error {
	if steps <= 0 || len(prompt) == 0 {
		return fmt.Errorf("invalid generation request")
	}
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
	tensors := tensorMap{}
	for i := range g.Tensors {
		tensors[g.Tensors[i].Name] = &g.Tensors[i]
	}
	embT := tensors["token_embd.weight"]
	if embT == nil {
		return fmt.Errorf("missing token_embd.weight")
	}
	dim := int(embT.Dims[0])
	vocab := int(embT.Dims[1])
	qT := tensors["blk.0.attn_q.weight"]
	kT := tensors["blk.0.attn_k.weight"]
	qNorm := tensors["blk.0.attn_q_norm.weight"]
	if qT == nil || kT == nil || qNorm == nil {
		return fmt.Errorf("missing blk.0 attention tensors")
	}
	headDim := int(qNorm.Dims[0])
	nHead := int(qT.Dims[1]) / headDim
	nKV := int(kT.Dims[1]) / headDim
	nLayers := 0
	for name := range tensors {
		if strings.HasPrefix(name, "blk.") && strings.HasSuffix(name, ".attn_norm.weight") {
			nLayers++
		}
	}
	emb, err := readF32(f, g, embT)
	if err != nil {
		return err
	}
	outNormT := tensors["output_norm.weight"]
	if outNormT == nil {
		return fmt.Errorf("missing output_norm.weight")
	}
	outNorm, err := readF32(f, g, outNormT)
	if err != nil {
		return err
	}
	for _, tok := range prompt {
		if tok < 0 || tok >= vocab {
			return fmt.Errorf("token %d out of range %d", tok, vocab)
		}
	}
	type topJSON struct {
		ID      int     `json:"id"`
		Logit   float64 `json:"logit"`
		LogProb float64 `json:"logprob"`
	}
	type stepJSON struct {
		Step     int       `json:"step"`
		InputLen int       `json:"input_len"`
		Next     int       `json:"next"`
		Top      []topJSON `json:"top"`
	}
	seq := append([]int(nil), prompt...)
	stepsOut := make([]stepJSON, 0, steps)
	generated := make([]int, 0, steps)
	for step := 1; step <= steps; step++ {
		xs := make([][]float32, len(seq))
		for t, tok := range seq {
			xs[t] = make([]float32, dim)
			copy(xs[t], emb[tok*dim:(tok+1)*dim])
		}
		for layer := 0; layer < nLayers; layer++ {
			if err := forwardBlockSeq(f, g, tensors, layer, xs, dim, nHead, nKV, headDim, ropeTheta); err != nil {
				return fmt.Errorf("step %d blk.%d: %w", step, layer, err)
			}
		}
		norm := rmsNorm(xs[len(xs)-1], outNorm)
		logits := make([]float64, vocab)
		maxL := math.Inf(-1)
		for v := 0; v < vocab; v++ {
			var sum float64
			for d := 0; d < dim; d++ {
				sum += float64(norm[d]) * float64(emb[v*dim+d])
			}
			logits[v] = sum
			if sum > maxL {
				maxL = sum
			}
		}
		var sumExp float64
		for _, x := range logits {
			sumExp += math.Exp(x - maxL)
		}
		logProb := make([]float64, vocab)
		for i, x := range logits {
			logProb[i] = x - maxL - math.Log(sumExp)
		}
		top := topK(logProb, 15)
		tops := make([]topJSON, 0, len(top))
		for _, e := range top {
			tops = append(tops, topJSON{ID: e.id, Logit: logits[e.id], LogProb: e.lp})
		}
		next := top[0].id
		stepsOut = append(stepsOut, stepJSON{Step: step, InputLen: len(seq), Next: next, Top: tops})
		generated = append(generated, next)
		seq = append(seq, next)
	}
	if outPath != "" {
		raw, err := json.MarshalIndent(struct {
			Model     string     `json:"model"`
			Prompt    []int      `json:"prompt"`
			Generated []int      `json:"generated"`
			Tokens    []int      `json:"tokens"`
			Steps     []stepJSON `json:"steps"`
		}{Model: path, Prompt: prompt, Generated: generated, Tokens: seq, Steps: stepsOut}, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(outPath, raw, 0o600); err != nil {
			return err
		}
	}
	_ = kvJSONPath
	return nil
}

func runSeq(path string, tokens []int, llamaPath string, ropeTheta float32, seqJSONPath string) error {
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
	tensors := tensorMap{}
	for i := range g.Tensors {
		tensors[g.Tensors[i].Name] = &g.Tensors[i]
	}
	embT := tensors["token_embd.weight"]
	if embT == nil {
		return fmt.Errorf("missing token_embd.weight")
	}
	dim := int(embT.Dims[0])
	vocab := int(embT.Dims[1])
	for _, token := range tokens {
		if token < 0 || token >= vocab {
			return fmt.Errorf("token %d out of range %d", token, vocab)
		}
	}
	qT := tensors["blk.0.attn_q.weight"]
	kT := tensors["blk.0.attn_k.weight"]
	qNorm := tensors["blk.0.attn_q_norm.weight"]
	if qT == nil || kT == nil || qNorm == nil {
		return fmt.Errorf("missing blk.0 attention tensors")
	}
	headDim := int(qNorm.Dims[0])
	nHead := int(qT.Dims[1]) / headDim
	nKV := int(kT.Dims[1]) / headDim
	nLayers := 0
	for name := range tensors {
		if strings.HasPrefix(name, "blk.") && strings.HasSuffix(name, ".attn_norm.weight") {
			nLayers++
		}
	}
	emb, err := readF32(f, g, embT)
	if err != nil {
		return err
	}
	outNormT := tensors["output_norm.weight"]
	if outNormT == nil {
		return fmt.Errorf("missing output_norm.weight")
	}
	outNorm, err := readF32(f, g, outNormT)
	if err != nil {
		return err
	}
	xs := make([][]float32, len(tokens))
	for t, tok := range tokens {
		xs[t] = make([]float32, dim)
		copy(xs[t], emb[tok*dim:(tok+1)*dim])
	}
	if seqJSONPath != "" {
		activeSeqCapture = &seqCapture{
			k: make([][][]float32, nLayers),
			v: make([][][]float32, nLayers),
		}
		defer func() { activeSeqCapture = nil }()
	}
	for layer := 0; layer < nLayers; layer++ {
		if err := forwardBlockSeq(f, g, tensors, layer, xs, dim, nHead, nKV, headDim, ropeTheta); err != nil {
			return fmt.Errorf("blk.%d: %w", layer, err)
		}
	}
	norms := make([][]float32, len(xs))
	for t := range xs {
		norms[t] = rmsNorm(xs[t], outNorm)
	}
	if seqJSONPath != "" {
		type kvJSON struct {
			K [][][]float32 `json:"k"` // [kv_head][seq][head_dim]
			V [][][]float32 `json:"v"`
		}
		type topJSON struct {
			ID      int     `json:"id"`
			Logit   float64 `json:"logit"`
			LogProb float64 `json:"logprob"`
		}
		kv := make(map[string]kvJSON, nLayers)
		for layer := 0; layer < nLayers; layer++ {
			var kk, vv [][][]float32
			kk = make([][][]float32, nKV)
			vv = make([][][]float32, nKV)
			for kvh := 0; kvh < nKV; kvh++ {
				kk[kvh] = make([][]float32, len(tokens))
				vv[kvh] = make([][]float32, len(tokens))
				for t := 0; t < len(tokens); t++ {
					kk[kvh][t] = append([]float32(nil), activeSeqCapture.k[layer][t][kvh*headDim:(kvh+1)*headDim]...)
					vv[kvh][t] = append([]float32(nil), activeSeqCapture.v[layer][t][kvh*headDim:(kvh+1)*headDim]...)
				}
			}
			kv[fmt.Sprintf("%d", layer)] = kvJSON{K: kk, V: vv}
		}
		lastNorm := norms[len(norms)-1]
		logits := make([]float64, vocab)
		maxL := math.Inf(-1)
		for v := 0; v < vocab; v++ {
			var s float64
			for d := 0; d < dim; d++ {
				s += float64(lastNorm[d]) * float64(emb[v*dim+d])
			}
			logits[v] = s
			if s > maxL {
				maxL = s
			}
		}
		var sumExp float64
		for _, x := range logits {
			sumExp += math.Exp(x - maxL)
		}
		logProb := make([]float64, vocab)
		for i, x := range logits {
			logProb[i] = x - maxL - math.Log(sumExp)
		}
		top := topK(logProb, 15)
		tops := make([]topJSON, 0, len(top))
		for _, e := range top {
			tops = append(tops, topJSON{ID: e.id, Logit: logits[e.id], LogProb: e.lp})
		}
		raw, err := json.MarshalIndent(struct {
			Model  string            `json:"model"`
			Tokens []int             `json:"tokens"`
			Norm   [][]float32       `json:"norm"`
			Last   [][]float32       `json:"last"`
			KV     map[string]kvJSON `json:"kv"`
			Top    []topJSON         `json:"top"`
		}{Model: path, Tokens: tokens, Norm: norms, Last: xs, KV: kv, Top: tops}, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(seqJSONPath, raw, 0o600); err != nil {
			return err
		}
		return nil
	}
	rep := struct {
		Model  string      `json:"model"`
		Arch   string      `json:"arch"`
		Layers int         `json:"layers"`
		Dim    int         `json:"dim"`
		Tokens []int       `json:"tokens"`
		NORM   [][]float32 `json:"norm"`
		Note   string      `json:"note"`
	}{
		Model:  path,
		Arch:   g.Architecture,
		Layers: nLayers,
		Dim:    dim,
		Tokens: tokens,
		NORM:   norms,
		Note:   fmt.Sprintf("multi-token causal forward (RoPE theta=%g), %d layers", ropeTheta, nLayers),
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	_ = llamaPath
	return nil
}

// ropeNeoX applies NeoX-style RoPE to one head slice in place.
// Pair i with i+n/2; angle = pos * theta^(-2i/n).
func ropeNeoX(x []float32, pos int, theta float32) {
	n := len(x)
	if n < 2 {
		return
	}
	half := n / 2
	for i := 0; i < half; i++ {
		invFreq := 1 / float32(math.Pow(float64(theta), float64(2*i)/float64(n)))
		angle := float64(pos) * float64(invFreq)
		c := float32(math.Cos(angle))
		s := float32(math.Sin(angle))
		x0, x1 := x[i], x[i+half]
		x[i] = x0*c - x1*s
		x[i+half] = x1*c + x0*s
	}
}

// forwardBlockSeq is the multi-token analogue of forwardBlock: causal
// attention over positions 0..t with NeoX RoPE at each token's position.
func forwardBlockSeq(f *os.File, g *gguf.File, ts tensorMap, layer int, xs [][]float32, dim, nHead, nKV, headDim int, ropeTheta float32) error {
	nTok := len(xs)
	if nTok == 0 {
		return nil
	}
	get := func(name string) ([]float32, error) {
		t := ts[name]
		if t == nil {
			return nil, fmt.Errorf("missing tensor %s", name)
		}
		return readF32(f, g, t)
	}
	getQ8 := func(name string) []byte {
		t := ts[name]
		if t == nil || t.Type != 8 {
			return nil
		}
		raw, err := readQ8Raw(f, g, t)
		if err != nil {
			return nil
		}
		return raw
	}
	mv := func(x, w []float32, raw []byte, nIn, nOut int) []float32 {
		if raw != nil {
			return matVecQ8Int(x, raw, nIn, nOut)
		}
		return matVec(x, w, nIn, nOut)
	}
	attnNorm, err := get(fmt.Sprintf("blk.%d.attn_norm.weight", layer))
	if err != nil {
		return err
	}
	wq, err := get(fmt.Sprintf("blk.%d.attn_q.weight", layer))
	if err != nil {
		return err
	}
	wk, err := get(fmt.Sprintf("blk.%d.attn_k.weight", layer))
	if err != nil {
		return err
	}
	wv, err := get(fmt.Sprintf("blk.%d.attn_v.weight", layer))
	if err != nil {
		return err
	}
	wo, err := get(fmt.Sprintf("blk.%d.attn_output.weight", layer))
	if err != nil {
		return err
	}
	qNorm, err := get(fmt.Sprintf("blk.%d.attn_q_norm.weight", layer))
	if err != nil {
		return err
	}
	kNorm, err := get(fmt.Sprintf("blk.%d.attn_k_norm.weight", layer))
	if err != nil {
		return err
	}
	q8wq := getQ8(fmt.Sprintf("blk.%d.attn_q.weight", layer))
	q8wk := getQ8(fmt.Sprintf("blk.%d.attn_k.weight", layer))
	q8wv := getQ8(fmt.Sprintf("blk.%d.attn_v.weight", layer))
	q8wo := getQ8(fmt.Sprintf("blk.%d.attn_output.weight", layer))

	qs := make([][]float32, nTok)
	ks := make([][]float32, nTok)
	vs := make([][]float32, nTok)
	for t := 0; t < nTok; t++ {
		n := rmsNorm(xs[t], attnNorm)
		qs[t] = mv(n, wq, q8wq, dim, nHead*headDim)
		ks[t] = mv(n, wk, q8wk, dim, nKV*headDim)
		vs[t] = mv(n, wv, q8wv, dim, nKV*headDim)
		for h := 0; h < nHead; h++ {
			off := h * headDim
			copy(qs[t][off:off+headDim], rmsNorm(qs[t][off:off+headDim], qNorm))
			ropeNeoX(qs[t][off:off+headDim], t, ropeTheta)
		}
		for h := 0; h < nKV; h++ {
			off := h * headDim
			copy(ks[t][off:off+headDim], rmsNorm(ks[t][off:off+headDim], kNorm))
			ropeNeoX(ks[t][off:off+headDim], t, ropeTheta)
		}
	}

	if activeSeqCapture != nil {
		ck := make([][]float32, nTok)
		cv := make([][]float32, nTok)
		for t := range ks {
			ck[t] = append([]float32(nil), ks[t]...)
			cv[t] = append([]float32(nil), vs[t]...)
		}
		activeSeqCapture.k[layer] = ck
		activeSeqCapture.v[layer] = cv
	}

	scale := float32(1.0 / math.Sqrt(float64(headDim)))
	ctx := make([]float32, nHead*headDim)
	for t := 0; t < nTok; t++ {
		for h := 0; h < nHead; h++ {
			kvh := h * nKV / nHead
			scores := make([]float64, t+1)
			maxS := math.Inf(-1)
			for j := 0; j <= t; j++ {
				var s float64
				qoff := h * headDim
				koff := kvh * headDim
				for d := 0; d < headDim; d++ {
					s += float64(qs[t][qoff+d]) * float64(ks[j][koff+d])
				}
				s *= float64(scale)
				scores[j] = s
				if s > maxS {
					maxS = s
				}
			}
			var sum float64
			for j := range scores {
				scores[j] = math.Exp(scores[j] - maxS)
				sum += scores[j]
			}
			for d := 0; d < headDim; d++ {
				ctx[h*headDim+d] = 0
			}
			for j := 0; j <= t; j++ {
				w := float32(scores[j] / sum)
				voff := kvh * headDim
				for d := 0; d < headDim; d++ {
					ctx[h*headDim+d] += w * vs[j][voff+d]
				}
			}
		}
		attnOut := mv(ctx, wo, q8wo, nHead*headDim, dim)
		for i := range xs[t] {
			xs[t][i] += attnOut[i]
		}
	}

	ffnNorm, err := get(fmt.Sprintf("blk.%d.ffn_norm.weight", layer))
	if err != nil {
		return err
	}
	wg, err := get(fmt.Sprintf("blk.%d.ffn_gate.weight", layer))
	if err != nil {
		return err
	}
	wu, err := get(fmt.Sprintf("blk.%d.ffn_up.weight", layer))
	if err != nil {
		return err
	}
	wd, err := get(fmt.Sprintf("blk.%d.ffn_down.weight", layer))
	if err != nil {
		return err
	}
	q8wg := getQ8(fmt.Sprintf("blk.%d.ffn_gate.weight", layer))
	q8wu := getQ8(fmt.Sprintf("blk.%d.ffn_up.weight", layer))
	q8wd := getQ8(fmt.Sprintf("blk.%d.ffn_down.weight", layer))
	hidden := 0
	if t := ts[fmt.Sprintf("blk.%d.ffn_gate.weight", layer)]; t != nil {
		hidden = int(t.Dims[1])
	}
	for t := 0; t < nTok; t++ {
		n2 := rmsNorm(xs[t], ffnNorm)
		gate := mv(n2, wg, q8wg, dim, hidden)
		up := mv(n2, wu, q8wu, dim, hidden)
		for i := range gate {
			gate[i] = silu(gate[i]) * up[i]
		}
		down := mv(gate, wd, q8wd, hidden, dim)
		for i := range xs[t] {
			xs[t][i] += down[i]
		}
	}
	return nil
}
