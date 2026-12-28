package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func localChatServer(t *testing.T, d **qmTestDaemon) {
	*d = startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/models/m1/chat" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"labels\":{\"operatorProvenance\":\"ordinary-donor\"}}\n\n")
		fmt.Fprint(w, "data: {\"answeredBy\":{\"modelId\":\"m1\",\"name\":\"Model One\",\"draft\":false}}\n\n")
		fmt.Fprint(w, "data: {\"thinking\":true}\n\n")
		fmt.Fprint(w, "data: {\"delta\":\"Hel\"}\n\n")
		fmt.Fprint(w, "data: {\"delta\":\"lo\"}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
}

func TestChatLocalStreamAndFlags(t *testing.T) {
	var d *qmTestDaemon
	localChatServer(t, &d)
	out, errs, code := d.qm(t, "chat", "m1", "--system", "Be brief", "say", "hi", "--max-tokens", "12", "--temperature", "0.2")
	if code != 0 || errs != "" || out != "Hello\n" {
		t.Fatalf("local stream exit=%d out=%q err=%q", code, out, errs)
	}
	reqs := d.takeRequests()
	if len(reqs) != 1 || reqs[0].Path != "/api/models/m1/chat" {
		t.Fatalf("requests = %+v", reqs)
	}
	var body map[string]any
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["maxTokens"].(float64) != 12 || body["temperature"].(float64) != 0.2 {
		t.Fatalf("body = %+v", body)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %+v", msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != "Be brief" ||
		msgs[1].(map[string]any)["role"] != "user" || msgs[1].(map[string]any)["content"] != "say hi" {
		t.Fatalf("messages = %+v", msgs)
	}

	// Read the prompt from stdin when no positional text is given.
	out, errs, code = d.qmInput(t, context.Background(), "first line\nsecond line\n", false, "chat", "m1")
	if code != 0 || errs != "" || out != "Hello\n" {
		t.Fatalf("stdin chat exit=%d out=%q err=%q", code, out, errs)
	}
	reqs = d.takeRequests()
	// Local prompt text stays out of files.
	entries, _ := os.ReadDir(d.dir)
	if len(entries) != 1 || entries[0].Name() != "daemon.json" {
		t.Fatalf("chat wrote files: %v", entries)
	}
	_ = reqs

	// --json --no-stream returns one versioned object.
	out, errs, code = d.qm(t, "chat", "m1", "hello", "--no-stream", "--json")
	if code != 0 || errs != "" {
		t.Fatalf("no-stream json exit=%d err=%q", code, errs)
	}
	var wrapper struct {
		V       int            `json:"v"`
		Command string         `json:"command"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &wrapper); err != nil {
		t.Fatalf("bad wrapper: %v\n%s", err, out)
	}
	if wrapper.V != 1 || wrapper.Command != "chat" || wrapper.Data["reply"] != "Hello" {
		t.Fatalf("wrapper = %+v", wrapper)
	}
	if _, ok := wrapper.Data["answeredBy"]; !ok {
		t.Fatalf("wrapper missing answeredBy: %+v", wrapper.Data)
	}
	// --json streaming is valid line-delimited JSON.
	out, errs, code = d.qm(t, "chat", "m1", "hello", "--json")
	if code != 0 || errs != "" {
		t.Fatalf("stream json exit=%d err=%q", code, errs)
	}
	events := jsonLines(t, out)
	seen := map[string]bool{}
	var reply strings.Builder
	for _, ev := range events {
		if ev["v"].(float64) != 1 {
			t.Fatalf("event missing v=1: %+v", ev)
		}
		name, _ := ev["event"].(string)
		seen[name] = true
		if name == "delta" {
			reply.WriteString(ev["text"].(string))
		}
	}
	if !seen["labels"] || !seen["answeredBy"] || !seen["thinking"] || !seen["delta"] || !seen["done"] || reply.String() != "Hello" {
		t.Fatalf("events = %+v reply=%q", seen, reply.String())
	}
}

func TestChatLocalCancellation(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"delta\":\"partial\"}\n\n")
		flusher.Flush()
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	_, errs, code := d.qmInput(t, ctx, "", false, "chat", "m1", "prompt")
	if code != exitFailed || !strings.Contains(errs, "stopped") {
		t.Fatalf("cancel exit=%d err=%q", code, errs)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not see the request cancelled")
	}
}

func TestChatLocalErrorEvent(t *testing.T) {
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"error\":\"model file is missing\"}\n\n")
	})
	out, errs, code := d.qm(t, "chat", "m1", "hi")
	if code != exitFailed || out != "" || !strings.Contains(errs, "model file is missing") {
		t.Fatalf("exit=%d out=%q err=%q", code, out, errs)
	}
}

func sharedSSEServer(t *testing.T, d **qmTestDaemon, sawBody *map[string]any) {
	*d = startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/api/models/m2/shared-chat" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if sawBody != nil {
			var got map[string]any
			_ = json.Unmarshal(body, &got)
			*sawBody = got
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"labels\":{\"operatorProvenance\":\"ordinary-donor\"}}\n\n")
		fmt.Fprint(w, "data: {\"waiting\":{\"position\":3}}\n\n")
		fmt.Fprint(w, "data: {\"connecting\":true}\n\n")
		fmt.Fprint(w, "data: {\"thinking\":\"hmm\"}\n\n")
		fmt.Fprint(w, "data: {\"delta\":\"Hi\"}\n\n")
		fmt.Fprint(w, "data: {\"done\":true,\"projectServers\":true}\n\n")
	})
}

func TestChatSharedStreaming(t *testing.T) {
	var d *qmTestDaemon
	var sent map[string]any
	sharedSSEServer(t, &d, &sent)
	out, errs, code := d.qm(t, "chat", "m2", "--shared", "--max-tokens", "16", "--temperature", "0.5", "hello")
	if code != 0 || out != "Hi\n" || !strings.Contains(errs, "waiting for donors (position 3)") || !strings.Contains(errs, "connecting to donors") {
		t.Fatalf("shared exit=%d out=%q err=%q", code, out, errs)
	}
	if sent["stream"] != true || sent["maxTokens"].(float64) != 16 ||
		sent["sampling"].(map[string]any)["temperatureMilli"].(float64) != 500 {
		t.Fatalf("sent body = %+v", sent)
	}
	// JSON streaming.
	out, errs, code = d.qm(t, "chat", "m2", "--shared", "hello", "--json")
	if code != 0 || errs != "" {
		t.Fatalf("shared json exit=%d err=%q", code, errs)
	}
	events := jsonLines(t, out)
	names := map[string]bool{}
	for _, ev := range events {
		names[ev["event"].(string)] = true
	}
	for _, want := range []string{"labels", "waiting", "connecting", "thinking", "delta", "done"} {
		if !names[want] {
			t.Fatalf("missing event %s in %+v", want, events)
		}
	}
	// JSON response from a non-planned shared model still works with stream.
	d2 := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"reply":"Whole","manifest":"man:abc","donorId":"donor-1","labels":{"operatorProvenance":"ordinary-donor"}}`))
	})
	out, errs, code = d2.qm(t, "chat", "m2", "--shared", "--no-stream", "hello", "--json")
	if code != 0 || errs != "" {
		t.Fatalf("shared json response exit=%d err=%q", code, errs)
	}
	var wrapper struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &wrapper); err != nil || wrapper.Data["reply"] != "Whole" || wrapper.Data["donorId"] != "donor-1" {
		t.Fatalf("wrapper=%+v err=%v out=%s", wrapper, err, out)
	}
	out, errs, code = d2.qm(t, "chat", "m2", "--shared", "hello")
	if code != 0 || out != "Whole\n" {
		t.Fatalf("shared json streamed exit=%d out=%q err=%q", code, out, errs)
	}
}

func TestChatSharedErrorsAndStreamFlag(t *testing.T) {
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var got map[string]any
		_ = json.Unmarshal(body, &got)
		if got["stream"] == false {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"reply":"NoStream"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"no eligible shared route"}`))
	})
	_, errs, code := d.qm(t, "chat", "m2", "--shared", "hi")
	if code != exitNoRoute || !strings.Contains(errs, "no eligible shared route") {
		t.Fatalf("no route exit=%d err=%q", code, errs)
	}
	out, _, code := d.qm(t, "chat", "m2", "--shared", "--no-stream", "hi")
	if code != 0 || out != "NoStream\n" {
		t.Fatalf("no-stream exit=%d out=%q", code, out)
	}
}

func TestEmbedLocalAndShared(t *testing.T) {
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/api/models/e1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"e1","dim":3,"pooling":"mean","vectors":[[0.5,1,2]],"truncate":true}`))
		case "/api/models/e1/shared-embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"e1","dim":2,"pooling":"mean","vectors":[[3,4]],"labels":{"operatorProvenance":"ordinary-donor"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out, errs, code := d.qm(t, "embed", "e1", "hello", "--truncate")
	if code != 0 || errs != "" || out != "[0.5,1,2]\n" {
		t.Fatalf("embed exit=%d out=%q err=%q", code, out, errs)
	}
	req := d.takeRequests()[0]
	if req.Path != "/api/models/e1/embeddings" || !strings.Contains(string(req.Body), `"truncate":true`) ||
		!strings.Contains(string(req.Body), `"input":["hello"]`) {
		t.Fatalf("embed request = %s %s", req.Path, req.Body)
	}
	out, _, code = d.qmInput(t, context.Background(), "from stdin\n", false, "embed", "e1")
	if code != 0 || out != "[0.5,1,2]\n" {
		t.Fatalf("embed stdin exit=%d out=%q", code, out)
	}
	out, _, code = d.qm(t, "embed", "e1", "--shared", "text", "--json")
	if code != 0 {
		t.Fatalf("shared embed exit=%d", code)
	}
	var wrapper struct {
		Data embedResponse `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &wrapper); err != nil || wrapper.Data.Dim != 2 || len(wrapper.Data.Vectors) != 1 {
		t.Fatalf("shared embed wrapper=%+v err=%v", wrapper, err)
	}
	// Shared full/capacity error maps to exit 5.
	d2 := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"shared mode is full right now"}`))
	})
	_, errs, code = d2.qm(t, "embed", "e1", "--shared", "text")
	if code != exitNoRoute || !strings.Contains(errs, "full") {
		t.Fatalf("shared full exit=%d err=%q", code, errs)
	}
	// Prompt-less chat with a terminal is a usage error rather than a hang.
	d3 := startQMTestDaemon(t, func(http.ResponseWriter, *http.Request, []byte) {})
	_, _, code = d3.qmInput(t, context.Background(), "", true, "chat", "m1")
	if code != exitUsage {
		t.Fatalf("terminal chat without prompt exit=%d", code)
	}
	// No hidden files were written by any command.
	for _, d := range []*qmTestDaemon{d, d2, d3} {
		entries, _ := os.ReadDir(d.dir)
		if len(entries) != 1 || entries[0].Name() != "daemon.json" {
			t.Fatalf("unexpected files in state dir: %v", entries)
		}
	}
	_ = filepath.Separator
}

func testContext() context.Context { return context.Background() }
