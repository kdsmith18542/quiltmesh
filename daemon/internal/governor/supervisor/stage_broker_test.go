package supervisor

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestBuildConfigDerivesStageBrokerPolicy(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	ortDir := filepath.Join(dir, "ort")
	for _, d := range []string{binDir, ortDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}
	daemon := filepath.Join(binDir, "qm-daemon"+exeSuffix)
	stageExec := filepath.Join(binDir, "qm-stage-exec"+exeSuffix)
	ort := filepath.Join(ortDir, "libonnxruntime.so")
	for _, f := range []string{daemon, stageExec, ort} {
		if err := os.WriteFile(f, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stateDir := filepath.Join(dir, "state")
	cfg, err := BuildConfig([]string{daemon, "-state-dir", stateDir, "-stage-executor", stageExec, "-stage-onnxruntime", ort, "-addr", "127.0.0.1:0"},
		[]string{"PATH=/usr/bin:/bin"}, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StageExecutorPath != stageExec || cfg.StageOnnxRuntime != ort {
		t.Fatalf("stage executor/runtime = %q / %q", cfg.StageExecutorPath, cfg.StageOnnxRuntime)
	}
	// Env fallback, and the default next to the daemon binary.
	cfg, err = BuildConfig([]string{daemon, "-state-dir", stateDir},
		[]string{"PATH=/usr/bin:/bin", "QUILTMESH_ONNXRUNTIME=" + ort}, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StageExecutorPath != stageExec || cfg.StageOnnxRuntime != ort {
		t.Fatalf("default stage executor/runtime = %q / %q", cfg.StageExecutorPath, cfg.StageOnnxRuntime)
	}
	scfg, ok := stageBrokerConfig(cfg)
	if !ok {
		t.Fatal("stage broker disabled although qm-stage-exec exists")
	}
	if scfg.Executor != stageExec || scfg.Launch == nil {
		t.Fatalf("broker executor = %q launch=%v", scfg.Executor, scfg.Launch != nil)
	}
	if !slices.Contains(scfg.AllowedRoots, stateDir) || !slices.Contains(scfg.AllowedRoots, ortDir) {
		t.Fatalf("broker roots = %v", scfg.AllowedRoots)
	}
	if !slices.Contains(scfg.AllowedFiles, ort) {
		t.Fatalf("broker files = %v", scfg.AllowedFiles)
	}
	for _, r := range scfg.AllowedRoots {
		if r == "/" || r == dir || r == os.Getenv("HOME") {
			t.Fatalf("broker policy too broad: %v", scfg.AllowedRoots)
		}
	}
	// No executor -> no broker (the sandboxed daemon then refuses stages).
	cfg.StageExecutorPath = filepath.Join(dir, "missing")
	if _, ok := stageBrokerConfig(cfg); ok {
		t.Fatal("stage broker enabled for a missing executor")
	}
}
