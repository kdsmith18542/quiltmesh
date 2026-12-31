// Package evalsuite runs qm-eval-0 (SPEC §12) against an OpenAI-compatible
// model server: an MMLU subset, GSM8K and IFEval. The suite compares a
// quantised model with its full-precision reference, so both must be run on the
// same data files with the same settings.
package evalsuite

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	Name = "qm-eval-0"

	MMLU   = "mmlu"
	GSM8K  = "gsm8k"
	IFEval = "ifeval"
)

// Tasks are the tasks whose accuracy makes up the score.
var Tasks = []string{MMLU, GSM8K, IFEval}

// Ask returns a model's reply to one user message.
type Ask func(ctx context.Context, prompt string) (string, error)

// Item is one question. Right reports whether a reply answers it.
type Item struct {
	Prompt string
	Right  func(reply string) bool
}

// Data is one task's selected items and where they came from.
type Data struct {
	SHA256  string
	Items   []Item
	Skipped int // prompts with a check that is not implemented
}

// Result is one task's outcome.
type Result struct {
	SHA256   string  `json:"sha256"`
	N        int     `json:"n"`
	Correct  int     `json:"correct"`
	Skipped  int     `json:"skipped"`
	Accuracy float64 `json:"accuracy"`
}

// Load reads a JSON Lines file and keeps at most limit items (0: all). The
// choice depends only on each line's hash, so it is the same on every machine
// and does not follow the file's order.
func Load(task, path string, limit int) (Data, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Data{}, err
	}
	sum := sha256.Sum256(raw)
	d := Data{SHA256: hex.EncodeToString(sum[:])}
	type line struct {
		key  [32]byte
		item Item
	}
	var lines []line
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 4<<20)
	for n := 1; sc.Scan(); n++ {
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 {
			continue
		}
		item, err := parse(task, b)
		if errors.Is(err, errUnsupported) {
			d.Skipped++
			continue
		}
		if err != nil {
			return Data{}, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		lines = append(lines, line{sha256.Sum256(b), item})
	}
	if err := sc.Err(); err != nil {
		return Data{}, err
	}
	slices.SortStableFunc(lines, func(a, b line) int { return bytes.Compare(a.key[:], b.key[:]) })
	if limit > 0 && len(lines) > limit {
		lines = lines[:limit]
	}
	for _, l := range lines {
		d.Items = append(d.Items, l.item)
	}
	if len(d.Items) == 0 {
		return Data{}, fmt.Errorf("%s: no usable items", path)
	}
	return d, nil
}

var errUnsupported = errors.New("unsupported instruction")

func parse(task string, b []byte) (Item, error) {
	switch task {
	case MMLU:
		return parseMMLU(b)
	case GSM8K:
		return parseGSM8K(b)
	case IFEval:
		return parseIFEval(b)
	}
	return Item{}, fmt.Errorf("unknown task %q", task)
}

var letterRE = regexp.MustCompile(`(?:(?i:answer)\s*(?:is)?\s*:?\s*\**\(?|^\s*\**\(?)([A-D])\b`)

// MMLU's answer is the last letter given as an answer.
func parseMMLU(b []byte) (Item, error) {
	var q struct {
		Question string   `json:"question"`
		Choices  []string `json:"choices"`
		Answer   *int     `json:"answer"`
	}
	if err := json.Unmarshal(b, &q); err != nil {
		return Item{}, err
	}
	if q.Question == "" || len(q.Choices) != 4 || q.Answer == nil || *q.Answer < 0 || *q.Answer > 3 {
		return Item{}, errors.New("want question, four choices and answer 0-3")
	}
	var p strings.Builder
	p.WriteString(q.Question + "\n\n")
	for i, c := range q.Choices {
		fmt.Fprintf(&p, "%c. %s\n", 'A'+i, c)
	}
	p.WriteString("\nReply with the letter of the correct choice, as \"Answer: X\".")
	want := string(rune('A' + *q.Answer))
	return Item{p.String(), func(reply string) bool {
		m := letterRE.FindAllStringSubmatch(reply, -1)
		return len(m) > 0 && m[len(m)-1][1] == want
	}}, nil
}

var numberRE = regexp.MustCompile(`-?\d[\d,]*(?:\.\d+)?`)

func lastNumber(s string) string {
	if i := strings.LastIndex(s, "####"); i >= 0 {
		s = s[i+4:]
		if m := numberRE.FindString(s); m != "" {
			return normalNumber(m)
		}
	}
	m := numberRE.FindAllString(s, -1)
	if len(m) == 0 {
		return ""
	}
	return normalNumber(m[len(m)-1])
}

func normalNumber(s string) string {
	s = strings.TrimSuffix(strings.ReplaceAll(s, ",", ""), ",")
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

func parseGSM8K(b []byte) (Item, error) {
	var q struct {
		Question string `json:"question"`
		Answer   string `json:"answer"`
	}
	if err := json.Unmarshal(b, &q); err != nil {
		return Item{}, err
	}
	_, final, ok := strings.Cut(q.Answer, "####")
	want := lastNumber(final)
	if q.Question == "" || !ok || want == "" {
		return Item{}, errors.New("want question and an answer ending in \"#### number\"")
	}
	prompt := q.Question + "\n\nThink step by step. End your reply with \"#### \" followed by the number."
	return Item{prompt, func(reply string) bool { return lastNumber(reply) == want }}, nil
}

func parseIFEval(b []byte) (Item, error) {
	var q struct {
		Prompt string   `json:"prompt"`
		IDs    []string `json:"instruction_id_list"`
		Args   []ifArgs `json:"kwargs"`
	}
	if err := json.Unmarshal(b, &q); err != nil {
		return Item{}, err
	}
	if q.Prompt == "" || len(q.IDs) == 0 || len(q.IDs) != len(q.Args) {
		return Item{}, errors.New("want prompt, instruction_id_list and kwargs of equal length")
	}
	for _, id := range q.IDs {
		if ifChecks[id] == nil {
			return Item{}, errUnsupported
		}
	}
	return Item{q.Prompt, func(reply string) bool {
		if strings.TrimSpace(reply) == "" {
			return false
		}
		for i, id := range q.IDs {
			if !ifChecks[id](q.Args[i], reply) {
				return false
			}
		}
		return true
	}}, nil
}

// Run asks every item. A server error stops the run, so that a failing server
// is never scored as a bad model.
func Run(ctx context.Context, d Data, ask Ask, progress func(done, total int)) (Result, error) {
	r := Result{SHA256: d.SHA256, N: len(d.Items), Skipped: d.Skipped}
	for i, it := range d.Items {
		reply, err := ask(ctx, it.Prompt)
		if err != nil {
			return r, fmt.Errorf("item %d: %w", i+1, err)
		}
		if it.Right(reply) {
			r.Correct++
		}
		if progress != nil {
			progress(i+1, r.N)
		}
	}
	if r.N > 0 {
		r.Accuracy = float64(r.Correct) / float64(r.N)
	}
	return r, nil
}
