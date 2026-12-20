//go:build !cgo

package main

import (
	"io"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
)

func runStageHelper(in io.Reader, out io.Writer, _ string) int {
	var req stageexec.HelperRequest
	if err := stageexec.ReadHeader(in, &req); err != nil {
		_ = stageexec.WriteHeader(out, stageexec.HelperResponse{Schema: stageexec.ProtocolSchema, OK: false, ErrorCode: stageexec.HelperErrInvalidRequest})
		return 2
	}
	_ = stageexec.WriteHeader(out, stageexec.HelperResponse{Schema: stageexec.ProtocolSchema, OK: false, ErrorCode: stageexec.HelperErrRuntimeUnavail})
	return 2
}
