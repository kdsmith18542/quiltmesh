package governor

import (
	"testing"
	"time"
)

// "Share my downloads" is its own switch in both modes (06 #47): in Local
// mode it allows seeding and nothing else.
func TestShareDownloadsInLocalModeAllowsNetworkOnly(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	env := DefaultEnvelope()
	env.ShareDownloads = true
	env.Resources.Network.Enabled = true
	env.Resources.CPU.Enabled = true
	env.Resources.RAM.Enabled = true
	env.Resources.GPU.Enabled = true
	env.Resources.Disk.Enabled = true

	n := env.Normalized()
	if !n.Resources.Network.Enabled || n.Resources.CPU.Enabled || n.Resources.GPU.Enabled || n.Resources.RAM.Enabled || n.Resources.Disk.Enabled {
		t.Fatalf("Local mode keeps only network sharing: %+v", n.Resources)
	}

	g, err := New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := g.GrantLease(now)
	if err != nil {
		t.Fatalf("lease for sharing downloads: %v", err)
	}
	guards := GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true}
	if ok, reason := g.NetworkWorkAllowed(lease.ID, guards, now); !ok {
		t.Fatalf("network work denied: %s", reason)
	}
	for _, r := range []ResourceKind{ResourceCPU, ResourceGPU} {
		g.mu.Lock()
		reason, ok := g.resourceGateLocked(r, lease.ID, guards, now)
		g.mu.Unlock()
		if ok || reason != DenySharedModeOff {
			t.Fatalf("%v in Local mode: ok=%t reason=%s", r, ok, reason)
		}
	}
}

func TestEnablingShareDownloadsNeedsNativeApproval(t *testing.T) {
	cur := DefaultEnvelope()
	next := cur.Clone()
	next.ShareDownloads = true
	next.Resources.Network.Enabled = true
	if _, err := ApplyUIUpdate(cur, next); err == nil {
		t.Fatal("the webview switched sharing on without approval")
	}
}
