package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"runtime"
)

func TestOpenAndPersist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("state dir mode = %v err=%v", st, err)
		}
	}
	m := LocalModel{ID: "test-model", Path: "/tmp/file.gguf", Size: 42, SHA256: "abc"}
	if err := s.MarkDownloaded(m); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.LocalModel("test-model"); !ok || got.Size != 42 {
		t.Fatalf("local model = %+v ok=%v", got, ok)
	}
	// reopen
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s2.LocalModel("test-model"); !ok || got.SHA256 != "abc" {
		t.Fatalf("persisted model = %+v ok=%v", got, ok)
	}
	if err := s2.RemoveLocal("test-model"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.LocalModel("test-model"); ok {
		t.Fatal("model still present after remove")
	}
}

func TestDonationCannotRaiseCaps(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	cur := s.Donation()
	if cur.SharedMode || cur.Seeding || cur.UploadCapPct != 10 || cur.DownCapPct != 50 || cur.UploadCapBytes != MonthlyUploadLimitBytes || cur.DiskCapGb != 50 {
		t.Fatalf("unexpected defaults: %+v", cur)
	}
	// UI path cannot enable Shared mode/seeding from Local.
	uiEnable := cur
	uiEnable.SharedMode = true
	uiEnable.Seeding = true
	uiEnable.UploadCapPct = 5
	if _, err := s.UpdateDonation(uiEnable); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI enable error = %v, want ErrCapRaise/native", err)
	}
	if got := s.GovernorEnvelope(); got.SharedMode || got.Resources.Network.Enabled {
		t.Fatalf("rejected UI enable changed persisted envelope: %+v", got)
	}

	// The native-gated path can enable Shared mode and seeding.
	env := s.GovernorEnvelope()
	env.SharedMode = true
	env.Resources.Network.Enabled = true
	if _, err := s.UpdateGovernorEnvelopeNative(env); err != nil {
		t.Fatalf("native enable failed: %v", err)
	}
	got := s.Donation()
	if !got.SharedMode || !got.Seeding {
		t.Fatalf("native enable projection = %+v", got)
	}

	// UI can now lower caps independently for upload and download.
	lower := got
	lower.UploadCapPct = 5
	lower.DownCapPct = 4
	got, err = s.UpdateDonation(lower)
	if err != nil || got.UploadCapPct != 5 || got.DownCapPct != 4 || !got.Seeding {
		t.Fatalf("lowering failed: %+v err=%v", got, err)
	}
	if env := s.GovernorEnvelope(); env.Resources.Network.UpPct != 5 || env.Resources.Network.DownPct != 4 {
		t.Fatalf("lower caps not persisted in envelope: %+v", env)
	}
	// Raising either direction via UI fails closed.
	raise := got
	raise.UploadCapPct = 10
	if _, err := s.UpdateDonation(raise); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("raise upload cap error = %v", err)
	}
	raiseDown := got
	raiseDown.DownCapPct = 10
	if _, err := s.UpdateDonation(raiseDown); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("raise download cap error = %v", err)
	}
	bad := got
	bad.UploadCapPct = 11
	if _, err := s.UpdateDonation(bad); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("above ceiling error = %v", err)
	}
	badDown := got
	badDown.DownCapPct = 11
	if _, err := s.UpdateDonation(badDown); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("above download ceiling error = %v", err)
	}
	// UI cannot enable CPU/GPU/storage-cache resources either.
	for name, mut := range map[string]func(*DonationSettings){
		"cpu":          func(d *DonationSettings) { d.CPU = true },
		"gpu":          func(d *DonationSettings) { d.GPU = true },
		"storageCache": func(d *DonationSettings) { d.StorageCache = true },
	} {
		future := got
		mut(&future)
		if _, err := s.UpdateDonation(future); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
			t.Fatalf("UI enable %s error = %v", name, err)
		}
	}
	// UI cannot weaken guards.
	weaken := got
	weaken.IdleOnly = false
	if _, err := s.UpdateDonation(weaken); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("weaken idleOnly error = %v", err)
	}
	// Native approval can allow sharing while the PC is in use; the UI can
	// take that back, which restores the pause on input too.
	always := s.GovernorEnvelope()
	always.Guards.IdleOnly, always.Guards.ForegroundEvict = false, false
	if _, err := s.UpdateGovernorEnvelopeNative(always); err != nil {
		t.Fatalf("native always share failed: %v", err)
	}
	if s.Donation().IdleOnly {
		t.Fatal("always share not shown in settings")
	}
	if _, err := s.UpdateDonation(got); err != nil {
		t.Fatalf("back to idle only: %v", err)
	}
	if g := s.GovernorEnvelope().Guards; !g.IdleOnly || !g.ForegroundEvict {
		t.Fatalf("idle guards not restored: %+v", g)
	}
	// Native approval can enable CPU/GPU/RAM within hard ceilings.
	env2 := s.GovernorEnvelope()
	env2.Resources.CPU.Enabled = true
	env2.Resources.GPU.Enabled = true
	env2.Resources.RAM.Enabled = true
	if _, err := s.UpdateGovernorEnvelopeNative(env2); err != nil {
		t.Fatalf("native CPU/GPU enable failed: %v", err)
	}
	if proj := s.Donation(); !proj.CPU || !proj.GPU {
		t.Fatalf("native CPU/GPU projection = %+v", proj)
	}
}

func TestSharedModeIsExplicitAndLocalClearsContribution(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The webview cannot switch sharing on in Local inference (06 #47).
	local := s.Donation()
	local.Seeding = true
	got, err := s.UpdateDonation(local)
	if !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI share downloads error = %v", err)
	}
	if got.SharedMode || got.Seeding {
		t.Fatalf("Local inference kept donation state: %+v", got)
	}
	// UI cannot enter Shared mode; native approval can.
	shared := got
	shared.SharedMode = true
	if _, err := s.UpdateDonation(shared); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI enter Shared error = %v", err)
	}
	env := s.GovernorEnvelope()
	env.SharedMode = true
	if _, err := s.UpdateGovernorEnvelopeNative(env); err != nil {
		t.Fatal(err)
	}
	got = s.Donation()
	if !got.SharedMode || got.Seeding {
		t.Fatalf("native enter Shared projection: %+v", got)
	}
	// UI cannot enable seeding; native approval can.
	seeding := got
	seeding.Seeding = true
	if _, err := s.UpdateDonation(seeding); !errors.Is(err, ErrCapRaise) || !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI enable seeding error = %v", err)
	}
	env = s.GovernorEnvelope()
	env.Resources.Network.Enabled = true
	if _, err := s.UpdateGovernorEnvelopeNative(env); err != nil {
		t.Fatal(err)
	}
	got = s.Donation()
	if !got.SharedMode || !got.Seeding {
		t.Fatalf("native enabling seeding projection: %+v", got)
	}
	// Leaving Shared mode is allowed from UI and clears contribution state.
	leave := got
	leave.SharedMode = false
	leave.Seeding = true
	got, err = s.UpdateDonation(leave)
	if err != nil || got.SharedMode || got.Seeding || got.Paused {
		t.Fatalf("leave Shared mode: %+v err=%v", got, err)
	}
	if env := s.GovernorEnvelope(); env.SharedMode || env.Resources.Network.Enabled {
		t.Fatalf("leaving Shared mode kept envelope resources: %+v", env)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d := reopened.Donation(); d.SharedMode || d.Seeding {
		t.Fatalf("persisted mode not Local: %+v", d)
	}
	if env := reopened.GovernorEnvelope(); env.SharedMode || env.Resources.Network.Enabled {
		t.Fatalf("persisted envelope not Local: %+v", env)
	}
}

func TestGovernorEnvelopePersistenceUIAndNativePaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Default is persisted Local envelope.
	if got := s.GovernorEnvelope(); got.SharedMode || got.Resources.Network.Enabled || got.Resources.GPU.Enabled {
		t.Fatalf("default envelope not Local: %+v", got)
	}
	enabled := s.GovernorEnvelope()
	enabled.SharedMode = true
	enabled.Resources.Network.Enabled = true
	enabled.Resources.Network.UpPct = 7
	enabled.Resources.GPU.Enabled = true
	enabled.Resources.GPU.DutyPct = 5
	enabled.Resources.GPU.BurstMs = 100
	enabled.Resources.RAM.Enabled = true
	enabled.Guards.IdleThresholdSec = 600
	enabled.Resources.Network.UpKbpsOverride = i64(500)
	if _, err := s.UpdateGovernorEnvelopeNative(enabled); err != nil {
		t.Fatalf("native update failed: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.GovernorEnvelope(); !reflect.DeepEqual(got, enabled) {
		t.Fatalf("persisted envelope = %+v want %+v", got, enabled)
	}
	if proj := reopened.Donation(); !proj.SharedMode || !proj.Seeding || proj.UploadCapPct != 7 || !proj.GPU {
		t.Fatalf("projection = %+v", proj)
	}

	// Lower-only UI update persists across restart.
	lower := reopened.GovernorEnvelope()
	lower.Resources.Network.UpPct = 3
	lower.Resources.GPU.DutyPct = 2
	lower.Resources.GPU.Enabled = false
	lower.Guards.IdleThresholdSec = 900
	lower.LeaseMs = 1500
	lower.Resources.Network.UpKbpsOverride = i64(200)
	out, err := reopened.UpdateGovernorEnvelopeUI(lower)
	if err != nil {
		t.Fatalf("UI lower update failed: %v", err)
	}
	if !reflect.DeepEqual(out, lower) {
		t.Fatalf("UI output = %+v want %+v", out, lower)
	}
	reopened2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened2.GovernorEnvelope(); !reflect.DeepEqual(got, lower) {
		t.Fatalf("lowered envelope not persisted: %+v", got)
	}

	// Every raise/enable/weaken transition is rejected from UI and persists nothing.
	attempts := map[string]func(*governor.Envelope){
		"enable gpu":     func(e *governor.Envelope) { e.Resources.GPU.Enabled = true },
		"raise gpu pct":  func(e *governor.Envelope) { e.Resources.GPU.DutyPct = 3 },
		"raise network":  func(e *governor.Envelope) { e.Resources.Network.UpPct = 4 },
		"raise override": func(e *governor.Envelope) { e.Resources.Network.UpKbpsOverride = i64(300) },
		"weaken idle":    func(e *governor.Envelope) { e.Guards.IdleThresholdSec = 300 },
		"raise lease":    func(e *governor.Envelope) { e.LeaseMs = 1800 },
	}
	for name, mutate := range attempts {
		t.Run(name, func(t *testing.T) {
			next := reopened2.GovernorEnvelope()
			mutate(&next)
			if _, err := reopened2.UpdateGovernorEnvelopeUI(next); !errors.Is(err, governor.ErrNativeApprovalRequired) {
				t.Fatalf("UI %s error = %v", name, err)
			}
			if got := reopened2.GovernorEnvelope(); !reflect.DeepEqual(got, lower) {
				t.Fatalf("rejected UI %s changed envelope: %+v", name, got)
			}
		})
	}
	// UI can leave Shared mode and disable resources; then cannot re-enable.
	left := reopened2.GovernorEnvelope()
	left.SharedMode = false
	left.Resources.Network.Enabled = true
	out, err = reopened2.UpdateGovernorEnvelopeUI(left)
	if err != nil {
		t.Fatal(err)
	}
	if out.SharedMode || out.Resources.Network.Enabled || out.Resources.GPU.Enabled {
		t.Fatalf("UI leaving Shared kept resources: %+v", out)
	}
	reEnable := reopened2.GovernorEnvelope()
	reEnable.SharedMode = true
	reEnable.Resources.Network.Enabled = true
	if _, err := reopened2.UpdateGovernorEnvelopeUI(reEnable); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI re-enable Shared error = %v", err)
	}
	// Invalid envelope rejected on both paths.
	bad := reopened2.GovernorEnvelope()
	bad.Resources.CPU.DutyPct = 101
	if _, err := reopened2.UpdateGovernorEnvelopeNative(bad); err == nil {
		t.Fatal("native accepted invalid envelope")
	}
	if _, err := reopened2.UpdateGovernorEnvelopeUI(bad); err == nil {
		t.Fatal("UI accepted invalid envelope")
	}
}

func TestStoreMigratesLegacyDonationToEnvelope(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"models":{},"donation":{"sharedMode":true,"seeding":true,"uploadCapPct":4,"diskCapGb":20,"idleOnly":true},"upload":{"month":"","bytes":0}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	env := s.GovernorEnvelope()
	if !env.SharedMode || !env.Resources.Network.Enabled || env.Resources.Network.UpPct != 4 ||
		env.Resources.Network.DownPct != 50 || env.Resources.UploadBytesMonth != MonthlyUploadLimitBytes ||
		env.Resources.Disk.MaxBytes != 20<<30 || !env.Guards.IdleOnly {
		t.Fatalf("migrated envelope = %+v", env)
	}
	proj := s.Donation()
	if !proj.SharedMode || !proj.Seeding || proj.UploadCapPct != 4 || proj.DownCapPct != 50 || proj.DiskCapGb != 20 {
		t.Fatalf("migrated projection = %+v", proj)
	}
	// Invalid persisted envelope fails closed on open.
	badDir := filepath.Join(t.TempDir(), "bad")
	if err := os.MkdirAll(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badJSON := `{"version":1,"models":{},"donation":{"sharedMode":false,"uploadCapPct":10,"diskCapGb":50,"idleOnly":true},"governor":{"v":0,"sharedMode":false,"resources":{"cpu":{"enabled":false,"dutyPct":101,"windowMs":10000,"burstMs":250},"gpu":{"enabled":false,"dutyPct":10,"windowMs":10000,"burstMs":250,"vramBytes":1073741824},"ram":{"enabled":false,"maxBytes":2147483648},"disk":{"enabled":false,"maxBytes":53687091200,"maxFreePct":10},"network":{"enabled":false,"upPct":10,"downPct":10,"upKbpsOverride":null,"downKbpsOverride":null},"uploadBytesMonth":53687091200},"guards":{"idleOnly":true,"idleThresholdSec":300,"pauseOnBattery":true,"pauseOnMetered":true,"foregroundEvict":true},"leaseMs":2000}}`
	if err := os.WriteFile(filepath.Join(badDir, "state.json"), []byte(badJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(badDir); err == nil || !strings.Contains(err.Error(), "governor") {
		t.Fatalf("invalid persisted envelope error = %v", err)
	}
}

func i64(v int64) *int64 { return &v }

func TestMonthlyUploadUsagePersistsAndResets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	dec := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	month, used := s.UploadUsage(dec)
	if month != "2026-12" || used != 0 {
		t.Fatalf("initial usage = %q %d", month, used)
	}
	if got, err := s.AddUploadBytes(100, dec); err != nil || got != 100 {
		t.Fatalf("add 100 = %d err=%v", got, err)
	}
	if got, err := s.AddUploadBytes(50, dec); err != nil || got != 150 {
		t.Fatalf("add 50 = %d err=%v", got, err)
	}
	if _, used := s.UploadUsage(dec); used != 150 {
		t.Fatalf("same-month usage = %d, want 150", used)
	}
	// Same calendar month in another timezone is the same UTC month.
	if _, used := s.UploadUsage(time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("x", 2*3600))); used != 150 {
		t.Fatalf("timezone month usage = %d, want 150", used)
	}
	// Next month reports zero before any new bytes are added.
	if month, used := s.UploadUsage(time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)); month != "2027-01" || used != 0 {
		t.Fatalf("next-month usage = %q %d", month, used)
	}
	if got, err := s.AddUploadBytes(7, time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)); err != nil || got != 7 {
		t.Fatalf("next-month add = %d err=%v", got, err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if month, used := reopened.UploadUsage(time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)); month != "2027-01" || used != 7 {
		t.Fatalf("persisted usage = %q %d", month, used)
	}
}

// The donation slider (06 #60) maps to the envelope share and CPU/GPU duty,
// survives the round trip, and the settings API only lowers it.
func TestDonationSharePctRoundTripAndLowerOnly(t *testing.T) {
	d := DefaultDonation()
	if d.SharePct != 0 {
		t.Fatalf("default share = %d, want 0", d.SharePct)
	}
	d.SharedMode = true
	d.CPU = true
	d.GPU = true
	d.SharePct = 40
	env := EnvelopeFromDonation(d, 0)
	if env.SharePct != 40 || env.Resources.CPU.DutyPct != 40 || env.Resources.GPU.DutyPct != 40 {
		t.Fatalf("envelope share/duty = %g/%g/%g", env.SharePct, env.Resources.CPU.DutyPct, env.Resources.GPU.DutyPct)
	}
	if err := env.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := DonationFromEnvelope(env, false).SharePct; got != 40 {
		t.Fatalf("projected share = %d", got)
	}
	lower := d
	lower.SharePct = 15
	out, err := EnvelopeForDonationUpdate(env, lower)
	if err != nil || out.SharePct != 15 || out.Resources.GPU.DutyPct != 15 {
		t.Fatalf("lower share = %+v err=%v", out.SharePct, err)
	}
	higher := d
	higher.SharePct = 60
	if _, err := EnvelopeForDonationUpdate(env, higher); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("raise share error = %v", err)
	}
	over := d
	over.SharePct = 101
	if _, err := EnvelopeForDonationUpdate(env, over); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("share over 100 error = %v", err)
	}
}

// The internet limits go up to the whole connection, a raise needs approval,
// and a client that sends no monthly limit leaves it alone (06 #64).
func TestInternetLimitsAreTheUsersChoice(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Donation()
	want.UploadCapPct, want.DownCapPct, want.UploadCapBytes = 100, 80, 500e9
	if _, err := s.UpdateDonation(want); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("raise without approval: %v", err)
	}
	env := s.GovernorEnvelope()
	env.Resources.Network.UpPct, env.Resources.Network.DownPct, env.Resources.UploadBytesMonth = 100, 80, 500e9
	if _, err := s.UpdateGovernorEnvelopeNative(env); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if got := s.Donation(); got != want {
		t.Fatalf("after a restart = %+v, want %+v", got, want)
	}
	older := want
	older.UploadCapPct, older.UploadCapBytes = 0, 0
	got, err := s.UpdateDonation(older)
	if err != nil || got.UploadCapPct != 0 || got.UploadCapBytes != 500e9 {
		t.Fatalf("lowered = %+v, %v", got, err)
	}
	for _, bad := range []int{-1, 101} {
		next := got
		next.DownCapPct = bad
		if _, err := s.UpdateDonation(next); err == nil {
			t.Errorf("accepted %d%%", bad)
		}
	}
}

// A damaged state.json must not stop the daemon or lose the downloaded models,
// and must not bring back sharing that was paused or turned off.
func TestDamagedStateRecovers(t *testing.T) {
	for name, raw := range map[string]string{"empty": "", "zeros": "\x00\x00\x00", "cut short": `{"version":1,"models":{`} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			s, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if s.Recovered() {
				t.Fatal("a new store counts as recovered")
			}
			env := EnvelopeFromDonation(DonationSettings{SharedMode: true, Seeding: true, UploadCapPct: 10}, 0)
			if err := s.MirrorGovernorEnvelope(env, false); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkDownloaded(LocalModel{ID: "kept", Path: "/x"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "state.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err = Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !s.Recovered() {
				t.Fatal("not reported as recovered")
			}
			if _, ok := s.LocalModel("kept"); !ok {
				t.Fatal("downloaded model lost")
			}
			if s.GovernorEnvelope().Active() || !s.Donation().Paused {
				t.Fatalf("sharing not off and paused: %+v", s.Donation())
			}
			if got, err := os.ReadFile(path + ".damaged"); err != nil || string(got) != raw {
				t.Fatalf("damaged file not kept: %q, %v", got, err)
			}
			// The governor's settings come back paused.
			if err := s.MirrorGovernorEnvelope(env, s.Donation().Paused); err != nil {
				t.Fatal(err)
			}
			if d := s.Donation(); !d.SharedMode || !d.Paused {
				t.Fatalf("after mirroring: %+v", d)
			}
			if s, err = Open(dir); err != nil || s.Recovered() {
				t.Fatalf("second start: recovered again, %v", err)
			}
		})
	}
}

// Installs from before the backup get one at the next start.
func TestOpenBacksUpOldState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDownloaded(LocalModel{ID: "m", Path: "/x"}); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "state.json.bak")
	if err := os.Remove(bak); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bak); err != nil {
		t.Fatal(err)
	}
}

// The counter is written every ten seconds, not at every report, and Flush
// writes what is left.
func TestUploadCounterIsWrittenInSteps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved := func() uint64 {
		t.Helper()
		r, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, n := r.UploadUsage(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
		return n
	}
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		after time.Duration
		want  uint64
	}{{0, 10}, {time.Second, 10}, {9 * time.Second, 10}, {10 * time.Second, 40}, {11 * time.Second, 40}} {
		if _, err := s.AddUploadBytes(10, at.Add(step.after)); err != nil {
			t.Fatal(err)
		}
		if got := saved(); got != step.want {
			t.Fatalf("after %s: %d saved, want %d", step.after, got, step.want)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := saved(); got != 50 {
		t.Fatalf("after Flush: %d saved, want 50", got)
	}
}
