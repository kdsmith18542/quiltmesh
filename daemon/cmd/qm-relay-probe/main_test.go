package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

func days(n float64) func(context.Context, string) (float64, error) {
	return func(context.Context, string) (float64, error) { return n, nil }
}

func runProbe(t *testing.T, relayURL string, d deps, extra ...string) (int, Result) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"-relay", relayURL, "-timeout", "5s"}, extra...), &out, &errOut, d)
	var res Result
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("output is not one JSON line: %q", out.String())
		}
	}
	return code, res
}

func newRelayServer(t *testing.T) *httptest.Server {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{})
	srv := httptest.NewTLSServer(relay.Handler())
	t.Cleanup(func() { srv.Close(); relay.Close() })
	return srv
}

func TestProbeRoundTripsThroughRelay(t *testing.T) {
	srv := newRelayServer(t)
	code, res := runProbe(t, srv.URL, deps{client: srv.Client(), certDays: days(60), now: time.Now})
	if code != 0 || !res.OK {
		t.Fatalf("code=%d res=%+v", code, res)
	}
	if res.CertDaysLeft != 60 || res.Error != "" {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestProbeFailsWhenCertificateNearExpiry(t *testing.T) {
	srv := newRelayServer(t)
	code, res := runProbe(t, srv.URL, deps{client: srv.Client(), certDays: days(3), now: time.Now}, "-min-cert-days", "14")
	if code != 1 || res.OK || !strings.Contains(res.Error, "expires in 3.0 days") {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestProbeFailsWhenTLSCheckFails(t *testing.T) {
	srv := newRelayServer(t)
	bad := func(context.Context, string) (float64, error) {
		return 0, errors.New("x509: certificate signed by unknown authority")
	}
	code, res := runProbe(t, srv.URL, deps{client: srv.Client(), certDays: bad, now: time.Now})
	if code != 1 || res.OK || !strings.HasPrefix(res.Error, "tls:") {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestProbeFailsWhenRelayDown(t *testing.T) {
	srv := newRelayServer(t)
	client := srv.Client()
	url := srv.URL
	srv.Close()
	code, res := runProbe(t, url, deps{client: client, certDays: days(60), now: time.Now})
	if code != 1 || res.OK || !strings.Contains(res.Error, "requester to donor") {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestProbeFailsWhenFrameAltered(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{})
	defer relay.Close()
	inner := relay.Handler()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			body[0] ^= 0xff
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	code, res := runProbe(t, srv.URL, deps{client: srv.Client(), certDays: days(60), now: time.Now})
	if code != 1 || res.OK || !strings.Contains(res.Error, "frame changed in transit") {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestProbeRejectsNonHTTPSRelay(t *testing.T) {
	code, res := runProbe(t, "http://relay.example", deps{client: http.DefaultClient, certDays: days(60), now: time.Now})
	if code != 1 || res.OK || !strings.Contains(res.Error, "https") {
		t.Fatalf("code=%d res=%+v", code, res)
	}
}

func TestUsageErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut, deps{}); code != 2 || out.Len() != 0 {
		t.Fatalf("missing -relay: code=%d out=%q", code, out.String())
	}
}

func TestLeafDays(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	got, err := leafDays([]*x509.Certificate{{NotAfter: now.Add(48 * time.Hour)}}, now)
	if err != nil || got != 2 {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := leafDays(nil, now); err == nil {
		t.Fatal("empty chain accepted")
	}
}
