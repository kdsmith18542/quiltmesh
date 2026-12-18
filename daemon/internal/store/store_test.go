package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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
	if cur.UploadCapPct != 10 || cur.DiskCapGb != 50 || cur.Seeding {
		t.Fatalf("unexpected defaults: %+v", cur)
	}
	lower := cur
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
