package tui

import (
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

type nativeDiagnosticsProvider struct {
	requestCountingProvider
	native embedded.NativeDiagnostics
}

func (p *nativeDiagnosticsProvider) NativeDiagnostics() embedded.NativeDiagnostics { return p.native }

// /doctor names the loaded llama.cpp version and every ggml backend library
// that failed to open, since ggml itself silently falls back to the CPU. Both
// come from native code and the file system, so they are sanitized.
func TestDoctorReportShowsNativeVersionAndBackendLoadErrors(t *testing.T) {
	prov := &nativeDiagnosticsProvider{native: embedded.NativeDiagnostics{
		Loaded: true, Registrations: 3, Devices: 2,
		LlamaVersion:      "0.6.0",
		BackendLoadErrors: []string{"libggml-vulkan.so: libvulkan.so.1: cannot open\x1b[31m shared object file"},
	}}
	cfg := newTestModel(t).cfg

	report := doctorReport(prov, config.ProviderConfig{Type: "embedded"}, "model.gguf", cfg, 4096, "test")

	for _, want := range []string{"3 registered, 2 devices", "0.6.0", "libggml-vulkan.so: libvulkan.so.1: cannot open"} {
		if !strings.Contains(report, want) {
			t.Errorf("doctor report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "\x1b[31m") {
		t.Errorf("doctor report contains an unsanitized escape sequence:\n%q", report)
	}
}

func TestDoctorReportShowsMLXWorkerAndMemoryDiagnostics(t *testing.T) {
	prov := &nativeDiagnosticsProvider{native: embedded.NativeDiagnostics{
		Loaded:             true,
		Engine:             embedded.EngineMLX,
		MLXVersion:         "0.32.5\x1b[31m-87",
		OllamaVersion:      "v0.40.22",
		ProtocolVersion:    3,
		RuntimeVariant:     "metal_v4",
		EffectiveMinMacOS:  "26.2",
		RuntimeTrust:       "local user-built runtime (local checksums verified; publisher provenance not independently established)",
		MetalActive:        true,
		Device:             "metal",
		ActiveMemoryBytes:  2400 << 20,
		PeakMemoryBytes:    2750 << 20,
		CacheMemoryBytes:   12 << 20,
		MemoryPressureNote: "MLX memory high\x1b[32m — lower context_size",
	}}
	cfg := newTestModel(t).cfg

	report := doctorReport(prov, config.ProviderConfig{Type: "embedded", Engine: "mlx"}, "/models/qwen3", cfg, 8192, "test")

	for _, want := range []string{
		"engine",
		"mlx",
		"mlx worker",
		"0.32.5-87 (ollama v0.40.22) [protocol v3]",
		"mlx variant",
		"metal_v4 (effective min macOS 26.2)",
		"mlx device",
		"✓ Metal GPU initialized (metal)",
		"mlx trust",
		"local user-built runtime",
		"mlx memory",
		"active 2.3 GiB, peak 2.7 GiB, allocator cache 12.0 MiB",
		"mlx memory status",
		"MLX memory high — lower context_size",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("doctor report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "\x1b[") {
		t.Errorf("doctor report contains an unsanitized escape sequence:\n%q", report)
	}
}
