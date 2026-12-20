package stageexec

import "testing"

func TestNormalizeExecutionProvider(t *testing.T) {
	for in, want := range map[string]string{
		"":          ProviderCPU,
		"cpu":       ProviderCPU,
		"CPU":       ProviderCPU,
		"  cpu  ":   ProviderCPU,
		"cuda":      ProviderCUDA,
		"CUDA":      ProviderCUDA,
		"tensorrt":  ProviderTensorRT,
		"coreml":    ProviderCoreML,
		"dml":       ProviderDirectML,
		"openvino":  ProviderOpenVINO,
	} {
		got, ok := NormalizeExecutionProvider(in)
		if !ok || got != want {
			t.Fatalf("Normalize(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"gpu", "npu", "tpu", "cuda0", "cpu;rm -rf"} {
		if got, ok := NormalizeExecutionProvider(in); ok {
			t.Fatalf("Normalize(%q) accepted as %q", in, got)
		}
	}
}

func TestIsAcceleratorProvider(t *testing.T) {
	if IsAcceleratorProvider(ProviderCPU) || IsAcceleratorProvider("") {
		t.Fatal("cpu/empty must not be accelerators")
	}
	for _, p := range []string{ProviderCUDA, ProviderTensorRT, ProviderCoreML, ProviderDirectML, ProviderOpenVINO} {
		if !IsAcceleratorProvider(p) {
			t.Fatalf("%s should be an accelerator", p)
		}
	}
}
