// qm-stage-exec is the sandboxed ONNX pipeline-stage executor helper invoked
// by qm-daemon. It validates the signed stage graph against the request's op
// and weight-file allowlists, runs one tensor through ONNX Runtime and emits
// one bounded output tensor over a strict stdio framing protocol. It never
// logs prompts, tensors or runtime error text.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

type pathListFlag []string

func (p *pathListFlag) String() string { return strings.Join(*p, ",") }
func (p *pathListFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("empty path")
	}
	*p = append(*p, v)
	return nil
}

func main() {
	onnxRuntime := flag.String("onnxruntime", os.Getenv("QUILTMESH_ONNXRUNTIME"), "path to ONNX Runtime shared library")
	sandbox := flag.Bool("sandbox", false, "apply tighter OS sandbox confinement before running requests")
	sandboxGPU := flag.Bool("sandbox-gpu", false, "allow accelerator device nodes inside the stage sandbox")
	var sandboxDirs, sandboxFiles pathListFlag
	flag.Var(&sandboxDirs, "sandbox-ro-dir", "read-only directory allowed inside the stage sandbox (repeatable)")
	flag.Var(&sandboxFiles, "sandbox-ro-file", "read-only file allowed inside the stage sandbox (repeatable)")
	flag.Parse()
	if err := applyStageHelperSandbox(*sandbox, *sandboxGPU, sandboxDirs, sandboxFiles); err != nil {
		fmt.Fprintln(os.Stderr, "qm-stage-exec: stage sandbox unavailable")
		os.Exit(2)
	}
	os.Exit(runStageHelper(os.Stdin, os.Stdout, *onnxRuntime))
}
