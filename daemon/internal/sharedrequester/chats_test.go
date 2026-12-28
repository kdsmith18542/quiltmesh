package sharedrequester

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

// askChat runs one reply for a chat and returns what the donors were offered.
func askChat(t *testing.T, svc *Service, chat string, caps ...string) (*plannedHarness, *plannedTracker) {
	t.Helper()
	h := newPlannedHarness(t, 2, nil)
	if svc != nil {
		h.svc.chats.chats = svc.chats.chats
	}
	h.caps = caps
	now := time.Now().UTC()
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "0123456789abcdef0123456789abcdef",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	if _, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{11, 22}, MaxTokens: 16, DeadlineMs: 30000, Chat: chat,
	}); err != nil {
		t.Fatal(err)
	}
	for i, err := range h.wait() {
		if err != nil {
			t.Fatalf("donor %d: %v", i, err)
		}
	}
	return h, tr
}

func TestAChatKeepsItsKeyAndDonors(t *testing.T) {
	const warm = "cpu-small:warm"
	first, tr := askChat(t, nil, "chat", warm, warm)
	key := first.offers[0].ChatKey
	if !first.offers[0].Keep || !first.offers[1].Keep || len(key) != 32 || first.offers[1].ChatKey != nil {
		t.Fatalf("offers %+v, %+v", first.offers[0], first.offers[1])
	}
	if tr.chainCalls[0].Again != "" {
		t.Errorf("a new chat asked for %q", tr.chainCalls[0].Again)
	}
	next, tr := askChat(t, first.svc, "chat", warm, warm)
	if !slices.Equal(next.offers[0].ChatKey, key) {
		t.Error("the chat's key changed")
	}
	if want := fmt.Sprintf("%s:0-4,%s:4-8", first.routes[0].DonorID, first.routes[1].DonorID); tr.chainCalls[0].Again != want {
		t.Errorf("asked for %q, want %q", tr.chainCalls[0].Again, want)
	}
	other, tr := askChat(t, first.svc, "other", warm, warm)
	if slices.Equal(other.offers[0].ChatKey, key) || tr.chainCalls[0].Again != "" {
		t.Error("another chat shares the key or the donors")
	}
}

func TestAChatIsKeptOnlyIfEveryDonorCan(t *testing.T) {
	for name, c := range map[string]struct {
		chat string
		caps []string
	}{
		"an older donor": {"chat", []string{"cpu-small:warm", "cpu-small"}},
		"no chat named":  {"", []string{"cpu-small:warm", "cpu-small:warm"}},
	} {
		h, _ := askChat(t, nil, c.chat, c.caps...)
		for i, offer := range h.offers {
			if offer.Keep || offer.ChatKey != nil {
				t.Errorf("%s: donor %d was offered %+v", name, i, offer)
			}
		}
	}
}

func TestChatsAreForgotten(t *testing.T) {
	var c warmChats
	now := time.Now()
	key, _ := c.open("a", now)
	c.ran("a", []chainplan.Stage{{DonorID: "d"}}, now)
	held := c.chats["a"].key
	if again, stages := c.open("a", now.Add(chatIdle)); !slices.Equal(again, key) || len(stages) != 1 {
		t.Error("forgotten too early")
	}
	if again, stages := c.open("a", now.Add(3*chatIdle)); slices.Equal(again, key) || stages != nil {
		t.Error("remembered after the limit")
	}
	if !slices.Equal(held, make([]byte, len(held))) {
		t.Error("the old key was left in memory")
	}
	for i := range 2 * maxChats {
		c.open(fmt.Sprint(i), now.Add(time.Duration(i)))
	}
	if len(c.chats) != maxChats {
		t.Errorf("%d chats", len(c.chats))
	}
}
