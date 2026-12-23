package store

import (
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

func TestShareDownloadsSurvivesLocalMode(t *testing.T) {
	settings := DefaultDonation()
	settings.Seeding = true
	env := EnvelopeFromDonation(settings, MonthlyUploadLimitBytes)
	if env.SharedMode || !env.Resources.Network.Enabled {
		t.Fatalf("envelope = shared %t network %t, want Local with sharing", env.SharedMode, env.Resources.Network.Enabled)
	}
	back := DonationFromEnvelope(env, true)
	if !back.Seeding || back.SharedMode || !back.Paused {
		t.Fatalf("projection = %+v, want Local, sharing, paused", back)
	}
}

// Leaving Shared mode stops all serving, even if the caller still says to
// share; sharing downloads in Local mode is a separate, approved switch.
func TestLeavingSharedModeStopsSharing(t *testing.T) {
	cur := governor.DefaultEnvelope()
	cur.SharedMode = true
	cur.ShareDownloads = true
	cur.Resources.Network.Enabled = true
	next := DonationFromEnvelope(cur, false)
	next.SharedMode = false
	out, err := EnvelopeForDonationUpdate(cur, next)
	if err != nil {
		t.Fatal(err)
	}
	if out.ShareDownloads || out.Resources.Network.Enabled || out.Active() {
		t.Fatalf("still sharing after leaving Shared mode: %+v", out)
	}
}
