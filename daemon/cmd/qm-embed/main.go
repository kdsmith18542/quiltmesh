// qm-embed is the Local embeddings CLI (SPEC §10.4). It talks to the
// running qm-daemon loopback API and never logs vectors.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

func main() {
	daemon := flag.String("daemon", "http://127.0.0.1:8792", "daemon API base URL")
	token := flag.String("token", os.Getenv("QUILTMESH_API_TOKEN"), "daemon API token")
	model := flag.String("model", "", "model id")
	input := flag.String("input", "", "text to embed (repeat with newlines for multiple)")
	truncate := flag.Bool("truncate", false, "clip overlong input instead of failing")
	flag.Parse()
	if *model == "" || strings.TrimSpace(*input) == "" {
		fmt.Fprintln(os.Stderr, "usage: qm-embed -model <id> -input <text> [-daemon URL] [-token T] [-truncate]")
		os.Exit(2)
	}
	texts := []string{}
	for _, line := range strings.Split(*input, "\n") {
		if strings.TrimSpace(line) != "" {
			texts = append(texts, line)
		}
	}
	payload, err := json.Marshal(map[string]any{"input": texts, "truncate": *truncate})
	if err != nil {
		fatal(err)
	}
	url := strings.TrimRight(*daemon, "/") + "/api/models/" + *model + "/embeddings"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if *token != "" {
		req.Header.Set("Authorization", "Bearer "+*token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "qm-embed:", resp.Status, string(body))
		os.Exit(1)
	}
	// Print JSON to stdout (vectors included for the caller only).
	os.Stdout.Write(body)
	if len(body) > 0 && body[len(body)-1] != '\n' {
		fmt.Println()
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "qm-embed:", err)
	os.Exit(1)
}
