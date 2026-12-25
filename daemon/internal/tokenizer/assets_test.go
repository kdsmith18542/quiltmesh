package tokenizer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func TestServiceTriesTheMirrorFirst(t *testing.T) {
	body := []byte("asset")
	sum := sha256.Sum256(body)
	id := hex.EncodeToString(sum[:])
	for _, mirrored := range []bool{true, false} {
		var asked []string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.URL.Path)
			if r.URL.Path == "/m/"+id && !mirrored {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		}))
		svc, err := NewService(Config{CacheDir: t.TempDir(), HTTP: srv.Client(), MirrorBase: srv.URL + "/",
			AllowHost: func(string) bool { return false }})
		if err != nil {
			t.Fatal(err)
		}
		f := manifest.File{Path: "a", Size: uint64(len(body)), SHA256: id, Sources: []string{srv.URL + "/source", srv.URL + "/m/" + id}}
		if _, err := svc.fetchAsset(context.Background(), f); err != nil {
			t.Fatal(err)
		}
		want := []string{"/m/" + id}
		if !mirrored {
			want = append(want, "/source")
		}
		if !slices.Equal(asked, want) {
			t.Fatalf("mirrored=%v: asked %v, want %v", mirrored, asked, want)
		}
		srv.Close()
	}
	if _, err := NewService(Config{CacheDir: t.TempDir(), MirrorBase: "http://mirror.example"}); err == nil {
		t.Fatal("accepted a mirror without https")
	}
}
