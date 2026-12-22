package stagelink

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

// A transfer far larger than the relay mailbox must arrive whole: the link
// relies on the endpoint's back-pressure retries and its own reordering.
func TestPumpThroughRelay(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	as, bs := sessions(t)
	endpoint := func(role relaywire.Role) *sharednet.Endpoint {
		ep, err := sharednet.NewEndpoint(sharednet.EndpointConfig{
			RelayURL: ts.URL, RelayTicket: "stagelink-ticket", SessionID: "stagelink-test-1",
			Role: role, HTTP: ts.Client(), Wait: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		return ep
	}
	a := start(t, endpoint(relaywire.RoleRequester), as, Options{MaxFrame: 4096})
	b := start(t, endpoint(relaywire.RoleDonor), bs, Options{MaxFrame: 4096})

	want := make([]byte, 2<<20)
	if _, err := rand.Read(want); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = a.app.Write(want) }()
	got := make([]byte, len(want))
	_ = b.app.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadFull(b.app, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("bytes differ after the relay")
	}
	a.app.Close()
	if err := wait(t, a); err != nil {
		t.Errorf("closing side: %v", err)
	}
	if err := wait(t, b); err != nil {
		t.Errorf("peer side: %v", err)
	}
}
