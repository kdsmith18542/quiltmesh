package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRunThenCompare(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]any{"content": "Answer: A #### 4"}}}})
	}))
	defer srv.Close()
	args := []string{"run", "-model", "fake", "-url", srv.URL,
		"-mmlu", write("m", `{"question":"q","choices":["a","b","c","d"],"answer":0}`, 0o600),
		"-gsm8k", write("g", `{"question":"q","answer":"#### 4"}`, 0o600),
		"-ifeval", write("i", `{"prompt":"p","instruction_id_list":["punctuation:no_comma"],"kwargs":[{}]}`, 0o600),
	}
	if runtime.GOOS != "windows" { // the stand-in program is a shell script
		args = append(args, "-perplexity-bin", write("p", "#!/bin/sh\necho '[1]9.5000,[2]7.2500,'\n", 0o700),
			"-gguf", "unused", "-text", write("t", "text", 0o600))
	}
	out := filepath.Join(dir, "report.json")
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), append(args, "-out", out), &stdout, &stderr); err != nil {
		t.Fatal(err, stderr.String())
	}
	b, _ := os.ReadFile(out)
	if !strings.Contains(string(b), `"score": 1`) || runtime.GOOS != "windows" && !strings.Contains(string(b), `"value": 7.25`) {
		t.Fatalf("report: %s", b)
	}
	if err := run(context.Background(), []string{"compare", "-ref", out, "-model", out}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), `"verdict": "pass"`) {
		t.Fatalf("compare: %s", stdout.String())
	}
}
