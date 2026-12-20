package sharedrequester

import (
	"encoding/binary"
	"math"
	"math/rand"
	"sort"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// pipelineSampler deterministically decodes sink token tensors or samples one
// token from float logits (f16/bf16/f32). Sampling stays requester-side and
// never persists logits or token values.
type pipelineSampler struct {
	cfg Sampling
	rng *rand.Rand
}

func validSampling(s Sampling) bool {
	return s.TemperatureMilli <= 10000 && s.TopPMilli <= 1000 && s.TopK <= 10000
}

func newPipelineSampler(s Sampling) (*pipelineSampler, error) {
	if !validSampling(s) {
		return nil, ErrInvalidRequest
	}
	seed := int64(s.Seed)
	if seed == 0 {
		seed = 1
	}
	return &pipelineSampler{cfg: s, rng: rand.New(rand.NewSource(seed))}, nil
}

func (p *pipelineSampler) decode(actual sharedproto.TensorSpec, data []byte, want pipeline.TensorSpec) ([]uint64, error) {
	if err := validateStageOutput(actual, data, want); err != nil {
		return nil, err
	}
	switch actual.DType {
	case "f16", "bf16", "f32":
		return p.sampleLogits(actual, data)
	default:
		return decodeTokenOutput(actual, data, want)
	}
}

func float16ToFloat32(bits uint16) float32 {
	sign := uint32(bits>>15) << 31
	exp := int32((bits >> 10) & 0x1f)
	mant := uint32(bits) & 0x3ff
	switch exp {
	case 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		for mant&0x400 == 0 {
			mant <<= 1
			exp--
		}
		exp++
		mant &= ^uint32(0x400)
	case 0x1f:
		return math.Float32frombits(sign | 0x7f800000 | mant<<13)
	}
	exp = exp + (127 - 15)
	return math.Float32frombits(sign | uint32(exp)<<23 | mant<<13)
}

func logitsAt(data []byte, offset int, dtype string) (float64, bool) {
	switch dtype {
	case "f32":
		if offset < 0 || offset+4 > len(data) {
			return 0, false
		}
		v := math.Float32frombits(binary.LittleEndian.Uint32(data[offset:]))
		return float64(v), !math.IsNaN(float64(v))
	case "f16":
		if offset < 0 || offset+2 > len(data) {
			return 0, false
		}
		v := float16ToFloat32(binary.LittleEndian.Uint16(data[offset:]))
		return float64(v), !math.IsNaN(float64(v))
	case "bf16":
		if offset < 0 || offset+2 > len(data) {
			return 0, false
		}
		v := math.Float32frombits(uint32(binary.LittleEndian.Uint16(data[offset:])) << 16)
		return float64(v), !math.IsNaN(float64(v))
	default:
		return 0, false
	}
}

func (p *pipelineSampler) sampleLogits(actual sharedproto.TensorSpec, data []byte) ([]uint64, error) {
	if len(actual.Shape) == 0 {
		return nil, ErrUnsupportedOutput
	}
	vocab := actual.Shape[len(actual.Shape)-1]
	if vocab == 0 || vocab > math.MaxUint32 {
		return nil, ErrUnsupportedOutput
	}
	positions := uint64(1)
	for _, d := range actual.Shape[:len(actual.Shape)-1] {
		if d == 0 || positions > (uint64(1)<<32)/d {
			return nil, ErrUnsupportedOutput
		}
		positions *= d
	}
	esize, ok := pipelineDTypeSize(actual.DType)
	if !ok || esize == 0 || positions == 0 || positions > (uint64(1)<<40)/vocab {
		return nil, ErrUnsupportedOutput
	}
	if positions*vocab*uint64(esize) != uint64(len(data)) {
		return nil, ErrUnsupportedOutput
	}
	base := int((positions - 1) * vocab * uint64(esize))
	type candidate struct {
		token uint64
		logit float64
	}
	cands := make([]candidate, 0, vocab)
	posInf := false
	posInfToken := uint64(0)
	for i := uint64(0); i < vocab; i++ {
		v, ok := logitsAt(data, base+int(i)*int(esize), actual.DType)
		if !ok {
			return nil, ErrUnsupportedOutput
		}
		if math.IsInf(v, 1) {
			if !posInf || i < posInfToken {
				posInfToken = i
			}
			posInf = true
			continue
		}
		if math.IsInf(v, -1) {
			continue
		}
		cands = append(cands, candidate{token: i, logit: v})
	}
	if posInf {
		return []uint64{posInfToken}, nil
	}
	if len(cands) == 0 {
		return nil, ErrUnsupportedOutput
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].logit != cands[j].logit {
			return cands[i].logit > cands[j].logit
		}
		return cands[i].token < cands[j].token
	})
	if p.cfg.TopK > 0 && uint64(len(cands)) > p.cfg.TopK {
		cands = cands[:p.cfg.TopK]
	}
	if p.cfg.TemperatureMilli == 0 || len(cands) == 1 {
		return []uint64{cands[0].token}, nil
	}
	temp := float64(p.cfg.TemperatureMilli) / 1000.0
	// Top-p nucleus filtering over the temperature-scaled distribution.
	if p.cfg.TopPMilli > 0 && p.cfg.TopPMilli < 1000 {
		maxLogit := cands[0].logit
		weights := make([]float64, len(cands))
		var sum float64
		for i := range cands {
			w := math.Exp((cands[i].logit - maxLogit) / temp)
			if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
				return nil, ErrUnsupportedOutput
			}
			weights[i] = w
			sum += w
		}
		if sum <= 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
			return nil, ErrUnsupportedOutput
		}
		threshold := float64(p.cfg.TopPMilli) / 1000.0
		var cumulative float64
		keep := 1
		for i, w := range weights {
			cumulative += w / sum
			keep = i + 1
			if cumulative >= threshold {
				break
			}
		}
		if keep < 1 {
			keep = 1
		}
		cands = cands[:keep]
	}
	maxLogit := cands[0].logit
	probs := make([]float64, len(cands))
	var total float64
	for i := range cands {
		w := math.Exp((cands[i].logit - maxLogit) / temp)
		if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
			return nil, ErrUnsupportedOutput
		}
		probs[i] = w
		total += w
	}
	if total <= 0 || math.IsNaN(total) || math.IsInf(total, 0) {
		return nil, ErrUnsupportedOutput
	}
	r := p.rng.Float64() * total
	var cumulative float64
	for i := range cands {
		cumulative += probs[i]
		if r < cumulative {
			return []uint64{cands[i].token}, nil
		}
	}
	return []uint64{cands[len(cands)-1].token}, nil
}

func stageHasFloatOutput(outputs []sharedproto.StageTensor) bool {
	for i := range outputs {
		switch outputs[i].Tensor.DType {
		case "f16", "bf16", "f32":
			return true
		}
	}
	return false
}
