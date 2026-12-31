package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

type plannedAPIRequester struct {
	mu   sync.Mutex
	reqs []sharedrequester.PlannedRequest
	fn   func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error)
}

func (f *plannedAPIRequester) RequestShared(context.Context, sharedrequester.Request) (*sharedrequester.Response, error) {
	return nil, errors.New("unexpected whole-model request")
}

func (f *plannedAPIRequester) RequestPipelineShared(context.Context, sharedrequester.PipelineRequest) (*sharedrequester.PipelineResponse, error) {
	return nil, errors.New("unexpected pipeline request")
}

func (f *plannedAPIRequester) RequestEmbedShared(context.Context, sharedrequester.EmbedRequest) (*sharedrequester.EmbedResponse, error) {
	return nil, errors.New("unexpected embed request")
}

func (f *plannedAPIRequester) RequestPlannedChain(ctx context.Context, req sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &sharedrequester.PipelineResponse{Manifest: req.Model.Manifest, OutputTokens: append([]uint64(nil), req.PromptTokens...)}, nil
}

type plannedAPITokenizer struct {
	mu      sync.Mutex
	prompt  []uint64
	decodes [][]uint64
	decode  func([]uint64) (string, error)
}

func (f *plannedAPITokenizer) Encode(context.Context, manifest.Manifest, string) ([]uint64, error) {
	return append([]uint64(nil), f.prompt...), nil
}

func (f *plannedAPITokenizer) EncodeChat(context.Context, manifest.Manifest, []tokenizer.ChatMessage, tokenizer.ChatOptions) ([]uint64, error) {
	return append([]uint64(nil), f.prompt...), nil
}

func (f *plannedAPITokenizer) DecodeReply(ctx context.Context, m manifest.Manifest, _, output []uint64) (tokenizer.Reply, error) {
	text, err := f.Decode(ctx, m, output)
	thinking, answer, ok := strings.Cut(text, "</think>")
	if !ok {
		return tokenizer.Reply{Text: text}, err
	}
	return tokenizer.Reply{Thinking: thinking, Text: answer}, err
}

func (f *plannedAPITokenizer) Decode(_ context.Context, _ manifest.Manifest, tokens []uint64) (string, error) {
	f.mu.Lock()
	f.decodes = append(f.decodes, append([]uint64(nil), tokens...))
	fn := f.decode
	f.mu.Unlock()
	if fn != nil {
		return fn(tokens)
	}
	return fmt.Sprint(tokens), nil
}

func setupPlannedChat(t *testing.T, req *plannedAPIRequester, tok *plannedAPITokenizer) testEnv {
	t.Helper()
	env := setup(t)
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	env.srv.sharedRequester = req
	env.srv.sharedTokenizer = tok
	env.srv.sharedInference = true
	return env
}

func parseSSE(t *testing.T, body string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, block := range strings.Split(body, "\n\n") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				t.Fatalf("bad SSE event %q: %v", line, err)
			}
			events = append(events, ev)
		}
	}
	return events
}

func projectLabels() *rolecert.Labels {
	return &rolecert.Labels{
		OperatorProvenance: rolecert.OperatorProjectBoost,
		ContentReadability: rolecert.ReadabilityOperatorReadable,
		Verification: rolecert.VerificationLabels{
			Manifest: rolecert.ManifestPreview, OperatorRole: true, SpotCheck: rolecert.SpotCheckNone,
		},
	}
}

func TestSharedChatStreams(t *testing.T) {
	req := &plannedAPIRequester{}
	req.fn = func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		if r.OnConnect != nil {
			r.OnConnect()
		}
		r.OnTokens([]uint64{33})
		r.OnTokens([]uint64{44})
		return &sharedrequester.PipelineResponse{
			Manifest: r.Model.Manifest, OutputTokens: []uint64{33, 44},
			Stages: []sharedrequester.PipelineStageResult{
				{Stage: "chain", DonorID: "ed25519:one", Labels: projectLabels()},
				{Stage: "chain", DonorID: "ed25519:two"},
			},
		}, nil
	}
	tok := &plannedAPITokenizer{prompt: []uint64{11, 22}}
	tok.decode = func(tokens []uint64) (string, error) {
		if len(tokens) == 1 {
			return "Hello", nil
		}
		return "Hello world", nil
	}
	env := setupPlannedChat(t, req, tok)
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status = %d type=%q body=%s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	events := parseSSE(t, w.Body.String())
	if len(events) < 5 {
		t.Fatalf("events = %v", events)
	}
	if _, ok := events[0]["labels"]; !ok {
		t.Fatalf("first event = %v, want labels", events[0])
	}
	if v, _ := events[1]["connecting"].(bool); !v {
		t.Fatalf("second event = %v, want connecting", events[1])
	}
	var reply strings.Builder
	doneAt := -1
	for i, ev := range events {
		if d, ok := ev["delta"].(string); ok {
			reply.WriteString(d)
		}
		if v, _ := ev["done"].(bool); v {
			doneAt = i
		}
	}
	if reply.String() != "Hello world" || doneAt != len(events)-1 {
		t.Fatalf("reply=%q doneAt=%d events=%v", reply.String(), doneAt, events)
	}
	if ps, _ := events[doneAt]["projectServers"].(bool); !ps {
		t.Fatalf("done event = %v, want projectServers true", events[doneAt])
	}
}

func TestSharedChatUsesTheAdvisedSampling(t *testing.T) {
	req := &plannedAPIRequester{}
	env := setupPlannedChat(t, req, &plannedAPITokenizer{prompt: []uint64{11, 22}})
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`,
		`{"messages":[{"role":"user","content":"hi"}]}`,
		`{"messages":[{"role":"user","content":"hi"}],"sampling":{}}`,
		`{"messages":[{"role":"user","content":"hi"}],"sampling":{"temperatureMilli":300,"seed":7}}`,
	} {
		w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat", body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body=%s", body, w.Code, w.Body)
		}
	}
	got := make([]sharedrequester.Sampling, len(req.reqs))
	for i, r := range req.reqs {
		got[i] = r.Sampling
	}
	first, second := got[0], got[1]
	if first.Seed == 0 || first.Seed > math.MaxUint32 || first.Seed == second.Seed {
		t.Errorf("seeds = %d, %d, want two different ones of 32 bits", first.Seed, second.Seed)
	}
	first.Seed, second.Seed = 0, 0
	advised := sharedrequester.Sampling{TemperatureMilli: 600, TopPMilli: 950, TopK: 20}
	if first != advised || second != advised {
		t.Errorf("sampling = %+v, %+v, want %+v", first, second, advised)
	}
	if want := (sharedrequester.Sampling{}); got[2] != want {
		t.Errorf("empty sampling = %+v, want %+v", got[2], want)
	}
	if want := (sharedrequester.Sampling{TemperatureMilli: 300, Seed: 7}); got[3] != want {
		t.Errorf("chosen sampling = %+v, want %+v", got[3], want)
	}
}

func TestSharedChatUsesTheFullContextAndReplyRoomByDefault(t *testing.T) {
	req := &plannedAPIRequester{}
	prompt := make([]uint64, 5000)
	for i := range prompt {
		prompt[i] = uint64(i + 1)
	}
	env := setupPlannedChat(t, req, &plannedAPITokenizer{prompt: prompt})
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
		`{"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body)
	}
	if len(req.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(req.reqs))
	}
	r := req.reqs[0]
	if r.MaxTokens != chainplan.MaxReplyTokens {
		t.Errorf("default max tokens = %d, want %d", r.MaxTokens, chainplan.MaxReplyTokens)
	}
	if r.DeadlineMs != sharedproto.MaxDeadlineMs {
		t.Errorf("default deadline = %d, want %d", r.DeadlineMs, sharedproto.MaxDeadlineMs)
	}
	if len(r.PromptTokens) != len(prompt) {
		t.Errorf("prompt tokens = %d, want %d", len(r.PromptTokens), len(prompt))
	}
}

func TestSharedChatKeepsThinkingApart(t *testing.T) {
	req := &plannedAPIRequester{}
	req.fn = func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		if r.OnTokens != nil {
			r.OnTokens([]uint64{1})
			r.OnTokens([]uint64{2})
		}
		return &sharedrequester.PipelineResponse{Manifest: r.Model.Manifest, OutputTokens: []uint64{1, 2, 3}}, nil
	}
	tok := &plannedAPITokenizer{prompt: []uint64{11}}
	tok.decode = func(tokens []uint64) (string, error) {
		return []string{"pl</think>", "plan</think>", "plan</think>answer"}[len(tokens)-1], nil
	}
	env := setupPlannedChat(t, req, tok)
	ask := func(stream string) string {
		return request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
			`{"messages":[{"role":"user","content":"hi"}],"enableThinking":true,"stream":`+stream+`}`).Body.String()
	}
	got := map[string]string{}
	for _, ev := range parseSSE(t, ask("true")) {
		for _, name := range []string{"thinking", "delta"} {
			if s, ok := ev[name].(string); ok {
				got[name] += s
			}
		}
	}
	if got["thinking"] != "plan" || got["delta"] != "answer" {
		t.Fatalf("stream = %v", got)
	}
	var whole struct{ Reply, Thinking string }
	if err := json.Unmarshal([]byte(ask("false")), &whole); err != nil || whole.Reply != "answer" || whole.Thinking != "plan" {
		t.Fatalf("reply = %+v, %v", whole, err)
	}
}

func TestSharedChatDeltasNeverSplitACharacter(t *testing.T) {
	req := &plannedAPIRequester{}
	req.fn = func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		if r.OnConnect != nil {
			r.OnConnect()
		}
		r.OnTokens([]uint64{101})
		r.OnTokens([]uint64{102})
		return &sharedrequester.PipelineResponse{Manifest: r.Model.Manifest, OutputTokens: []uint64{101, 102}}, nil
	}
	tok := &plannedAPITokenizer{prompt: []uint64{7}}
	tok.decode = func(tokens []uint64) (string, error) {
		if len(tokens) == 1 {
			return "caf\uFFFD", nil
		}
		return "café", nil
	}
	env := setupPlannedChat(t, req, tok)
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	events := parseSSE(t, w.Body.String())
	var reply strings.Builder
	for _, ev := range events {
		if d, ok := ev["delta"].(string); ok {
			if strings.Contains(d, "\uFFFD") {
				t.Fatalf("delta contains replacement character: %q", d)
			}
			reply.WriteString(d)
		}
	}
	if reply.String() != "café" {
		t.Fatalf("reply = %q, want café (events %v)", reply.String(), events)
	}
}

func TestSharedChatReportsThePlaceInLine(t *testing.T) {
	req := &plannedAPIRequester{}
	req.fn = func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		r.OnWait(4)
		r.OnWait(2)
		if r.OnConnect != nil {
			r.OnConnect()
		}
		r.OnTokens([]uint64{5})
		return &sharedrequester.PipelineResponse{Manifest: r.Model.Manifest, OutputTokens: []uint64{5}}, nil
	}
	tok := &plannedAPITokenizer{prompt: []uint64{7}}
	tok.decode = func([]uint64) (string, error) { return "ok", nil }
	env := setupPlannedChat(t, req, tok)
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	events := parseSSE(t, w.Body.String())
	var positions []int
	for _, ev := range events {
		if waiting, ok := ev["waiting"].(map[string]any); ok {
			positions = append(positions, int(waiting["position"].(float64)))
		}
	}
	if fmt.Sprint(positions) != "[4 2]" {
		t.Fatalf("positions = %v, events=%v", positions, events)
	}
	if len(events) == 0 || events[len(events)-1]["done"] != true {
		t.Fatalf("last event = %v, want done", events)
	}
}

func TestSharedChatErrorsHaveCodes(t *testing.T) {
	tests := []struct {
		name       string
		fn         func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error)
		code       string
		needed     int
		wantDeltas bool
		message    string
	}{
		{name: "full", fn: func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
			return nil, sharedrequester.ErrSharedFull
		}, code: "full"},
		{name: "no_route", fn: func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
			return nil, &sharedrequester.NoRouteError{Needed: 4}
		}, code: "no_route", needed: 4},
		{name: "partial", fn: func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
			if r.OnConnect != nil {
				r.OnConnect()
			}
			r.OnTokens([]uint64{33})
			return nil, fmt.Errorf("%w: boom", sharedrequester.ErrPartialReply)
		}, code: "partial", wantDeltas: true},
		{name: "failed", fn: func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
			return nil, errors.New("boom")
		}, code: "failed"},
	}
	for _, c := range []struct {
		name, message string
		err           error
	}{
		{"donor failed", "A donor stopped working.", sharedrequester.ErrChainFailed},
		{"donor timeout", "A donor took too long to answer.", sharedrequester.ErrTimeout},
		{"donor declined", "A donor turned this chat away.", sharednode.ErrDeclined},
		{"relay lost", "The connection was lost.", fmt.Errorf("%w: %w", sharedrequester.ErrChainFailed, sharednet.ErrRelayRejected)},
	} {
		tests = append(tests, tests[0])
		tc := &tests[len(tests)-1]
		tc.name, tc.code, tc.message = c.name, "failed", c.message
		tc.fn = func(context.Context, sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
			return nil, &sharedrequester.DonorError{DonorID: "d", Err: c.err}
		}
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &plannedAPIRequester{fn: tc.fn}
			tok := &plannedAPITokenizer{prompt: []uint64{7}}
			tok.decode = func([]uint64) (string, error) { return "part", nil }
			env := setupPlannedChat(t, req, tok)
			w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
				`{"messages":[{"role":"user","content":"hi"}],"stream":true}`)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", w.Code, w.Body)
			}
			events := parseSSE(t, w.Body.String())
			var errEvent map[string]any
			hasDelta := false
			for _, ev := range events {
				if _, ok := ev["error"]; ok {
					errEvent = ev
				}
				if _, ok := ev["delta"]; ok {
					hasDelta = true
				}
			}
			if errEvent == nil {
				t.Fatalf("no error event: %v", events)
			}
			if errEvent["code"] != tc.code || errEvent["error"] == "" {
				t.Fatalf("error event = %v, want code %s", errEvent, tc.code)
			}
			if tc.message != "" && errEvent["error"] != tc.message {
				t.Fatalf("message = %q, want %q", errEvent["error"], tc.message)
			}
			if tc.needed > 0 && int(errEvent["needed"].(float64)) != tc.needed {
				t.Fatalf("needed = %v, want %d", errEvent["needed"], tc.needed)
			}
			if tc.wantDeltas && !hasDelta {
				t.Fatalf("partial reply lost its deltas: %v", events)
			}
		})
	}
}

func TestSharedChatWorksWithAShareOfZero(t *testing.T) {
	req := &plannedAPIRequester{}
	req.fn = func(_ context.Context, r sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		if r.OnConnect != nil {
			r.OnConnect()
		}
		r.OnTokens([]uint64{33})
		return &sharedrequester.PipelineResponse{Manifest: r.Model.Manifest, OutputTokens: []uint64{33}}, nil
	}
	tok := &plannedAPITokenizer{prompt: []uint64{7}}
	tok.decode = func([]uint64) (string, error) { return "ok", nil }
	env := setupPlannedChat(t, req, tok)
	if settings := env.st.Donation(); settings.SharePct != 0 {
		t.Fatalf("sharePct = %d, want 0", settings.SharePct)
	}
	w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat",
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("share-zero stream = %d %s", w.Code, w.Body)
	}
	events := parseSSE(t, w.Body.String())
	if len(events) == 0 || events[len(events)-1]["done"] != true {
		t.Fatalf("events = %v", events)
	}
}

func TestSharedChatStopsWithTheClient(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	req := &plannedAPIRequester{fn: func(ctx context.Context, _ sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}}
	tok := &plannedAPITokenizer{prompt: []uint64{7}}
	tok.decode = func([]uint64) (string, error) { return "ok", nil }
	env := setupPlannedChat(t, req, tok)
	env.srv.allowedHosts["127.0.0.1:*"] = true
	srv := httptest.NewServer(env.srv.Handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/models/qwen3-8b-q4km/shared-chat",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer test-token")
	resp, err := srv.Client().Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("requester did not start")
	}
	cancel()
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("closing the client did not cancel the requester")
	}
}

func TestSharedChatIsOffWithoutTheFlag(t *testing.T) {
	req := &plannedAPIRequester{}
	tok := &plannedAPITokenizer{prompt: []uint64{7}}
	tok.decode = func([]uint64) (string, error) { return "ok", nil }
	env := setupPlannedChat(t, req, tok)
	env.srv.sharedInference = false
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hi"}],"stream":true}`,
		`{"messages":[{"role":"user","content":"hi"}]}`,
	} {
		w := request(env.srv.Handler(), http.MethodPost, "/api/models/qwen3-8b-q4km/shared-chat", body)
		if w.Code != http.StatusNotFound {
			t.Fatalf("path without flag = %d %s", w.Code, w.Body)
		}
	}
}

func TestStatusReportsHelp(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	w := request(h, http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var initial struct {
		Help HelpStatus `json:"help"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil || initial.Help.State != "off" {
		t.Fatalf("initial help = %+v err=%v", initial.Help, err)
	}
	seen := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	env.srv.help = func() HelpStatus {
		return HelpStatus{
			State: "helping", Model: "qwen3-8b-q4km", LayerStart: 12, LayerEnd: 20,
			Bytes: 100, FetchedBytes: 100, SeenAt: &seen,
		}
	}
	w = request(h, http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var got struct {
		Help HelpStatus `json:"help"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Help.State != "helping" || got.Help.Model != "qwen3-8b-q4km" || got.Help.LayerStart != 12 ||
		got.Help.LayerEnd != 20 || got.Help.Bytes != 100 || got.Help.SeenAt == nil || !got.Help.SeenAt.Equal(seen) {
		t.Fatalf("help = %+v", got.Help)
	}
	env.srv.help = func() HelpStatus { return HelpStatus{} }
	w = request(h, http.MethodGet, "/api/status", "")
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Help.State != "off" {
		t.Fatalf("empty help = %+v err=%v", got.Help, err)
	}
}

func TestSharedCapacityIsCached(t *testing.T) {
	var hits atomic.Int32
	var fail atomic.Bool
	tr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/capacity" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		writeTestJSONForAPI(w, tracker.Capacity{
			Models: []tracker.CapacityModel{{Manifest: "man:test", Layers: 36, Covered: 36, Free: true, Needed: 0}},
			Donors: tracker.CapacityDonors{Helping: 2},
		})
	}))
	defer tr.Close()
	env := setup(t)
	env.srv.sharedRequester = &plannedAPIRequester{}
	env.srv.sharedInference = true
	env.srv.sharedTrackers = []string{tr.URL}
	env.srv.sharedHTTP = tr.Client()
	h := env.srv.Handler()
	for range 2 {
		w := request(h, http.MethodGet, "/api/shared/capacity", "")
		if w.Code != http.StatusOK {
			t.Fatalf("capacity = %d %s", w.Code, w.Body)
		}
		var c tracker.Capacity
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil || len(c.Models) != 1 ||
			c.Models[0].Covered != 36 || !c.Models[0].Free || c.Donors.Helping != 2 {
			t.Fatalf("capacity body = %s err=%v", w.Body, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("tracker hits = %d, want 1 cached", hits.Load())
	}
	env.srv.capacityAt = time.Now().Add(-sharedCapacityTTL - time.Second)
	if w := request(h, http.MethodGet, "/api/shared/capacity", ""); w.Code != http.StatusOK {
		t.Fatalf("refresh = %d %s", w.Code, w.Body)
	}
	if hits.Load() != 2 {
		t.Fatalf("tracker hits after expiry = %d, want 2", hits.Load())
	}
	fail.Store(true)
	env.srv.capacityAt = time.Now().Add(-sharedCapacityTTL - time.Second)
	if w := request(h, http.MethodGet, "/api/shared/capacity", ""); w.Code != http.StatusBadGateway {
		t.Fatalf("failed tracker = %d %s", w.Code, w.Body)
	}
	env.srv.sharedInference = false
	if w := request(h, http.MethodGet, "/api/shared/capacity", ""); w.Code != http.StatusNotFound {
		t.Fatalf("capacity without flag = %d", w.Code)
	}
}

func writeTestJSONForAPI(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestSharedCapacityUsesTheNextTracker(t *testing.T) {
	serve := func(status, helping int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status != http.StatusOK {
				http.Error(w, "down", status)
				return
			}
			writeTestJSONForAPI(w, tracker.Capacity{Donors: tracker.CapacityDonors{Helping: helping}})
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	down, empty, full := serve(http.StatusBadGateway, 0), serve(http.StatusOK, 0), serve(http.StatusOK, 2)
	for name, c := range map[string]struct {
		trackers []string
		helping  int
	}{
		"first is down":     {[]string{down.URL, full.URL}, 2},
		"first is empty":    {[]string{empty.URL, full.URL}, 2},
		"only an empty one": {[]string{down.URL, empty.URL}, 0},
	} {
		env := setup(t)
		env.srv.sharedRequester = &plannedAPIRequester{}
		env.srv.sharedInference = true
		env.srv.sharedTrackers = c.trackers
		w := request(env.srv.Handler(), http.MethodGet, "/api/shared/capacity", "")
		var got tracker.Capacity
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.Donors.Helping != c.helping {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

type preparingAPIRequester struct {
	plannedAPIRequester
	prepared []sharedrequester.PlannedRequest
}

func (f *preparingAPIRequester) PrepareChain(req sharedrequester.PlannedRequest) error {
	f.prepared = append(f.prepared, req)
	return nil
}

// What is prepared is what a shared-chat from the app then asks for.
func TestSharedPrepareMatchesTheChatThatFollows(t *testing.T) {
	req := &preparingAPIRequester{}
	env := setupPlannedChat(t, &req.plannedAPIRequester, &plannedAPITokenizer{prompt: []uint64{11, 22}})
	env.srv.sharedRequester = req
	h := env.srv.Handler()
	const path = "/api/models/qwen3-8b-q4km/shared-"
	if w := request(h, http.MethodPost, path+"prepare", `{"chat":"c1"}`); w.Code != http.StatusNoContent {
		t.Fatalf("prepare = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, path+"prepare", `{"chat":"c1","messages":[]}`); w.Code != http.StatusBadRequest {
		t.Errorf("prepare with text = %d", w.Code)
	}
	if w := request(h, http.MethodPost, path+"chat", `{"messages":[{"role":"user","content":"hi"}],"chat":"c1"}`); w.Code != http.StatusOK {
		t.Fatalf("chat = %d %s", w.Code, w.Body)
	}
	if len(req.prepared) != 1 || len(req.reqs) != 1 {
		t.Fatalf("%d prepared, %d sent", len(req.prepared), len(req.reqs))
	}
	p, c := req.prepared[0], req.reqs[0]
	c.Sampling.Seed = p.Sampling.Seed // each call draws one
	if p.Model.Manifest != c.Model.Manifest || p.TemplateHash != c.TemplateHash || p.MaxTokens != c.MaxTokens ||
		p.DeadlineMs != c.DeadlineMs || p.Sampling != c.Sampling || p.Chat != c.Chat || len(p.PromptTokens) != 0 {
		t.Errorf("prepared %+v, sent %+v", p, c)
	}
}
