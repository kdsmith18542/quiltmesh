package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

// A donor between sessions is unlisted or busy for a moment. The request waits
// for its next session, and never sends the text twice.
func TestRequestEmbedSharedWaitsForABusyDonor(t *testing.T) {
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name    string
		steps   []string // what each tracker lookup leads to
		wantErr error
	}{
		{"unlisted, then busy, then free", []string{"none", "busy", "ok"}, nil},
		{"fails after the text was sent", []string{"fail", "ok"}, sharednode.ErrProtocol},
		{"never listed", []string{"none"}, ErrNoRoute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
			ts := httptest.NewTLSServer(relay.Handler())
			defer ts.Close()
			defer relay.Close()
			_, key, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			var lookups, runs atomic.Int32
			donor := func(step, session, ticket string) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
					RelayURL: ts.URL, RelayTicket: ticket, SessionID: session,
					Role: relaywire.RoleDonor, Mode: sharedflow.ModeWhole, HTTP: ts.Client(), Wait: 50 * time.Millisecond,
					IdentityKey: key,
				})
				if err != nil {
					return
				}
				defer peer.Close()
				cfg := sharednode.EmbedDonor{
					Manifest: manifest, TemplateHash: templateHash, OutputDim: 2, DonorKey: key,
					Execute: sharednode.EmbedExecutorFunc(func(context.Context, string, []uint64) ([]float32, error) {
						runs.Add(1)
						if step == "fail" {
							return nil, errors.New("engine failed")
						}
						return []float32{1, 0}, nil
					}),
				}
				if step == "busy" {
					cfg.Admit = func(*sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
						return nil, sharedproto.ErrCodeBusy
					}
				}
				_, _ = sharednode.ServeEmbedDonor(ctx, peer, cfg)
			}
			tr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n := int(lookups.Add(1))
				step := tc.steps[min(n, len(tc.steps))-1]
				resp := tracker.RouteResponse{}
				if step != "none" {
					now := time.Now().UTC()
					session, ticket := "session-embedretry-"+step, "relay-ticket-embedretry-"+step
					r := spotRoute(ts.URL, ticket, session, testNodeID(key), manifest, now)
					ann, err := tracker.SignRouteAnnounce(tracker.RouteHint{
						Manifest: r.Manifest, DonorID: r.DonorID, Stage: r.Stage,
						RelayURL: r.RelayURL, RelayTicket: r.RelayTicket, SessionID: r.SessionID,
						Loaded: true, MemoryBytes: r.MemoryBytes, ContextMax: r.ContextMax, MaxBatch: r.MaxBatch,
						RTTMs: r.RTTMs, BandwidthMbps: r.BandwidthMbps, LeaseExpiresMs: r.LeaseExpires.UnixMilli(), ExpiresAtMs: r.ExpiresAt.UnixMilli(),
					}, key, now)
					if err != nil {
						t.Error(err)
					}
					resp.Routes = []tracker.RouteAnnounceRequest{ann}
					go donor(step, session, ticket)
				}
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer tr.Close()

			svc := testService(t)
			svc.HTTP, svc.TrackerURLs = ts.Client(), []string{tr.URL}
			resp, err := svc.RequestEmbedShared(context.Background(), EmbedRequest{
				Manifest: manifest, TemplateHash: templateHash, Input: []uint64{1, 2},
				MaxContext: 512, OutputDim: 2, DeadlineMs: 20000,
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || errors.Is(err, sharednode.ErrNotStarted) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil || len(resp.Vector) != 2 || int(lookups.Load()) != len(tc.steps) {
				t.Fatalf("resp=%+v err=%v lookups=%d", resp, err, lookups.Load())
			}
			if runs.Load() > 1 {
				t.Fatalf("the text was run %d times", runs.Load())
			}
		})
	}
}
