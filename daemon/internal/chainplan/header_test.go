package chainplan

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"lukechampine.com/blake3"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// TestShapesMatchModelHeaders compares every shared model's hand-entered Shape
// with the header of its model file. A wrong shape makes donors reserve too
// little memory, or keeps out donors that have enough.
//
// Only the header tile is fetched, and checked against its pinned hash, so the
// test needs the network. It runs when QM_TEST_MODEL_HEADERS is set; the
// tokenizer-assets workflow sets it.
func TestShapesMatchModelHeaders(t *testing.T) {
	if os.Getenv("QM_TEST_MODEL_HEADERS") == "" {
		t.Skip("QM_TEST_MODEL_HEADERS not set")
	}
	models, err := Models()
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range models {
		shape := enabled[i].shape
		t.Run(m.ID, func(t *testing.T) {
			e, _ := catalog.Get(m.ID)
			f := fetchHeader(t, e.Manifest)
			if f.NextNPredictLayers != uint64(shape.NextToken) {
				t.Errorf("NextToken = %d, header says %d", shape.NextToken, f.NextNPredictLayers)
			}
			if got := uint64(m.Layers + shape.NextToken); f.BlockCount != got {
				t.Errorf("%d blocks from tiles, header says %d", got, f.BlockCount)
			}
			// Keys and values, 2 bytes each, as in RunCost.
			if got := f.BlockCount * 2 * shape.KVHeads * shape.KVHeadDim * 2; f.ContextTokenBytes != got {
				t.Errorf("KV cache is %d bytes a token, header says %d", got, f.ContextTokenBytes)
			}
			if f.ContextLength < ContextTokens {
				t.Errorf("made for %d tokens, Shared chats use %d", f.ContextLength, ContextTokens)
			}
			if l := shape.Loop; l != nil {
				if f.LoopStart != uint64(l.Start) || f.LoopEnd != uint64(l.End) || f.LoopCount != uint64(l.Count) {
					t.Errorf("loop = [%d, %d) x %d, header says [%d, %d) x %d",
						l.Start, l.End, l.Count, f.LoopStart, f.LoopEnd, f.LoopCount)
				}
			} else if f.LoopCount != 0 || f.LoopStart != 0 || f.LoopEnd != 0 {
				t.Errorf("shape has no loop, header says [%d, %d) x %d", f.LoopStart, f.LoopEnd, f.LoopCount)
			}
			if shape.Table == nil {
				return
			}
			for _, tensor := range f.Tensors {
				if tensor.Name == shape.Table.Tensor {
					if tensor.Bytes > m.TableBytes {
						t.Errorf("table is %d bytes, only %d are costed", tensor.Bytes, m.TableBytes)
					}
					return
				}
			}
			t.Errorf("no tensor %q in the file", shape.Table.Tensor)
		})
	}
}

// fetchHeader reads a model's header tile from the first pinned source that
// serves it and parses it.
func fetchHeader(t *testing.T, m manifest.Manifest) *gguf.File {
	t.Helper()
	for _, tile := range m.Tiles {
		if tile.Role != "header" {
			continue
		}
		file := m.Files[tile.File]
		for _, src := range file.Sources {
			b, err := fetchRange(src, tile.Offset, tile.Length)
			if err != nil {
				t.Logf("%s: %v", src, err)
				continue
			}
			if got := fmt.Sprintf("tile:%x", blake3.Sum256(b)); got != tile.ID {
				t.Fatalf("%s: header is %s, want %s", src, got, tile.ID)
			}
			// Parse stops at the end of the header, so the rest is not needed.
			f, err := gguf.Parse(bytes.NewReader(b), file.Size)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		t.Fatal("no source served the header")
	}
	t.Fatal("no header tile")
	return nil
}

func fetchRange(url string, offset, length uint64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("status %s, want a partial reply", resp.Status)
	}
	b := make([]byte, length)
	_, err = io.ReadFull(resp.Body, b)
	return b, err
}
