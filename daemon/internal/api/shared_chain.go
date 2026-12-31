package api

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const sharedCapacityTTL = 15 * time.Second

// plannedChainModel returns the chainplan model matching a catalogue entry's
// signed manifest, if that model is enabled for Shared-mode chains.
func (s *Server) plannedChainModel(e catalog.Entry) (chainplan.Model, bool) {
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		return chainplan.Model{}, false
	}
	models, err := chainplan.Models()
	if err != nil {
		return chainplan.Model{}, false
	}
	for _, m := range models {
		if m.Manifest == digest {
			return m, true
		}
	}
	return chainplan.Model{}, false
}

// currentHelpStatus is what this PC is doing as a Shared-mode donor.
func (s *Server) currentHelpStatus() HelpStatus {
	if s != nil && s.help != nil {
		st := s.help()
		if st.State == "" {
			st.State = "off"
		}
		return st
	}
	return HelpStatus{State: "off"}
}

type streamErrorEvent struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	Needed int    `json:"needed,omitempty"`
}

// advisedSampling is what the model's maker advises, with a new seed for every
// reply. Min-p and a presence penalty are left out: chain requests have no
// field for them. Without advice the most likely token is always taken.
func advisedSampling(advised *catalog.Sampling) *sharedrequester.Sampling {
	if advised == nil {
		return &sharedrequester.Sampling{}
	}
	var seed [4]byte
	_, _ = rand.Read(seed[:]) // never fails
	return &sharedrequester.Sampling{
		TemperatureMilli: uint64(math.Round(advised.Temperature * 1000)),
		TopPMilli:        uint64(math.Round(advised.TopP * 1000)),
		TopK:             uint64(max(0, advised.TopK)),
		// Skippy takes seeds of 32 bits, and 0 is no seed.
		Seed: uint64(max(1, binary.LittleEndian.Uint32(seed[:]))),
	}
}

// handlePlannedChainChat serves a chat on a Shared-mode chain model. Without
// stream it answers with the existing JSON shape; with stream it sends SSE
// events for labels, waiting positions, connecting, deltas and completion.
func (s *Server) handlePlannedChainChat(w http.ResponseWriter, r *http.Request, entry catalog.Entry,
	model chainplan.Model, req sharedChatTextRequest, promptTokens []uint64,
	maxTokens, maxContext, deadlineMs uint64, manifestSigned bool) {
	if len(promptTokens) == 0 || len(promptTokens) > chainplan.ContextTokens {
		writeError(w, http.StatusBadRequest, "prompt too long for Shared mode")
		return
	}
	if maxTokens > chainplan.MaxReplyTokens {
		writeError(w, http.StatusBadRequest, "maxTokens too large for Shared mode")
		return
	}
	if maxContext > chainplan.ContextTokens {
		writeError(w, http.StatusBadRequest, "maxContext too large for Shared mode")
		return
	}
	if deadlineMs > sharedproto.MaxDeadlineMs {
		writeError(w, http.StatusBadRequest, "deadlineMs too large for Shared mode")
		return
	}
	if req.Sampling == nil {
		req.Sampling = advisedSampling(entry.Sampling)
	}
	if req.Sampling.TemperatureMilli > 10000 || req.Sampling.TopPMilli > 1000 || req.Sampling.TopK > 10000 {
		writeError(w, http.StatusBadRequest, "invalid sampling")
		return
	}
	if req.Stream {
		s.streamPlannedChainChat(w, r, entry, model, req, promptTokens, maxTokens, deadlineMs, manifestSigned)
		return
	}
	resp, err := s.sharedRequester.RequestPlannedChain(r.Context(), sharedrequester.PlannedRequest{
		Model: model, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
		PromptTokens: promptTokens, MaxTokens: maxTokens, DeadlineMs: deadlineMs,
		Sampling: *req.Sampling, Chat: req.Chat,
	})
	if err != nil {
		writePlannedChainError(w, err)
		return
	}
	if resp == nil {
		writeError(w, http.StatusBadGateway, "shared relay request failed")
		return
	}
	reply, err := s.sharedTokenizer.DecodeReply(r.Context(), entry.Manifest, promptTokens, resp.OutputTokens)
	if err != nil {
		writeError(w, http.StatusBadGateway, "shared tokenizer failed")
		return
	}
	out := sharedChatTextResponse{Reply: reply.Text, Thinking: reply.Thinking, Manifest: resp.Manifest, Stages: resp.Stages}
	if len(resp.Stages) > 0 {
		first := resp.Stages[0]
		last := resp.Stages[len(resp.Stages)-1]
		out.RequestID = last.RequestID
		out.SessionID = first.SessionID
		out.LeaseID = last.LeaseID
		out.DonorID = last.DonorID
		out.ReceiptID = last.ReceiptID
		out.Receipt = last.Receipt
		for _, st := range resp.Stages {
			if st.Labels != nil {
				out.Labels = st.Labels
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// chainPreparer sets a chain up before its message is sent.
type chainPreparer interface {
	PrepareChain(req sharedrequester.PlannedRequest) error
}

// handleSharedPrepare is told that a message is being typed, so that a chain
// can be ready when it is sent. It takes the chat's name and none of its text.
// The request it prepares for is a shared-chat that leaves the choices to the
// model's entry, as the app's does.
func (s *Server) handleSharedPrepare(w http.ResponseWriter, r *http.Request) {
	entry, found := s.entries[r.PathValue("id")]
	model, isPlanned := s.plannedChainModel(entry)
	preparer, can := s.sharedRequester.(chainPreparer)
	if !can || !s.sharedInference || !found || !isPlanned || entry.Manifest.Tokenizer == nil {
		writeError(w, http.StatusNotFound, "nothing to prepare for this model")
		return
	}
	if !s.store.Donation().SharedMode {
		writeError(w, http.StatusConflict, "Shared mode is not enabled")
		return
	}
	var req struct {
		Chat string `json:"chat"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || len(req.Chat) > maxChatName {
		writeError(w, http.StatusBadRequest, "bad prepare JSON")
		return
	}
	if err := preparer.PrepareChain(sharedrequester.PlannedRequest{
		Model: model, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
		MaxTokens: chainplan.MaxReplyTokens, DeadlineMs: sharedproto.MaxDeadlineMs,
		Sampling: *advisedSampling(entry.Sampling), Chat: req.Chat,
	}); err != nil {
		writeSharedRequestError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writePlannedChainError(w http.ResponseWriter, err error) {
	var noRoute *sharedrequester.NoRouteError
	switch {
	case errors.As(err, &noRoute), errors.Is(err, sharedrequester.ErrNoRoute):
		writeError(w, http.StatusBadRequest, "no eligible shared route")
	case errors.Is(err, sharedrequester.ErrSharedFull):
		writeError(w, http.StatusServiceUnavailable, "shared mode is full right now")
	case errors.Is(err, sharedrequester.ErrPartialReply):
		writeError(w, http.StatusBadGateway, "shared reply was interrupted")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "shared request timed out")
	default:
		writeSharedRequestError(w, err)
	}
}

func (s *Server) streamPlannedChainChat(w http.ResponseWriter, r *http.Request, entry catalog.Entry,
	model chainplan.Model, req sharedChatTextRequest, promptTokens []uint64,
	maxTokens, deadlineMs uint64, manifestSigned bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var writeMu sync.Mutex
	var writeErr error
	send := func(v any) bool {
		writeMu.Lock()
		defer writeMu.Unlock()
		if writeErr != nil {
			return false
		}
		b, err := json.Marshal(v)
		if err != nil {
			writeErr = err
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			writeErr = err
			return false
		}
		flusher.Flush()
		return true
	}
	failedWrite := func() bool {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeErr != nil
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	labels := s.routeLabelsFor(false, manifestSigned, false, rolecert.SpotCheckNone)
	if !send(map[string]any{"labels": labels}) {
		return
	}

	var mu sync.Mutex
	var allTokens []uint64
	sent := map[string]string{} // text sent so far, by event name
	waitingPos := 0
	connecting := false
	var decodeErr error
	flushDeltasLocked := func() {
		if decodeErr != nil || len(allTokens) == 0 {
			return
		}
		decoded, err := s.sharedTokenizer.DecodeReply(ctx, entry.Manifest, promptTokens, allTokens)
		if err != nil {
			decodeErr = err
			cancel()
			return
		}
		for _, part := range []struct{ event, text string }{{"thinking", decoded.Thinking}, {"delta", decoded.Text}} {
			delta, ok := strings.CutPrefix(part.text, sent[part.event])
			// Hold back a trailing replacement character: it can be the first
			// bytes of a character whose remaining bytes arrive with the next token.
			delta = strings.TrimRight(delta, "\uFFFD")
			if !ok || delta == "" {
				continue
			}
			if !send(map[string]string{part.event: delta}) {
				cancel()
				return
			}
			sent[part.event] += delta
		}
	}
	onTokens := func(tokens []uint64) {
		mu.Lock()
		defer mu.Unlock()
		if failedWrite() {
			cancel()
			return
		}
		allTokens = append(allTokens, tokens...)
		flushDeltasLocked()
	}
	onWait := func(position int) {
		mu.Lock()
		defer mu.Unlock()
		if position <= 0 || position == waitingPos || failedWrite() {
			return
		}
		waitingPos = position
		if !send(map[string]any{"waiting": map[string]int{"position": position}}) {
			cancel()
		}
	}
	onConnect := func() {
		mu.Lock()
		defer mu.Unlock()
		if connecting || failedWrite() {
			return
		}
		connecting = true
		if !send(map[string]any{"connecting": true}) {
			cancel()
		}
	}

	resp, err := s.sharedRequester.RequestPlannedChain(ctx, sharedrequester.PlannedRequest{
		Model: model, TemplateHash: entry.Manifest.Tokenizer.TemplateHash,
		PromptTokens: promptTokens, MaxTokens: maxTokens, DeadlineMs: deadlineMs,
		Sampling: *req.Sampling, Chat: req.Chat, OnTokens: onTokens, OnWait: onWait, OnConnect: onConnect,
	})
	mu.Lock()
	if err == nil && resp != nil && len(resp.OutputTokens) > len(allTokens) {
		allTokens = append([]uint64(nil), resp.OutputTokens...)
		flushDeltasLocked()
	}
	derr := decodeErr
	mu.Unlock()
	if err != nil {
		if failedWrite() || r.Context().Err() != nil {
			return
		}
		if derr != nil {
			send(streamErrorEvent{Error: "shared tokenizer failed", Code: "failed"})
			return
		}
		writePlannedStreamError(send, err)
		return
	}
	if resp == nil {
		send(streamErrorEvent{Error: "shared relay request failed", Code: "failed"})
		return
	}
	if derr != nil || failedWrite() {
		if derr != nil {
			send(streamErrorEvent{Error: "shared tokenizer failed", Code: "failed"})
		}
		return
	}
	done := map[string]any{"done": true, "projectServers": resp.MaintainerUsed()}
	if resp.Timing != nil {
		done["timing"] = resp.Timing
	}
	send(done)
}

func writePlannedStreamError(send func(any) bool, err error) {
	ev := streamErrorEvent{Error: "shared relay request failed", Code: "failed"}
	var noRoute *sharedrequester.NoRouteError
	var donor *sharedrequester.DonorError
	switch {
	case errors.As(err, &noRoute):
		ev.Code, ev.Needed, ev.Error = "no_route", max(1, noRoute.Needed), "not enough donors yet"
	case errors.Is(err, sharedrequester.ErrNoRoute):
		ev.Code, ev.Needed, ev.Error = "no_route", 1, "not enough donors yet"
	case errors.Is(err, sharedrequester.ErrSharedFull):
		ev.Code, ev.Error = "full", "Shared mode is full right now, try again soon"
	case errors.Is(err, sharedrequester.ErrPartialReply):
		ev.Code, ev.Error = "partial", "the reply stopped before it finished"
	case errors.Is(err, context.DeadlineExceeded):
		ev.Code, ev.Error = "failed", "shared request timed out"
	case errors.As(err, &donor):
		switch sharedrequester.FailureReason(err) {
		case "timeout":
			ev.Error = "A donor took too long to answer."
		case "declined":
			ev.Error = "A donor turned this chat away."
		case "link_lost", "relay_error":
			ev.Error = "The connection was lost."
		default:
			ev.Error = "A donor stopped working."
		}
	}
	send(ev)
}

// handleSharedCapacity returns the tracker's capacity, cached for 15 seconds.
func (s *Server) handleSharedCapacity(w http.ResponseWriter, r *http.Request) {
	if !s.sharedInference || s.sharedRequester == nil || len(s.sharedTrackers) == 0 {
		writeError(w, http.StatusNotFound, "shared capacity not enabled")
		return
	}
	s.capacityMu.Lock()
	if s.capacityOK && time.Since(s.capacityAt) < sharedCapacityTTL {
		c := s.capacity
		s.capacityMu.Unlock()
		writeJSON(w, http.StatusOK, c)
		return
	}
	s.capacityMu.Unlock()
	var best tracker.Capacity
	found := false
	for _, base := range s.trackerHealth.Order(s.sharedTrackers) {
		if found && s.trackerHealth.Down(base) {
			break
		}
		var c tracker.Capacity
		err := s.trackerHealth.Ask(r.Context(), base, s.sharedHTTP, func(ctx context.Context, cli *tracker.Client) (err error) {
			c, err = cli.Capacity(ctx)
			return err
		})
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			continue
		}
		if !found {
			best, found = c, true
		}
		// A tracker that has just started knows no donors yet.
		if c.Donors.Helping+c.Donors.Busy > 0 {
			best = c
			break
		}
	}
	if found {
		s.capacityMu.Lock()
		s.capacity, s.capacityAt, s.capacityOK = best, time.Now(), true
		s.capacityMu.Unlock()
		writeJSON(w, http.StatusOK, best)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	writeError(w, http.StatusBadGateway, "shared capacity unavailable")
}
