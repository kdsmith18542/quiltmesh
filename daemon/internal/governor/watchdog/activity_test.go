package watchdog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

func TestWatchdogActivityLogTransitionsKillsAndClient(t *testing.T) {
	sampler := &monitorSampler{samples: []hardware.GPUSample{
		{Available: true, Source: "fake-gpu", ProcessesKnown: true, VRAMUsedBytes: 512 << 20,
			Processes: []hardware.GPUProcessUsage{{PID: 4242, VRAMBytes: 512 << 20}}},
		{Available: true, Source: "fake-gpu", ProcessesKnown: true, VRAMUsedBytes: 1200 << 20,
			Processes: []hardware.GPUProcessUsage{{PID: 4242, VRAMBytes: 1200 << 20}}},
	}}
	var killMu sync.Mutex
	var killed []int
	store, err := OpenEnvelopeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GPUSampler:  sampler,
		KillProcess: func(pid int) error {
			killMu.Lock()
			killed = append(killed, pid)
			killMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	auth := map[string]string{"Authorization": "Bearer api-secret"}
	if resp, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/activity", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated activity status = %d", resp.StatusCode)
	}
	if resp, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/activity?limit=0", nil, auth); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad activity limit status = %d", resp.StatusCode)
	}

	client, err := NewClient(ClientConfig{URL: ts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	env := sharedEnvelope()
	env.Resources.GPU.Enabled = true
	env.Resources.GPU.VRAMBytes = 1 << 30
	if _, err := client.UpdateNative(env, "native-secret"); err != nil {
		t.Fatal(err)
	}
	if evs, err := client.Activity(20); err != nil || len(evs) == 0 ||
		evs[0].Kind != "governor" || evs[0].Outcome != "updated" || evs[0].Reason != "native" {
		t.Fatalf("envelope activity = %+v err=%v", evs, err)
	}

	// Repeated foreground guard reports log once; returning to valid guards
	// logs a resume transition.
	fg := validGuards()
	fg.Foreground = true
	for i := 0; i < 3; i++ {
		if err := client.ReportGuards(fg); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.ReportGuards(validGuards()); err != nil {
		t.Fatal(err)
	}
	events, err := client.Activity(50)
	if err != nil {
		t.Fatal(err)
	}
	paused, resumed := 0, 0
	for _, ev := range events {
		if ev.Kind == "guard" && ev.Outcome == "paused" && ev.Reason == "foreground" {
			paused++
		}
		if ev.Kind == "guard" && ev.Outcome == "resumed" {
			resumed++
		}
	}
	if paused != 1 || resumed != 1 {
		t.Fatalf("guard transitions paused=%d resumed=%d events=%+v", paused, resumed, events)
	}

	// A monitor VRAM kill logs a metadata-only resource event without the PID.
	lease, err := client.GrantLease(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.TrackProcess(lease.ID, 4242); err != nil {
		t.Fatal(err)
	}
	srv.Monitor().Sample(context.Background())
	snap := srv.Monitor().Sample(context.Background())
	if snap.KillCount != 1 {
		t.Fatalf("monitor did not kill over-cap process: %+v", snap)
	}
	killMu.Lock()
	if len(killed) != 1 || killed[0] != 4242 {
		killMu.Unlock()
		t.Fatalf("killed = %v", killed)
	}
	killMu.Unlock()
	events, err = client.Activity(1)
	if err != nil || len(events) != 1 {
		t.Fatalf("latest activity = %+v err=%v", events, err)
	}
	if events[0].Kind != "resource" || events[0].Outcome != "killed" ||
		events[0].Reason != string(governor.DenyVRAMExceeded) || events[0].Bytes != 1200<<20 {
		t.Fatalf("kill activity = %+v", events[0])
	}

	raw, err := os.ReadFile(filepath.Join(filepath.Dir(store.Path()), "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "4242") {
		t.Fatalf("activity log leaked PID: %s", raw)
	}
	if info, err := os.Stat(filepath.Join(filepath.Dir(store.Path()), "activity.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("watchdog activity file mode = %v err=%v", info.Mode().Perm(), err)
	}
	// Events reload from disk across a watchdog restart.
	reopened, err := NewServer(ServerConfig{
		Store: store, APIToken: "api2", NativeToken: "native-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	evs := reopened.activity.List(50)
	if len(evs) < 4 || evs[0].Kind != "resource" {
		t.Fatalf("reopened activity = %+v", evs)
	}
	if _, err := client.UpdateNative(env, "wrong"); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("wrong native token error = %v", err)
	}
	if evs, err := client.Activity(5); err != nil || len(evs) == 0 || evs[0].Kind != "resource" {
		t.Fatalf("client activity after rejected update = %+v err=%v", evs, err)
	}
	var decoded activity.Event
	rawOne, _ := json.Marshal(events[0])
	if err := json.Unmarshal(rawOne, &decoded); err != nil || decoded.Kind != "resource" {
		t.Fatalf("event roundtrip = %+v err=%v", decoded, err)
	}
}
