package api

import (
	"context"
	"encoding/json"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

type canaryExecutor struct {
	reply string
}

func (e *canaryExecutor) Chat(_ context.Context, _, _ string, _ []infer.Message, _ *catalog.Sampling, _ infer.Notices, onDelta func(string) error) error {
	return onDelta(e.reply)
}

func (e *canaryExecutor) Embed(_ context.Context, req infer.EmbedRequest) (*infer.EmbedResult, error) {
	return &infer.EmbedResult{Dim: 1, Pooling: req.Pooling, Vectors: [][]float32{{0.1}}}, nil
}

func TestChatPromptAndReplyNeverPersistedOrLogged(t *testing.T) {
	env := setup(t)
	const promptCanary = "QM-CANARY-PROMPT-91b7e3a5"
	const replyCanary = "QM-CANARY-REPLY-7c42d9f0"
	env.srv.executor = &canaryExecutor{reply: replyCanary}

	modelPath := filepath.Join(env.dir, "model.gguf")
	if err := os.WriteFile(modelPath, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{
		ID: "qwen3-0.6b-q8", Path: modelPath, Size: 11, SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}

	var logBuf strings.Builder
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldOut)

	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "user", "content": promptCanary}},
	})
	w := request(env.srv.Handler(), "POST", "/api/models/qwen3-0.6b-q8/chat", string(body))
	if w.Code != 200 {
		t.Fatalf("chat status = %d body=%s", w.Code, w.Body)
	}
	// The local chat UI is supposed to display the answer; only the
	// response stream may contain it.
	if !strings.Contains(w.Body.String(), replyCanary) {
		t.Fatalf("chat stream missing expected reply: %s", w.Body)
	}

	// Error path: invalid role with prompt canary must not echo or persist it.
	badBody, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "invalid", "content": promptCanary}},
	})
	w = request(env.srv.Handler(), "POST", "/api/models/qwen3-0.6b-q8/chat", string(badBody))
	if w.Code != 400 {
		t.Fatalf("invalid chat status = %d body=%s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), promptCanary) {
		t.Fatalf("error response leaked prompt canary: %s", w.Body)
	}

	if strings.Contains(logBuf.String(), "QM-CANARY") {
		t.Fatalf("chat content appeared in logs: %q", logBuf.String())
	}
	err := filepath.WalkDir(env.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "QM-CANARY") {
			t.Fatalf("chat content persisted in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
