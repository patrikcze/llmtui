package app

import (
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

func countingRuntimes(t *testing.T) (llama, mlx *int) {
	t.Helper()
	oldLlama, oldMLX := NewEmbeddedRuntime, NewEmbeddedMLXRuntime
	t.Cleanup(func() { NewEmbeddedRuntime, NewEmbeddedMLXRuntime = oldLlama, oldMLX })
	var l, m int
	NewEmbeddedRuntime = func() embedded.Runtime { l++; return oldLlama() }
	NewEmbeddedMLXRuntime = func() embedded.Runtime { m++; return oldMLX() }
	return &l, &m
}

func TestBuildProviderEngineSelection(t *testing.T) {
	cases := []struct {
		name               string
		engine             string
		wantLlama, wantMLX int
	}{
		{"omitted keeps llama.cpp", "", 1, 0},
		{"explicit llama.cpp", "llama.cpp", 1, 0},
		{"explicit mlx", "mlx", 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			llama, mlx := countingRuntimes(t)
			pc := config.ProviderConfig{Type: "embedded", Engine: tc.engine, ModelPath: "/models/m"}
			if _, err := BuildProvider("local", pc, config.NetworkConfig{}); err != nil {
				t.Fatal(err)
			}
			if *llama != tc.wantLlama || *mlx != tc.wantMLX {
				t.Fatalf("llama.cpp runtimes %d, MLX runtimes %d", *llama, *mlx)
			}
		})
	}
}

func TestBuildProviderEngineErrors(t *testing.T) {
	gpu := 10
	cases := []struct {
		name string
		pc   config.ProviderConfig
		ov   ActiveOverrides
		want string
	}{
		{"unknown engine", config.ProviderConfig{Type: "embedded", Engine: "cuda"}, ActiveOverrides{}, "unsupported embedded engine"},
		{"mlx block with llama engine", config.ProviderConfig{Type: "embedded", MLX: &config.EmbeddedMLXConfig{}}, ActiveOverrides{}, "set engine: mlx"},
		{"llama settings with mlx", config.ProviderConfig{Type: "embedded", Engine: "mlx", GPULayers: &gpu, KVCacheType: "q8_0", FlashAttention: "on",
			Sampling: &config.SamplingConfig{RepeatPenalty: 1.1}}, ActiveOverrides{}, "flash_attention, gpu_layers, kv_cache_type, sampling.repeat_penalty"},
		{"gpu flag with mlx", config.ProviderConfig{Type: "embedded", Engine: "mlx"}, ActiveOverrides{GPULayers: &gpu}, "--gpu-layers"},
		{"relative runtime dir", config.ProviderConfig{Type: "embedded", Engine: "mlx", MLX: &config.EmbeddedMLXConfig{RuntimeDir: "rt", StoreDir: "/s"}}, ActiveOverrides{}, "must be an absolute path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildProvider("local", tc.pc, config.NetworkConfig{}, tc.ov)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestBuildEmbeddedMLXOptions(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("default directories come from XDG_DATA_HOME, which Windows does not use")
	}
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	topK, minP := 20, 0.0
	ctx := 65536
	pc := config.ProviderConfig{Type: "embedded", Engine: "mlx", ModelPath: "/models/qwen", ContextSize: 8192,
		Sampling: &config.SamplingConfig{TopK: &topK, MinP: &minP, Seed: 3, Stop: []string{"END"}}}
	opts, err := buildEmbeddedMLXOptions("local", pc, ActiveOverrides{ContextSize: &ctx})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Engine != embedded.EngineMLX || opts.ContextSize != 65536 || opts.ModelPath != "/models/qwen" {
		t.Fatalf("opts = %+v", opts)
	}
	if opts.MLX.RuntimeDir != filepath.Join(data, "llmtui", "mlx", "runtime") || opts.MLX.StoreDir != filepath.Join(data, "llmtui", "mlx", "store") {
		t.Fatalf("dirs = %+v", opts.MLX)
	}
	// No llama.cpp ADR sampling defaults are injected for MLX.
	if opts.Sampling.TopK != 20 || opts.Sampling.MinP != 0 || opts.Sampling.RepeatPenalty != 0 || opts.Sampling.Seed != 3 {
		t.Fatalf("sampling = %+v", opts.Sampling)
	}
}
