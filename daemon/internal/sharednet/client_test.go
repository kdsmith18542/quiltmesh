package sharednet

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The relay client must speak HTTP/2: over HTTP/1.1 each long-poll and post
// has its own TCP connection, which the kernel slows down again after every
// short idle, adding round trips to each token.
func TestDefaultTLSClientUsesHTTP2(t *testing.T) {
	relay := NewRelay(RelayConfig{})
	ts := httptest.NewUnstartedServer(relay.Handler())
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	defer relay.Close()
	client := DefaultTLSClient()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	resp, err := client.Get(ts.URL + RelayPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("relay client spoke %s, want HTTP/2", resp.Proto)
	}
}
