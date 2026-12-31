package evalsuite

import (
	"errors"
	"fmt"
)

// The quality gate, in points of score below the reference (05 Phase 1).
const (
	TargetDrop = 0.03
	MaxDrop    = 0.10
)

// Report is one model's run.
type Report struct {
	Suite      string            `json:"suite"`
	Model      string            `json:"model"`
	Limits     map[string]int    `json:"limits"`
	MaxTokens  int               `json:"max_tokens"`
	Tasks      map[string]Result `json:"tasks"`
	Perplexity *Perplexity       `json:"perplexity,omitempty"`
	// Score is the mean accuracy of Tasks, set only when all of them ran.
	Score *float64 `json:"score,omitempty"`
}

// Perplexity is llama-perplexity's figure for one text file.
type Perplexity struct {
	TextSHA256 string  `json:"text_sha256"`
	Context    int     `json:"context"`
	Value      float64 `json:"value"`
}

// SetScore fills Score when every task has a result.
func (r *Report) SetScore() {
	sum := 0.0
	for _, t := range Tasks {
		res, ok := r.Tasks[t]
		if !ok {
			r.Score = nil
			return
		}
		sum += res.Accuracy
	}
	s := sum / float64(len(Tasks))
	r.Score = &s
}

// Comparison is a quantised model against its reference.
type Comparison struct {
	Suite    string  `json:"suite"`
	Score    float64 `json:"score"`
	RefScore float64 `json:"ref_score"`
	Drop     float64 `json:"drop"`
	// PerplexityRatio is model over reference, when both reports have it.
	PerplexityRatio float64 `json:"perplexity_ratio,omitempty"`
	Verdict         string  `json:"verdict"`
}

// Compare refuses reports that were not measured the same way.
func Compare(model, ref Report) (Comparison, error) {
	if model.Suite != Name || ref.Suite != Name {
		return Comparison{}, fmt.Errorf("both reports must be %s", Name)
	}
	if model.Score == nil || ref.Score == nil {
		return Comparison{}, errors.New("both reports need all of mmlu, gsm8k and ifeval")
	}
	if model.MaxTokens != ref.MaxTokens {
		return Comparison{}, errors.New("reports used different -max-tokens")
	}
	for _, t := range Tasks {
		a, b := model.Tasks[t], ref.Tasks[t]
		if a.SHA256 != b.SHA256 || a.N != b.N || model.Limits[t] != ref.Limits[t] {
			return Comparison{}, fmt.Errorf("%s: reports used different data or limits", t)
		}
	}
	c := Comparison{Suite: Name, Score: *model.Score, RefScore: *ref.Score, Drop: *ref.Score - *model.Score}
	if a, b := model.Perplexity, ref.Perplexity; a != nil && b != nil {
		if a.TextSHA256 != b.TextSHA256 || a.Context != b.Context {
			return Comparison{}, errors.New("perplexity was measured on different text or context")
		}
		c.PerplexityRatio = a.Value / b.Value
	}
	switch {
	case c.Drop <= TargetDrop+1e-9:
		c.Verdict = "pass"
	case c.Drop <= MaxDrop+1e-9:
		c.Verdict = "over target"
	default:
		c.Verdict = "fail"
	}
	return c, nil
}
