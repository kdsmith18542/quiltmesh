package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

// realChainDonor is a daemon that serves layers of Qwen3 0.6B with a real
// Skippy stage.
type realChainDonor struct {
	cfg    daemonConfigFile
	ports  int
	output *lockedBuffer
}

// loaded reports whether the donor's stage listens on one of its ports.
func (d *realChainDonor) loaded() bool {
	for i := range skippy.Ports {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", d.ports+i), 100*time.Millisecond); err == nil {
			c.Close()
			return true
		}
	}
	return false
}

// realChain is two donor daemons, a tracker and a relay. QM_REAL_SKIPPY and
// QM_REAL_SKIPPY_RUNTIME name the fork's binary and its CPU runtime, and
// QM_REAL_CHAIN_MODEL the file of qwen3-0.6b-q8.
type realChain struct {
	t         *testing.T
	entry     catalog.Entry
	model     chainplan.Model
	donors    [2]*realChainDonor
	client    *http.Client
	tracker   *tracker.Client
	requester *sharedrequester.Service
}

// With QM_REAL_SKIPPY_OLD and QM_REAL_SKIPPY_OLD_RUNTIME, TestRealChainKeepsAChatWarm
// gives the second donor a Skippy that cannot keep chats, and nothing is kept.
func startRealChain(t *testing.T, old bool) *realChain {
	bins := [2]string{os.Getenv("QM_REAL_SKIPPY"), os.Getenv("QM_REAL_SKIPPY")}
	runtimes := [2]string{os.Getenv("QM_REAL_SKIPPY_RUNTIME"), os.Getenv("QM_REAL_SKIPPY_RUNTIME")}
	modelPath := os.Getenv("QM_REAL_CHAIN_MODEL")
	if bins[0] == "" || runtimes[0] == "" || modelPath == "" {
		t.Skip("QM_REAL_SKIPPY, QM_REAL_SKIPPY_RUNTIME or QM_REAL_CHAIN_MODEL not set")
	}
	if old {
		bins[1], runtimes[1] = os.Getenv("QM_REAL_SKIPPY_OLD"), os.Getenv("QM_REAL_SKIPPY_OLD_RUNTIME")
	}
	dir := t.TempDir()
	entry, ok := catalog.Get("qwen3-0.6b-q8")
	if !ok {
		t.Fatal("model is not in the catalog")
	}
	model, err := chainplan.FromEntry(entry, chainplan.Shape{KVHeads: 8, KVHeadDim: 128})
	if err != nil {
		t.Fatal(err)
	}

	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	relayServer := httptest.NewTLSServer(relay.Handler())
	t.Cleanup(func() { relay.Close(); relayServer.Close() })
	caPath := filepath.Join(dir, "relay-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relayServer.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	// QM_REAL_RELAY_URL and QM_REAL_RELAY_CA name a relay elsewhere, so that
	// every message between the donors crosses a real link.
	relayURL, relayHTTP := relayServer.URL, relayServer.Client()
	if u := os.Getenv("QM_REAL_RELAY_URL"); u != "" {
		relayURL, caPath = u, os.Getenv("QM_REAL_RELAY_CA")
		relayHTTP = &http.Client{Timeout: time.Minute}
		if caPath != "" {
			pemBytes, err := os.ReadFile(caPath)
			if err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pemBytes) {
				t.Fatal("no certificate in QM_REAL_RELAY_CA")
			}
			relayHTTP.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}
		}
	}
	tr := tracker.New(time.Hour, 1800)
	tr.SetChainModels([]chainplan.Model{model})
	trackerServer := httptest.NewUnstartedServer(tr.Handler())
	// A donor elsewhere reaches the tracker through a tunnel to this address.
	if addr := os.Getenv("QM_REAL_TRACKER_ADDR"); addr != "" {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		trackerServer.Listener.Close()
		trackerServer.Listener = l
	}
	trackerServer.Start()
	t.Cleanup(trackerServer.Close)

	governorExe := buildGovernorBinary(t, dir)
	client := &http.Client{Timeout: 10 * time.Second}
	var donors [2]*realChainDonor
	for i := range donors {
		// With QM_REAL_DONOR_ELSEWHERE the second donor is another machine's
		// TestRealChainDonorElsewhere.
		if i == 1 && os.Getenv("QM_REAL_DONOR_ELSEWHERE") != "" {
			donors[i] = &realChainDonor{output: &lockedBuffer{}}
			continue
		}
		donors[i] = startRealDonor(t, i, dir, governorExe, entry, model, modelPath, relayURL, caPath, trackerServer.URL, bins[i], runtimes[i], client)
	}

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(dir, "ledger.json"), identity.NodeID(key.Public().(ed25519.PublicKey)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	requester := &sharedrequester.Service{Ledger: ledger, HTTP: relayHTTP, TrackerURLs: []string{trackerServer.URL}}
	// A donor elsewhere takes a while to start and to list itself.
	if os.Getenv("QM_REAL_DONOR_ELSEWHERE") != "" {
		cli := tracker.NewClient(trackerServer.URL, trackerServer.Client())
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
			got, err := cli.Routes(context.Background(), model.Manifest, "")
			if err == nil && len(got.Routes) == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the donor elsewhere did not list itself: %v", err)
			}
		}
	}
	return &realChain{t: t, entry: entry, model: model, donors: donors, client: client,
		tracker: tracker.NewClient(trackerServer.URL, trackerServer.Client()), requester: requester}
}

func startRealDonor(t *testing.T, i int, dir, governorExe string, entry catalog.Entry, model chainplan.Model,
	modelPath, relayURL, caPath, trackerURL, bin, runtimeDir string, client *http.Client) *realChainDonor {
	t.Helper()
	info, err := os.Stat(modelPath)
	if err != nil {
		t.Fatal(err)
	}
	state, govState := filepath.Join(dir, fmt.Sprintf("donor-%d", i)), filepath.Join(dir, fmt.Sprintf("governor-%d", i))
	st, err := store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: uint64(info.Size()), SHA256: entry.Manifest.Files[0].SHA256}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, fmt.Sprintf("donor-%d.json", i))
	cfg, _ := json.Marshal(map[string]any{
		"schema": 0, "mode": "chain", "relay_url": relayURL,
		"relay_ticket": fmt.Sprintf("relay-ticket-warm-chain-%d-%d", time.Now().UnixNano(), i), "session_id": fmt.Sprintf("session-warm-%d-%d", time.Now().UnixNano(), i),
		"model_id": entry.ID, "manifest": model.Manifest, "template_hash": entry.Manifest.Tokenizer.TemplateHash, "resource": "cpu",
		"max_context_tokens": chainplan.ContextTokens, "max_batch_tokens": 512, "max_output_tokens": chainplan.MaxReplyTokens,
		"max_first_quantum_ms": 50, "first_quantum_ms": 2,
		"kv_layers": model.Layers, "kv_heads": 8, "kv_head_dim": 128, "kv_dtype": "f16",
		"layer_start": i * 14, "layer_end": (i + 1) * 14,
	})
	if err := os.WriteFile(cfgPath, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	gov, _ := startTestGovernor(t, governorExe, govState)
	t.Cleanup(func() { gov.stop(true) })
	// Below the ports that Linux gives to outgoing connections.
	donor := &realChainDonor{ports: 21000 + 100*i, output: &lockedBuffer{}}
	cmd := exec.Command(os.Args[0], "-state-dir", state, "-addr", "127.0.0.1:0", "-sidecar", filepath.Join(dir, "none"),
		"-requests-url", "", "-governor-config", filepath.Join(govState, "governor.json"), "-watch-stdin",
		"-tracker", trackerURL, "-shared-donor-config", cfgPath,
		"-skippy", bin, "-skippy-runtime", runtimeDir, "-chain-port-base", fmt.Sprint(donor.ports))
	if caPath != "" {
		cmd.Args = append(cmd.Args, "-shared-ca-cert", caPath)
	}
	cmd.Env = append(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS=1", "QUILTMESH_METERED=0", "QUILTMESH_STATE_DIR="+state)
	cmd.Stdout, cmd.Stderr = donor.output, donor.output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		kill := time.AfterFunc(8*time.Second, func() { cmd.Process.Kill() })
		cmd.Wait()
		kill.Stop()
		if t.Failed() {
			t.Logf("donor %d:\n%s", i, donor.output.String())
		}
	})
	donor.cfg = waitDaemonConfigSafe(t, state, donor.output)
	waitForDaemonHealth(t, client, donor.cfg)
	waitNativeEnabled(t, client, donor.cfg, govState, true)
	reportAway(t, client, donor)
	return donor
}

// reportAway keeps telling a donor that the user is away, as the app does. The
// report expires after 90 s, and the idle guard then ends the stage.
func reportAway(t *testing.T, client *http.Client, d *realChainDonor) {
	report := func() {
		req, err := http.NewRequest(http.MethodPut, d.cfg.URL+"/api/idle", strings.NewReader(`{"idleSeconds":600}`))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+d.cfg.Token)
		req.Header.Set("Content-Type", "application/json")
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	report()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				report()
			}
		}
	}()
}

// TestRealChainDonorElsewhere serves the second half of the layers to a chain
// run on another machine, until the file in QM_REAL_DONOR_STOP appears.
func TestRealChainDonorElsewhere(t *testing.T) {
	stop := os.Getenv("QM_REAL_DONOR_STOP")
	if stop == "" {
		t.Skip("QM_REAL_DONOR_STOP not set")
	}
	entry, ok := catalog.Get("qwen3-0.6b-q8")
	if !ok {
		t.Fatal("model is not in the catalog")
	}
	model, err := chainplan.FromEntry(entry, chainplan.Shape{KVHeads: 8, KVHeadDim: 128})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	d := startRealDonor(t, 1, dir, buildGovernorBinary(t, dir), entry, model, os.Getenv("QM_REAL_CHAIN_MODEL"),
		os.Getenv("QM_REAL_RELAY_URL"), os.Getenv("QM_REAL_RELAY_CA"), os.Getenv("QM_REAL_TRACKER"),
		os.Getenv("QM_REAL_SKIPPY"), os.Getenv("QM_REAL_SKIPPY_RUNTIME"), &http.Client{Timeout: 10 * time.Second})
	for {
		if _, err := os.Stat(stop); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	t.Logf("donor:\n%s", d.output.String())
	if failedSession(d.output.String()) {
		t.Error("counted a session as failed")
	}
}

// ask returns the reply and how long its first token took from sending.
func (c *realChain) ask(chat string, prompt []uint64, most uint64) (reply []uint64, first time.Duration, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	started := time.Now()
	resp, err := c.requester.RequestPlannedChain(ctx, sharedrequester.PlannedRequest{
		Model: c.model, TemplateHash: c.entry.Manifest.Tokenizer.TemplateHash, PromptTokens: prompt, MaxTokens: most, DeadlineMs: 60000,
		Sampling: sharedrequester.Sampling{TopPMilli: 1000}, Chat: chat,
		OnTokens: func(tokens []uint64) {
			if first == 0 && len(tokens) > 0 {
				first = time.Since(started)
			}
		},
	})
	if err != nil {
		return nil, 0, fmt.Errorf("chat %q: %w", chat, err)
	}
	c.t.Logf("chat %q: %d prompt tokens, first token after %v", chat, len(prompt), first.Round(10*time.Millisecond))
	if tm := resp.Timing; tm != nil {
		c.t.Logf("chat %q: prepared %v, offer %dms, set-up %dms, prompt to token %dms", chat, tm.Prepared, tm.OfferMs, tm.SetupMs, tm.FirstTokenMs)
	}
	return resp.OutputTokens, first, nil
}

// TestRealChainServesChatsTogether has several chats use the same two donors at
// once. They have to get the replies that they get alone.
func TestRealChainServesChatsTogether(t *testing.T) {
	c := startRealChain(t, false)
	const chats = chainplan.Places
	prompt := func(i int) []uint64 {
		p := make([]uint64, 40+30*i)
		for j := range p {
			p[j] = uint64(300 + (7*j*j+13*j+977*i)%20000)
		}
		return p
	}
	waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	var alone [chats][]uint64
	for i := range alone {
		var err error
		if alone[i], _, err = c.ask(fmt.Sprint("alone ", i), prompt(i), 100); err != nil {
			t.Fatal(err)
		}
		waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	}
	var most, differ atomic.Uint64
	watch, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		for watch.Err() == nil {
			if got, err := c.tracker.Routes(watch, c.model.Manifest, ""); err == nil {
				for _, r := range got.Routes {
					most.Store(max(most.Load(), r.Hint.QueuePosition))
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	var wg sync.WaitGroup
	for i := range chats {
		// A tracker lets one address wait for two chats only.
		time.Sleep(1500 * time.Millisecond)
		wg.Go(func() {
			got, _, err := c.ask(fmt.Sprint("together ", i), prompt(i), 100)
			if err != nil {
				t.Error(err)
			} else if !slices.Equal(got, alone[i]) {
				differ.Add(1)
				t.Logf("chat %d: %v together with others, %v alone", i, got, alone[i])
			}
		})
	}
	wg.Wait()
	// Where two words are almost equally likely, rounding can decide, and that
	// depends on where in memory a chat is. It is rare.
	if differ.Load() > 1 {
		t.Errorf("%d replies differ from those the chats get alone", differ.Load())
	}
	if most.Load() == 0 {
		t.Error("no donor was listed while it served a chat")
	}
	t.Logf("a donor was listed with up to %d chats", most.Load())
}

// A prompt longer than the old 4,096-token Shared limit reaches the stages and
// gets an answer.
func TestRealChainServesLongContext(t *testing.T) {
	c := startRealChain(t, false)
	waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	prompt := make([]uint64, 4200)
	for i := range prompt {
		prompt[i] = uint64(300 + (7*i*i+13*i)%20000)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	started := time.Now()
	resp, err := c.requester.RequestPlannedChain(ctx, sharedrequester.PlannedRequest{
		Model: c.model, TemplateHash: c.entry.Manifest.Tokenizer.TemplateHash, PromptTokens: prompt,
		MaxTokens: 8, DeadlineMs: 300000, Sampling: sharedrequester.Sampling{TopPMilli: 1000},
		OnConnect: func() { started = time.Now() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.OutputTokens) == 0 {
		t.Fatal("long prompt got an empty reply")
	}
	t.Logf("4200-token prompt answered in %v", time.Since(started).Round(time.Millisecond))
}

func TestRealChainKeepsAChatWarm(t *testing.T) {
	old := os.Getenv("QM_REAL_SKIPPY_OLD") != ""
	c := startRealChain(t, old)
	donors, client := c.donors, c.client
	ask := func(chat string, prompt []uint64) ([]uint64, time.Duration) {
		t.Helper()
		waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
		reply, first, err := c.ask(chat, prompt, 12)
		if err != nil {
			t.Fatal(err)
		}
		return reply, first
	}
	prompt := make([]uint64, 1200)
	for i := range prompt {
		prompt[i] = uint64(300 + (7*i*i+13*i)%20000)
	}
	reply, _ := ask("chat", prompt)
	next := append(slices.Concat(prompt, reply), 311, 312, 313)
	warmReply, warm := ask("chat", next)
	// Another chat may not find what the first one left, and answers the same.
	coldReply, cold := ask("other", next)
	if !slices.Equal(warmReply, coldReply) {
		t.Errorf("replies differ: %v, %v", warmReply, coldReply)
	}
	if kept := warm*2 < cold; kept == old {
		t.Errorf("first token after %v in the same chat and %v in another", warm, cold)
	}
	if !donors[0].loaded() || !donors[1].loaded() {
		t.Error("a stage was not kept loaded")
	}

	// Turning Shared mode off ends the stage and what it kept.
	for i, d := range donors {
		var settings map[string]any
		decodeJSONToMap(t, daemonRequest(t, client, d.cfg, http.MethodGet, "/api/settings", "", nil), &settings)
		settings["sharedMode"] = false
		body, _ := json.Marshal(settings)
		resp := daemonRequest(t, client, d.cfg, http.MethodPut, "/api/settings", string(body), nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("settings: %d %s", resp.StatusCode, raw)
		}
		off := time.Now()
		for d.loaded() {
			if time.Since(off) > 10*time.Second {
				t.Fatalf("donor %d still has its stage loaded", i)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("donor %d: stage gone %v after Shared mode was turned off", i, time.Since(off).Round(10*time.Millisecond))
	}
}

// A chain set up before its message waits, answers as a fresh one does and
// keeps the chat; one dropped unused costs the donors nothing.
func TestRealChainPreparedAhead(t *testing.T) {
	c := startRealChain(t, false)
	prompt := make([]uint64, 1200)
	for i := range prompt {
		prompt[i] = uint64(300 + (7*i*i+13*i)%20000)
	}
	prepare := func(chat string) {
		t.Helper()
		waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
		if err := c.requester.PrepareChain(sharedrequester.PlannedRequest{
			Model: c.model, TemplateHash: c.entry.Manifest.Tokenizer.TemplateHash, MaxTokens: 12, DeadlineMs: 60000,
			Sampling: sharedrequester.Sampling{TopPMilli: 1000}, Chat: chat,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// ask returns the reply and the time from sending to its first token.
	ask := func(chat string, p []uint64) ([]uint64, time.Duration) {
		t.Helper()
		reply, first, err := c.ask(chat, p, 12)
		if err != nil {
			t.Fatal(err)
		}
		return reply, first
	}
	waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	ask("warm-up", prompt) // loads the stages
	var held []uint64
	var last string
	// The first wait is as long as someone takes to type a message.
	for i, typing := range []time.Duration{30 * time.Second, 8 * time.Second, 8 * time.Second} {
		waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
		fresh, freshTook := ask(fmt.Sprint("fresh ", i), prompt)
		last = fmt.Sprint("typed ", i)
		prepare(last)
		time.Sleep(typing)
		reply, heldTook := ask(last, prompt)
		held = reply
		if !slices.Equal(fresh, held) {
			t.Errorf("replies differ: %v fresh, %v prepared", fresh, held)
		}
		t.Logf("round %d: first token after %v fresh and %v on a prepared chain", i, freshTook, heldTook)
	}

	next := append(slices.Concat(prompt, held), 311, 312, 313)
	// Dropped for another chat: the first one must keep what it left.
	prepare("abandoned")
	time.Sleep(5 * time.Second)
	ask("elsewhere", []uint64{311, 312, 313})
	waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	_, warm := ask(last, next)
	waitTrackerRoutes(t, c.tracker, c.model.Manifest, "", 2)
	_, cold := ask("cold", next)
	if warm*4 >= cold*3 {
		t.Errorf("%v in the kept chat and %v in another: the drop lost it", warm, cold)
	}
	for i, d := range c.donors {
		if failedSession(d.output.String()) {
			t.Errorf("donor %d counted a session as failed", i)
		}
	}
}

// failedSession reports a donor session that ended for a reason other than the
// routine refresh of an idle one.
func failedSession(log string) bool {
	return slices.ContainsFunc(strings.Split(log, "\n"), func(line string) bool {
		return strings.Contains(line, "shared donor session ended") && !strings.HasSuffix(line, errSharedDonorIdleSession.Error())
	})
}
