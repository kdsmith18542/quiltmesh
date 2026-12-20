// qm-stage-exec is the sandboxed ONNX pipeline-stage executor helper invoked
// by qm-daemon. It validates the signed stage graph against the request's op
// and weight-file allowlists, runs one tensor through ONNX Runtime and emits
// one bounded output tensor over a strict stdio framing protocol. It never
// logs prompts, tensors or runtime error text.
package main

import (
	"flag"
	"os"
)

func main() {
	onnxRuntime := flag.String("onnxruntime", os.Getenv("QUILTMESH_ONNXRUNTIME"), "path to ONNX Runtime shared library")
	flag.Parse()
	os.Exit(runStageHelper(os.Stdin, os.Stdout, *onnxRuntime))
}
