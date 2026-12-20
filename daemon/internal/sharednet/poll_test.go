package sharednet

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func TestPeerPollMessageDoesNotWait(t *testing.T) {
	relay := NewRelay(RelayConfig{MaxWait: 3 * time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	req, donor := openPeerPair(t, ts.URL, ts.Client(), sharedflow.ModeWhole)
	defer req.Close()
	defer donor.Close()
	start := time.Now()
	msg, err := donor.PollMessage(context.Background())
	if err != nil || msg != nil {
		t.Fatalf("empty poll = %+v, %v; want nil, nil", msg, err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("empty poll waited %v", took)
	}
	offer := &sharedproto.Message{Type: sharedproto.TypeGenOffer, Man: netManifest, Req: netReq, MaxTokens: 32,
		MaxContext: 1024, DeadlineMs: 1000, Session: netSession, RelayTicket: netTicket}
	if err := req.SendMessage(context.Background(), offer); err != nil {
		t.Fatal(err)
	}
	msg, err = donor.PollMessage(context.Background())
	if err != nil || msg == nil || msg.Type != sharedproto.TypeGenOffer {
		t.Fatalf("poll with a queued frame = %+v, %v", msg, err)
	}
}
