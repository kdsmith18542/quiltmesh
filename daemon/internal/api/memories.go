package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/memory"
)

// memoryEmbedModel picks memories by meaning when the user has downloaded it.
const memoryEmbedModel = "nomic-embed-text-v1.5-q4km"

// maxPickQuery is how many characters of a message pick its memories.
const maxPickQuery = 1000

func (s *Server) memoryReady(w http.ResponseWriter) bool {
	if s.memory == nil {
		writeError(w, http.StatusNotFound, "memory is not available")
		return false
	}
	return true
}

// writeMemoryError never includes a memory's text or path.
func writeMemoryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, memory.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, memory.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, memory.ErrFull), errors.Is(err, memory.ErrOff):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "could not read or save memories")
	}
}

func decodeMemoryBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad memory JSON")
		return false
	}
	return true
}

func (s *Server) handleMemoriesGet(w http.ResponseWriter, _ *http.Request) {
	if !s.memoryReady(w) {
		return
	}
	list, err := s.memory.List()
	if err != nil {
		writeMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": s.memory.Enabled(), "folder": s.memory.Dir(), "memories": list})
}

func (s *Server) handleMemoriesPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !s.memoryReady(w) || !decodeMemoryBody(w, r, 1<<10, &req) {
		return
	}
	if req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "bad memory JSON")
		return
	}
	if err := s.memory.SetEnabled(*req.Enabled); err != nil {
		writeMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"enabled": *req.Enabled})
}

type memoryTextRequest struct {
	Text string `json:"text"`
}

func (s *Server) handleMemoryAdd(w http.ResponseWriter, r *http.Request) {
	var req memoryTextRequest
	if !s.memoryReady(w) || !decodeMemoryBody(w, r, 16<<10, &req) {
		return
	}
	m, err := s.memory.Add(req.Text)
	if err != nil {
		writeMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleMemoryUpdate(w http.ResponseWriter, r *http.Request) {
	var req memoryTextRequest
	if !s.memoryReady(w) || !decodeMemoryBody(w, r, 16<<10, &req) {
		return
	}
	m, err := s.memory.Update(r.PathValue("id"), req.Text)
	if err != nil {
		writeMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleMemoryDelete(w http.ResponseWriter, r *http.Request) {
	if !s.memoryReady(w) {
		return
	}
	if err := s.memory.Delete(r.PathValue("id")); err != nil {
		writeMemoryError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMemoryPick(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string   `json:"message"`
		Skip    []string `json:"skip"`
	}
	if !s.memoryReady(w) || !decodeMemoryBody(w, r, 1<<20, &req) {
		return
	}
	message := []rune(req.Message)
	list, err := s.memory.Pick(r.Context(), string(message[:min(len(message), maxPickQuery)]), req.Skip, s.memoryEmbedder())
	if err != nil {
		writeMemoryError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memories": list})
}

// memoryEmbedder runs the downloaded embedding model on this device, or is nil
// without one. It never uses a Shared mode donor.
func (s *Server) memoryEmbedder() memory.Embedder {
	entry, ok := s.entries[memoryEmbedModel]
	if !ok || s.executor == nil {
		return nil
	}
	local, ok := s.store.LocalModel(memoryEmbedModel)
	if !ok {
		return nil
	}
	if _, err := os.Stat(local.Path); err != nil {
		return nil
	}
	info := entry.Manifest.Model
	return func(ctx context.Context, query bool, texts []string) ([][]float32, error) {
		// The model was trained with these labels.
		label := "search_document: "
		if query {
			label = "search_query: "
		}
		if err := s.validateLocalModel(local.Path); err != nil {
			return nil, fmt.Errorf("model failed GGUF validation: %w", err)
		}
		in := make([]string, len(texts))
		for i, t := range texts {
			in[i] = label + t
		}
		res, err := s.executor.Embed(ctx, infer.EmbedRequest{ModelID: memoryEmbedModel, ModelPath: local.Path,
			Texts: in, Pooling: info.Pooling, MaxSeqLen: info.MaxSeqLen, Truncate: true, Normalize: info.Normalize})
		if err != nil {
			return nil, err
		}
		return res.Vectors, nil
	}
}
