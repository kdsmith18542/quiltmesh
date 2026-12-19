package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenAndPersist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %v err=%v", st, err)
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
	if cur.SharedMode || cur.Seeding || cur.UploadCapPct != 10 || cur.DiskCapGb != 50 {
		t.Fatalf("unexpected defaults: %+v", cur)
	}
	lower := cur
	lower.SharedMode = true
	lower.Seeding = true
	lower.UploadCapPct = 5
	if got, err := s.UpdateDonation(lower); err != nil || got.UploadCapPct != 5 || !got.Seeding {
		t.Fatalf("lowering failed: %+v err=%v", got, err)
	}
	if _, err := s.UpdateDonation(cur); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("raising cap error = %v, want ErrCapRaise", err)
	}
	bad := s.Donation()
	bad.UploadCapPct = 11
	if _, err := s.UpdateDonation(bad); !errors.Is(err, ErrCapRaise) {
		t.Fatalf("above ceiling error = %v", err)
	}
	future := s.Donation()
	future.CPU = true
	if _, err := s.UpdateDonation(future); err == nil {
		t.Fatal("accepted CPU donation in MVP build")
	}
}

func TestSharedModeIsExplicitAndLocalClearsContribution(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Seeding/a contribution request in Local inference must not survive.
	local := s.Donation()
	local.Seeding = true
	got, err := s.UpdateDonation(local)
	if err != nil {
		t.Fatal(err)
	}
	if got.SharedMode || got.Seeding {
		t.Fatalf("Local inference kept donation state: %+v", got)
	}
	shared := got
	shared.SharedMode = true
	got, err = s.UpdateDonation(shared)
	if err != nil || !got.SharedMode || got.Seeding {
		t.Fatalf("enter Shared mode: %+v err=%v", got, err)
	}
	seeding := got
	seeding.Seeding = true
	got, err = s.UpdateDonation(seeding)
	if err != nil || !got.SharedMode || !got.Seeding {
		t.Fatalf("opt in to seeding: %+v err=%v", got, err)
	}
	leave := got
	leave.SharedMode = false
	got, err = s.UpdateDonation(leave)
	if err != nil || got.SharedMode || got.Seeding || got.Paused {
		t.Fatalf("leave Shared mode: %+v err=%v", got, err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d := reopened.Donation(); d.SharedMode || d.Seeding {
		t.Fatalf("persisted mode not Local: %+v", d)
	}
}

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
