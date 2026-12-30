package skippy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPipelineCacheRestoresAndPersistsByDeviceFile(t *testing.T) {
	work := t.TempDir()
	stage := t.TempDir()
	persistent := persistentPipelineCacheDir(work)
	if err := os.MkdirAll(persistent, 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte("compiled programs for one card and driver")
	if err := os.WriteFile(filepath.Join(persistent, "ggml-vulkan-1.cache"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	// Notes and temp files do not travel as cache entries.
	if err := os.WriteFile(filepath.Join(persistent, "notes.txt"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}

	restorePipelineCache(work, stage)
	restored := filepath.Join(stagePipelineCacheDir(stage), "ggml-vulkan-1.cache")
	if got, err := os.ReadFile(restored); err != nil || string(got) != string(original) {
		t.Fatalf("restored cache = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(stagePipelineCacheDir(stage), "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("non-cache file restored: %v", err)
	}

	updated := []byte("compiled programs after this stage ran")
	if err := os.WriteFile(restored, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(stagePipelineCacheDir(stage), "ggml-vulkan-2.cache.tmp")
	if err := os.WriteFile(pending, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistPipelineCache(work, stage)
	if got, err := os.ReadFile(filepath.Join(persistent, "ggml-vulkan-1.cache")); err != nil || string(got) != string(updated) {
		t.Fatalf("persisted cache = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(persistent, "ggml-vulkan-2.cache.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temp cache file persisted: %v", err)
	}
	left, err := os.ReadDir(persistent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("persistent cache dir entries = %v", left)
	}
}
