// Command qm-eval runs the qm-eval-0 quality suite; see daemon/docs/qm-eval.md.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/evalsuite"
)

const usage = `usage:
  qm-eval run -model NAME -url URL -out report.json [-mmlu FILE] [-gsm8k FILE] [-ifeval FILE]
              [-perplexity-bin llama-perplexity -gguf FILE -text FILE]
  qm-eval compare -ref reference.json -model model.json
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "qm-eval:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "run":
			return runSuite(ctx, args[1:], stderr)
		case "compare":
			return compare(args[1:], stdout, stderr)
		}
	}
	return errors.New(usage)
}

func runSuite(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("qm-eval run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	model := fs.String("model", "", "label for the model and quantisation (required)")
	url := fs.String("url", "", "base URL of a model server with /v1/chat/completions, such as llama-server")
	out := fs.String("out", "", "report file to write (required)")
	maxTokens := fs.Int("max-tokens", 2048, "reply limit, the same for the model and its reference")
	files := map[string]*string{}
	limits := map[string]*int{}
	for task, def := range map[string]int{evalsuite.MMLU: 500, evalsuite.GSM8K: 200, evalsuite.IFEval: 0} {
		files[task] = fs.String(task, "", task+" data file (JSON Lines)")
		limits[task] = fs.Int(task+"-limit", def, task+" items to run (0: all)")
	}
	bin := fs.String("perplexity-bin", "", "llama.cpp llama-perplexity program")
	gguf := fs.String("gguf", "", "model file for perplexity")
	text := fs.String("text", "", "fixed text file for perplexity")
	ctxSize := fs.Int("perplexity-context", 512, "perplexity context size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *model == "" || *out == "" {
		return errors.New("-model and -out are required")
	}

	rep := evalsuite.Report{Suite: evalsuite.Name, Model: *model, MaxTokens: *maxTokens,
		Limits: map[string]int{}, Tasks: map[string]evalsuite.Result{}}
	data := map[string]evalsuite.Data{}
	for _, task := range evalsuite.Tasks { // read every file before any model work
		if *files[task] == "" {
			continue
		}
		d, err := evalsuite.Load(task, *files[task], *limits[task])
		if err != nil {
			return err
		}
		data[task], rep.Limits[task] = d, *limits[task]
	}
	perp := *bin != "" || *gguf != "" || *text != ""
	if perp && (*bin == "" || *gguf == "" || *text == "") {
		return errors.New("perplexity needs -perplexity-bin, -gguf and -text")
	}
	if len(data) == 0 && !perp {
		return errors.New("nothing to run")
	}
	if len(data) > 0 && *url == "" {
		return errors.New("-url is required")
	}

	ask := chat(strings.TrimSuffix(*url, "/"), *maxTokens)
	for _, task := range evalsuite.Tasks {
		d, ok := data[task]
		if !ok {
			continue
		}
		res, err := evalsuite.Run(ctx, d, ask, func(done, total int) {
			if done%25 == 0 || done == total {
				fmt.Fprintf(stderr, "%s %d/%d\n", task, done, total)
			}
		})
		if err != nil {
			return fmt.Errorf("%s: %w", task, err)
		}
		rep.Tasks[task] = res
		// Keep finished tasks: a run can take hours.
		rep.SetScore()
		if err := save(*out, rep); err != nil {
			return err
		}
	}
	if perp {
		p, err := perplexity(ctx, *bin, *gguf, *text, *ctxSize)
		if err != nil {
			return err
		}
		rep.Perplexity = &p
	}
	rep.SetScore()
	return save(*out, rep)
}

func save(path string, rep evalsuite.Report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// chat asks greedily, so that a rerun gives the same replies.
func chat(base string, maxTokens int) evalsuite.Ask {
	client := &http.Client{Timeout: 15 * time.Minute}
	return func(ctx context.Context, prompt string) (string, error) {
		body, err := json.Marshal(map[string]any{
			"messages":    []map[string]string{{"role": "user", "content": prompt}},
			"temperature": 0, "seed": 1, "max_tokens": maxTokens,
		})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("model server answered %s", resp.Status)
		}
		var out struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
			return "", err
		}
		if len(out.Choices) == 0 {
			return "", errors.New("model server sent no reply")
		}
		return out.Choices[0].Message.Content, nil
	}
}

// llama-perplexity prints a running value as "[chunk]value,"; the last one
// covers the whole text.
var perplexityRE = regexp.MustCompile(`\[\d+\](\d+\.\d+),`)

func perplexity(ctx context.Context, bin, gguf, text string, ctxSize int) (evalsuite.Perplexity, error) {
	raw, err := os.ReadFile(text)
	if err != nil {
		return evalsuite.Perplexity{}, err
	}
	cmd := exec.CommandContext(ctx, bin, "-m", gguf, "-f", text, "-c", strconv.Itoa(ctxSize))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return evalsuite.Perplexity{}, fmt.Errorf("llama-perplexity: %w", err)
	}
	m := perplexityRE.FindAllSubmatch(out.Bytes(), -1)
	if len(m) == 0 {
		return evalsuite.Perplexity{}, errors.New("llama-perplexity printed no value (is the text long enough?)")
	}
	v, err := strconv.ParseFloat(string(m[len(m)-1][1]), 64)
	if err != nil {
		return evalsuite.Perplexity{}, err
	}
	sum := sha256.Sum256(raw)
	return evalsuite.Perplexity{TextSHA256: hex.EncodeToString(sum[:]), Context: ctxSize, Value: v}, nil
}

func compare(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("qm-eval compare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	refPath := fs.String("ref", "", "full-precision reference report")
	modelPath := fs.String("model", "", "quantised model report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var reps [2]evalsuite.Report
	for i, p := range []string{*modelPath, *refPath} {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &reps[i]); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	c, err := evalsuite.Compare(reps[0], reps[1])
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "for qm-tile: -quality-suite %s -quality-score %.4f -quality-ref-score %.4f\n", c.Suite, c.Score, c.RefScore)
	if c.Verdict == "fail" {
		return errors.New("quality is below the hard limit")
	}
	return nil
}
