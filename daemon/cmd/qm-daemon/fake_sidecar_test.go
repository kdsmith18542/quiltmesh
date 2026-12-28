package main

import (
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/fakesidecar"
)

func fakeSidecar(t *testing.T, dir string, cfg fakesidecar.Config) string {
	t.Helper()
	path, err := fakesidecar.WriteConfig(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakesidecar.EnvConfig, path)
	return fakesidecar.Path()
}
