//go:build windows || darwin

package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageprobe"
)

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// TestStageHelperEscapeProbes launches this test binary through the same
// outside-in confinement the daemon uses for qm-stage-exec (AppContainer +
// Job on Windows, Seatbelt on macOS) and checks the escape probes.
func TestStageHelperEscapeProbes(t *testing.T) {
	s := stageprobe.Prepare(t)
	h, err := StartStageHelper(StageHelperSpec{
		Executor:      testExecutable(t),
		ReadOnlyDirs:  []string{s.AllowedDir},
		ReadOnlyFiles: []string{s.AllowedFile},
		Env:           s.Env,
	})
	if err != nil {
		t.Fatalf("StartStageHelper: %v", err)
	}
	defer func() {
		h.Kill()
		h.CloseFiles()
	}()
	res := stageprobe.Collect(t, h.Stdout, 60*time.Second)
	stageprobe.Check(t, s, res)
}

// TestStageHelperUnconfinedRefuses checks the fail-closed side: the same
// helper started without the parent sandbox reports that it is unconfined
// (qm-stage-exec -sandbox then exits instead of serving).
func TestStageHelperUnconfinedRefuses(t *testing.T) {
	s := stageprobe.Prepare(t)
	cmd := exec.Command(testExecutable(t))
	cmd.Env = s.Env
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	res := stageprobe.Collect(t, out, 30*time.Second)
	if res.Error == "" {
		t.Fatalf("unconfined helper passed VerifyStageConfinement: %+v", res)
	}
}

// TestStageBrokerLaunchesConfinedHelper runs the governor's stage broker
// with the real launcher and a client in this process (standing in for the
// sandboxed daemon) and checks the handed-over helper is confined.
func TestStageBrokerLaunchesConfinedHelper(t *testing.T) {
	s := stageprobe.Prepare(t)
	scfg, ok := stageBrokerConfig(Config{
		StageExecutorPath: testExecutable(t),
		DaemonStateDir:    s.AllowedDir,
	})
	if !ok {
		t.Fatal("stage broker config not derived")
	}
	scfg.Env = s.Env
	client := startTestStageBroker(t, scfg)
	defer client.Close()
	rh, err := client.Spawn(stagebroker.SpawnRequest{ReadOnlyDirs: []string{s.AllowedDir}, ReadOnlyFiles: []string{s.AllowedFile}}, 30*time.Second)
	if err != nil {
		t.Fatalf("broker spawn: %v", err)
	}
	defer rh.Kill()
	res := stageprobe.Collect(t, rh.Stdout, 60*time.Second)
	stageprobe.Check(t, s, res)
	// The broker refuses paths the daemon itself may not read.
	if _, err := client.Spawn(stagebroker.SpawnRequest{ReadOnlyFiles: []string{s.SecretFile}}, 30*time.Second); err == nil {
		t.Fatal("broker granted a path outside the daemon's read policy")
	}
}
