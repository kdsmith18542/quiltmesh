//go:build windows

package skippy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
)

func defaultConfine() func(supervisor.Config) ([]string, error) {
	return func(cfg supervisor.Config) ([]string, error) { return cfg.Command, nil }
}

func stageEnv(dir string) []string {
	sysroot := `C:\Windows`
	if v := os.Getenv("SystemRoot"); v != "" {
		sysroot = v
	}
	return []string{
		"SystemRoot=" + sysroot,
		"WINDIR=" + sysroot,
		"SystemDrive=" + driveOf(sysroot),
		"OS=Windows_NT",
		"PATH=" + filepath.Join(sysroot, "System32") + ";" + sysroot,
		"PATHEXT=.COM;.EXE;.BAT;.CMD",
		"TEMP=" + dir, "TMP=" + dir, "TMPDIR=" + dir,
		"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir,
		"DO_NOT_TRACK=1",
		sessionEnv,
		"SKIPPY_VULKAN_AVAILABLE=1",
		"GGML_VK_PIPELINE_CACHE_DIR=" + stagePipelineCacheDir(dir),
		"SKIPPY_STAGE_REPLY_TIMEOUT_SECS=600",
		// Skippy resolves its caches through Windows known folders, which
		// shell32 cannot open inside an AppContainer. Point both at the
		// stage's own granted work directory instead.
		"SKIPPY_DATA_DIR=" + filepath.Join(dir, "skippy-data"),
		"SKIPPY_NATIVE_RUNTIME_CACHE_DIR=" + filepath.Join(dir, "native-runtimes"),
	}
}

func driveOf(path string) string {
	if len(path) >= 2 && path[1] == ':' {
		return path[:2]
	}
	return `C:`
}

func prepareStagePlatform(*worker, *preparedStage) error { return nil }

type brokerStageProc struct {
	h        *stagebroker.RemoteHelper
	copyDone chan struct{}
	stop     func() bool
}

func (p *brokerStageProc) pid() int { return p.h.PID }

func (p *brokerStageProc) wait() error {
	<-p.h.Done()
	select {
	case <-p.copyDone:
	case <-time.After(2 * time.Second):
	}
	if p.stop != nil {
		p.stop()
	}
	if p.h.Stdin != nil {
		_ = p.h.Stdin.Close()
	}
	if p.h.Stdout != nil {
		_ = p.h.Stdout.Close()
	}
	if code := p.h.ExitCode(); code != 0 {
		return fmt.Errorf("stage exited with status %d", code)
	}
	return nil
}

func startStagePlatform(w *worker, ctx context.Context, ps *preparedStage, output io.Writer) (stageProc, error) {
	client, ok, err := stagebroker.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("skippy: stage broker: %w", err)
	}
	if !ok {
		return nil, errors.New("skippy: chain stages on Windows need the governor's stage broker")
	}
	readOnlyDirs := []string{w.opts.RuntimeDir, filepath.Dir(w.opts.Binary)}
	readOnlyFiles := []string{w.opts.Model}
	if w.drafts() {
		readOnlyFiles = append(readOnlyFiles, w.opts.Draft)
	}
	h, err := client.SpawnChainStage(stagebroker.ChainSpawnRequest{
		Args:          ps.args,
		Dir:           w.dir,
		Env:           stageEnv(w.dir),
		ReadOnlyDirs:  readOnlyDirs,
		ReadOnlyFiles: readOnlyFiles,
	}, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("skippy: start stage: %w", err)
	}
	// Give the stage an empty stdin so it cannot wait for input from the
	// daemon, and stream its combined output to the caller.
	if h.Stdin != nil && h.Stdin != h.Stdout {
		_ = h.Stdin.Close()
	}
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(output, h.Stdout)
		close(copyDone)
	}()
	p := &brokerStageProc{h: h, copyDone: copyDone}
	p.stop = context.AfterFunc(ctx, func() { h.Kill() })
	return p, nil
}
