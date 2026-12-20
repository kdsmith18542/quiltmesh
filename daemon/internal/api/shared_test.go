package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
)

type fakeSharedRequester struct {
	req  sharedrequester.Request
	resp *sharedrequester.Response
	err  error
}

func (f *fakeSharedRequester) RequestShared(_ context.Context, req sharedrequester.Request) (*sharedrequester.Response, error) {
	f.req = req
	return f.resp, f.err
}

func TestSharedChatAPIGateAndValidation(t *testing.T) {
	env := setup(t)
	fake := &fakeSharedRequester{resp: &sharedrequester.Response{Manifest: "man:test", OutputTokens: []uint64{1, 2}}}
	env.srv.sharedRequester = fake
	h := env.srv.Handler()
	body := `{"manifest":"man:test","templateHash":"sha256:test","promptTokens":[1],"routes":[]}`
	// Local mode refuses Shared requester API until Shared mode is explicitly enabled.
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusConflict {
		t.Fatalf("local shared API = %d %s", w.Code, w.Body)
	}
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"manifest":1}`, `{"manifest":"x","extra":1}`, `{"manifest":"x"}{}`} {
		if w := request(h, http.MethodPost, "/api/shared/chat", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("bad shared body %q = %d %s", bad, w.Code, w.Body)
		}
	}
	w := request(h, http.MethodPost, "/api/shared/chat", body)
	if w.Code != http.StatusOK || fake.req.Manifest != "man:test" || len(fake.req.PromptTokens) != 1 {
		t.Fatalf("shared API = %d %s req=%+v", w.Code, w.Body, fake.req)
	}
	var resp sharedrequester.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.OutputTokens) != 2 {
		t.Fatalf("shared response = %+v err=%v", resp, err)
	}
	fake.resp = nil
	fake.err = sharedrequester.ErrReceiptRejected
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusConflict {
		t.Fatalf("receipt rejected shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharedrequester.ErrNoRoute
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadRequest {
		t.Fatalf("no route shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharednode.ErrInvalidConfig
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid config shared API = %d %s", w.Code, w.Body)
	}
	fake.err = context.DeadlineExceeded
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharedrequester.ErrDiscoveryUnavailable
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadGateway {
		t.Fatalf("discovery unavailable shared API = %d %s", w.Code, w.Body)
	}
	env.srv.sharedRequester = nil
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusNotFound {
		t.Fatalf("disabled shared API = %d", w.Code)
	}
}
