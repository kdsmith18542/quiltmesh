package stageexec

import "strings"

// Execution providers the stage helper may be asked to use. Unknown providers
// are rejected before any graph is loaded (fail closed). "cpu" is the default
// and remains available everywhere; the rest require the corresponding ONNX
// Runtime build (CUDA / TensorRT / CoreML / DirectML / OpenVINO).
const (
	ProviderCPU      = "cpu"
	ProviderCUDA     = "cuda"
	ProviderTensorRT = "tensorrt"
	ProviderCoreML   = "coreml"
	ProviderDirectML = "dml"
	ProviderOpenVINO = "openvino"
)

// allowedProviders is the explicit policy list. Empty request fields mean CPU.
var allowedProviders = map[string]bool{
	ProviderCPU:      true,
	ProviderCUDA:     true,
	ProviderTensorRT: true,
	ProviderCoreML:   true,
	ProviderDirectML: true,
	ProviderOpenVINO: true,
}

// NormalizeExecutionProvider lowercases/trims a provider request and returns
// the canonical name. Empty means CPU. Anything outside the allowlist is
// rejected so a donor/stage config cannot name an arbitrary accelerator.
func NormalizeExecutionProvider(s string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(s))
	if p == "" {
		return ProviderCPU, true
	}
	if !allowedProviders[p] {
		return "", false
	}
	return p, true
}

// IsAcceleratorProvider reports whether the provider uses a GPU/accelerator
// (as opposed to the CPU EP). Callers use this to enforce resource classes
// and to skip CPU-only defaults.
func IsAcceleratorProvider(p string) bool {
	return p != "" && p != ProviderCPU
}
