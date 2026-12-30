//go:build linux

package skippy

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

func defaultConfine() func(supervisor.Config) ([]string, error) {
	return supervisor.ConfinedCommand
}

func stageEnv(dir string) []string {
	return []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/bin:/bin", "LANG=C.UTF-8",
		"DO_NOT_TRACK=1",
		sessionEnv,
		// Otherwise Skippy runs vulkaninfo several times at each start,
		// whatever the runtime. That loads every Vulkan driver, stalls a
		// GPU that also draws the desktop, and a failure refuses the
		// Vulkan runtime.
		"SKIPPY_VULKAN_AVAILABLE=1",
		"GGML_VK_PIPELINE_CACHE_DIR=" + stagePipelineCacheDir(dir),
		// Skippy's first stage waits 30 s for each reply from the others,
		// less than a long prompt can take. The requester watches for a
		// reply that stops, so allow as long as a lease lasts.
		"SKIPPY_STAGE_REPLY_TIMEOUT_SECS=600"}
}

type execStageProc struct {
	cmd *exec.Cmd
}

func (p *execStageProc) pid() int    { return p.cmd.Process.Pid }
func (p *execStageProc) wait() error { return p.cmd.Wait() }

func stageConfigFor(w *worker, ps *preparedStage) supervisor.Config {
	cfg := supervisor.Config{
		Command:        append([]string{w.opts.Binary}, ps.args...),
		DaemonStateDir: w.dir,
		ExtraReadOnly:  []string{w.opts.RuntimeDir, filepath.Dir(w.opts.Binary)},
		ExtraROFiles:   []string{w.opts.Model},
		ConnectPorts:   ps.connect,
		GPU:            w.opts.GPU,

		StreamSocketsOnly: true,
		// A stage computes what other people's computers send it.
		RequireConfinement: true,
		// The environment is built here, so nothing can override the opt-out.
		Env: stageEnv(w.dir),
	}
	if w.drafts() {
		cfg.ExtraROFiles = append(cfg.ExtraROFiles, w.opts.Draft)
	}
	if len(ps.bind) > 0 {
		cfg.BindPort, cfg.ExtraBindPorts = ps.bind[0], ps.bind[1:]
	}
	return cfg
}

type linuxStageLaunch struct {
	cfg  supervisor.Config
	argv []string
}

func prepareStagePlatform(w *worker, ps *preparedStage) error {
	cfg := stageConfigFor(w, ps)
	confine := w.opts.confine
	if confine == nil {
		confine = defaultConfine()
	}
	argv, err := confine(cfg)
	if err != nil {
		return err
	}
	ps.platform = linuxStageLaunch{cfg: cfg, argv: argv}
	return nil
}

func startStagePlatform(w *worker, ctx context.Context, ps *preparedStage, output io.Writer) (stageProc, error) {
	launch, ok := ps.platform.(linuxStageLaunch)
	if !ok {
		cfg := stageConfigFor(w, ps)
		confine := w.opts.confine
		if confine == nil {
			confine = defaultConfine()
		}
		argv, err := confine(cfg)
		if err != nil {
			return nil, err
		}
		launch = linuxStageLaunch{cfg: cfg, argv: argv}
	}
	cmd := exec.CommandContext(ctx, launch.argv[0], launch.argv[1:]...)
	cmd.Env = launch.cfg.Env
	cmd.Dir = w.dir
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execStageProc{cmd: cmd}, nil
}
