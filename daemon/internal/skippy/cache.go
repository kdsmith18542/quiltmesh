package skippy

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// pipelineCacheDirName keeps compiled Vulkan programs between stage
	// processes on one donor. Each stage gets a private copy under its
	// sandboxed work directory; the daemon carries it in and out.
	pipelineCacheDirName      = "vulkan-pipeline-cache"
	stagePipelineCacheDirName = "vulkan-cache"
	maxPipelineCacheBytes     = 256 << 20
	pipelineCacheSyncInterval = 2 * time.Second
)

func stagePipelineCacheDir(stageDir string) string {
	return filepath.Join(stageDir, stagePipelineCacheDirName)
}

func persistentPipelineCacheDir(workDir string) string {
	return filepath.Join(workDir, pipelineCacheDirName)
}

// restorePipelineCache copies the donor's cached Vulkan program files into a
// new stage directory before Skippy starts. Missing or unreadable cache files
// are not fatal: the stage simply compiles its programs again.
func restorePipelineCache(workDir, stageDir string) {
	src := persistentPipelineCacheDir(workDir)
	entries, err := os.ReadDir(src)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("skippy: read pipeline cache: %v", err)
		}
		return
	}
	var valid []os.DirEntry
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".cache") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() <= 0 || info.Size() > maxPipelineCacheBytes {
			continue
		}
		valid = append(valid, entry)
	}
	if len(valid) == 0 {
		return
	}
	dst := stagePipelineCacheDir(stageDir)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		log.Printf("skippy: pipeline cache directory: %v", err)
		return
	}
	for _, entry := range valid {
		if err := copyPipelineCacheFile(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
			log.Printf("skippy: restore pipeline cache: %v", err)
		}
	}
}

// persistPipelineCache copies cache files written during one stage run back
// to the donor's persistent directory before the stage directory is removed.
func persistPipelineCache(workDir, stageDir string) {
	entries, err := os.ReadDir(stagePipelineCacheDir(stageDir))
	if err != nil {
		return
	}
	var valid []os.DirEntry
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".cache") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() <= 0 || info.Size() > maxPipelineCacheBytes {
			continue
		}
		valid = append(valid, entry)
	}
	if len(valid) == 0 {
		return
	}
	dst := persistentPipelineCacheDir(workDir)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		log.Printf("skippy: pipeline cache directory: %v", err)
		return
	}
	for _, entry := range valid {
		temporary, err := os.CreateTemp(dst, ".pipeline-cache-*.tmp")
		if err != nil {
			log.Printf("skippy: pipeline cache temp file: %v", err)
			continue
		}
		temporaryPath := temporary.Name()
		if err := temporary.Close(); err != nil {
			_ = os.Remove(temporaryPath)
			log.Printf("skippy: pipeline cache temp file: %v", err)
			continue
		}
		source := filepath.Join(stagePipelineCacheDir(stageDir), entry.Name())
		target := filepath.Join(dst, entry.Name())
		if err := copyPipelineCacheFile(source, temporaryPath); err != nil {
			_ = os.Remove(temporaryPath)
			log.Printf("skippy: persist pipeline cache: %v", err)
			continue
		}
		if err := os.Rename(temporaryPath, target); err != nil {
			// Windows does not replace an existing destination on rename.
			_ = os.Remove(target)
			if err := os.Rename(temporaryPath, target); err != nil {
				_ = os.Remove(temporaryPath)
				log.Printf("skippy: persist pipeline cache: %v", err)
			}
		}
	}
}

func copyPipelineCacheFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(target, 0o600)
}

// syncPipelineCache periodically copies the live stage cache while the
// stage is running, so a donor keeps a warm cache even if its process is
// stopped without a graceful worker Close.
func (w *worker) syncPipelineCache() {
	ticker := time.NewTicker(pipelineCacheSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			persistPipelineCache(w.opts.WorkDir, w.dir)
		}
	}
}
