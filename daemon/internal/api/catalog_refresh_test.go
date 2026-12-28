package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func TestCatalogRefreshEndpoint(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	newServer := func(refresh func(context.Context) (catalog.RefreshResult, error)) http.Handler {
		srv, err := New(Config{
			Store: st, Token: "test-token", AllowedHosts: []string{"127.0.0.1:8791"},
			RefreshCatalog: refresh,
		})
		if err != nil {
			t.Fatal(err)
		}
		return srv.Handler()
	}
	h := newServer(func(context.Context) (catalog.RefreshResult, error) {
		return catalog.RefreshResult{Updated: true, Serial: 7, Entries: 13}, nil
	})
	res := request(h, "POST", "/api/catalog/refresh", "")
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
	}
	var out catalog.RefreshResult
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Updated || out.Serial != 7 || out.Entries != 13 {
		t.Fatalf("response = %+v", out)
	}
	if res := request(newServer(func(context.Context) (catalog.RefreshResult, error) {
		return catalog.RefreshResult{}, catalog.ErrCatalogueDisabled
	}), "POST", "/api/catalog/refresh", ""); res.Code != http.StatusOK || !json.Valid(res.Body.Bytes()) {
		t.Fatalf("disabled status=%d body=%s", res.Code, res.Body.String())
	}
	if res := request(newServer(nil), "POST", "/api/catalog/refresh", ""); res.Code != http.StatusNotFound {
		t.Fatalf("nil refresher status = %d", res.Code)
	}
	// The route is behind the daemon bearertoken.
	req := httptest.NewRequest("POST", "/api/catalog/refresh", nil)
	req.Host = "127.0.0.1:8791"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", w.Code)
	}
}
