//go:build linux

package hardware

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAMDSysfsSamplerPerProcessFDInfo(t *testing.T) {
	root := t.TempDir()
	dev := filepath.Join(root, "card0", "device")
	if err := os.MkdirAll(dev, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"gpu_busy_percent": "10", "mem_info_vram_used": "1048576", "mem_info_vram_total": "2097152",
	} {
		if err := os.WriteFile(filepath.Join(dev, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	procRoot := t.TempDir()
	mk := func(pid, fd, target, fdinfo string) {
		t.Helper()
		fdDir := filepath.Join(procRoot, pid, "fd")
		infoDir := filepath.Join(procRoot, pid, "fdinfo")
		if err := os.MkdirAll(fdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(infoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(fdDir, fd)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(infoDir, fd), []byte(fdinfo), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	clientA := "drm-driver:\tamdgpu\ndrm-pdev:\t0000:03:00.0\ndrm-client-id:\t42\ndrm-resident-vram:\t1 MiB\n"
	mk("100", "3", "/dev/dri/renderD128", clientA)
	mk("100", "4", "/dev/dri/renderD128", clientA) // duplicate fd of the same client
	clientB := "drm-driver:\tamdgpu\ndrm-pdev:\t0000:03:00.0\ndrm-client-id:\t43\ndrm-memory-vram:\t2 MiB\n"
	mk("100", "5", "/dev/dri/renderD128", clientB)
	mk("200", "3", "/dev/dri/renderD129", "drm-driver:\tamdgpu\ndrm-pdev:\t0000:04:00.0\ndrm-client-id:\t7\ndrm-memory-vram:\t4 MiB\n")
	mk("300", "3", "/dev/dri/renderD128", "drm-driver:\ti915\ndrm-memory-vram:\t8 MiB\n")
	mk("400", "3", "/dev/null", "not a drm fd\n")

	s := &AMDSysfsSampler{Root: root, ProcRoot: procRoot}
	sample, err := s.Sample(t.Context())
	if err != nil || !sample.Available || !sample.ProcessesKnown {
		t.Fatalf("sample = %+v err=%v", sample, err)
	}
	got := map[int]uint64{}
	for _, p := range sample.Processes {
		got[p.PID] = p.VRAMBytes
	}
	if len(got) != 2 || got[100] != 3<<20 || got[200] != 4<<20 {
		t.Fatalf("per-process VRAM = %v, want 100:3MiB 200:4MiB", got)
	}
	// An unreadable proc root means attribution is unknown, not empty.
	if _, known := scanAMDGPUProcesses(filepath.Join(procRoot, "missing")); known {
		t.Fatal("missing proc root reported known")
	}
}
