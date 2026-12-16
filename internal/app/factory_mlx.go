package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
	"github.com/patrikcze/llmtui/internal/runtime"
)

// buildEmbeddedMLXOptions resolves options for engine: mlx. Settings that
// only the llama.cpp engine understands are refused by name instead of
// being ignored or translated, so a provider block copied from a GGUF setup
// cannot quietly behave differently.
func buildEmbeddedMLXOptions(name string, pc config.ProviderConfig, ov ActiveOverrides) (embedded.Options, error) {
	if unsupported := llamaOnlySettings(pc, ov); len(unsupported) > 0 {
		return embedded.Options{}, fmt.Errorf("engine: mlx does not support %s; remove them from providers.%s (they configure llama.cpp only)", strings.Join(unsupported, ", "), name)
	}
	modelPath := pc.ModelPath
	if modelPath == "" {
		modelPath = pc.DefaultModel
	}
	if ov.Model != "" {
		modelPath = ov.Model
	}
	expanded, err := history.ExpandHome(modelPath)
	if err != nil {
		return embedded.Options{}, fmt.Errorf("expand model path %q: %w", modelPath, err)
	}
	if expanded != "" {
		if expanded, err = filepath.Abs(expanded); err != nil {
			return embedded.Options{}, err
		}
	}
	contextSize := pc.ContextSize
	if ov.ContextSize != nil {
		contextSize = *ov.ContextSize
	}
	if contextSize < 0 {
		return embedded.Options{}, fmt.Errorf("context_size %d must not be negative", contextSize)
	}
	mlxOpts, err := resolveMLXDirs(pc.MLX)
	if err != nil {
		return embedded.Options{}, err
	}
	var sampling embedded.Sampling
	if sc := pc.Sampling; sc != nil {
		if sc.TopK != nil {
			sampling.TopK = *sc.TopK
		}
		if sc.MinP != nil {
			sampling.MinP = *sc.MinP
		}
		sampling.Seed = sc.Seed
		sampling.Stop = sc.Stop
	}
	return embedded.Options{
		Engine:      embedded.EngineMLX,
		MLX:         mlxOpts,
		ModelPath:   expanded,
		ContextSize: contextSize,
		Sampling:    sampling,
	}, nil
}

// ResolveMLXDirs returns the MLX runtime and store directories for a
// provider's mlx block, defaulting to the llmtui data directory.
func ResolveMLXDirs(cfg *config.EmbeddedMLXConfig) (embedded.MLXOptions, error) {
	return resolveMLXDirs(cfg)
}

func resolveMLXDirs(cfg *config.EmbeddedMLXConfig) (embedded.MLXOptions, error) {
	var runtimeDir, storeDir string
	if cfg != nil {
		runtimeDir, storeDir = cfg.RuntimeDir, cfg.StoreDir
	}
	if runtimeDir == "" || storeDir == "" {
		data, err := runtime.DefaultPlatformConfig().DataDir()
		if err != nil {
			return embedded.MLXOptions{}, fmt.Errorf("resolve llmtui data directory: %w", err)
		}
		if runtimeDir == "" {
			runtimeDir = filepath.Join(data, "llmtui", "mlx", "runtime")
		}
		if storeDir == "" {
			storeDir = filepath.Join(data, "llmtui", "mlx", "store")
		}
	}
	out := embedded.MLXOptions{}
	for _, d := range []struct {
		dst  *string
		src  string
		name string
	}{{&out.RuntimeDir, runtimeDir, "mlx.runtime_dir"}, {&out.StoreDir, storeDir, "mlx.store_dir"}} {
		expanded, err := history.ExpandHome(d.src)
		if err != nil {
			return out, fmt.Errorf("expand %s %q: %w", d.name, d.src, err)
		}
		if !filepath.IsAbs(expanded) {
			return out, errors.New(d.name + " must be an absolute path")
		}
		*d.dst = filepath.Clean(expanded)
	}
	return out, nil
}

// llamaOnlySettings lists configured keys that the MLX engine cannot honor.
func llamaOnlySettings(pc config.ProviderConfig, ov ActiveOverrides) []string {
	var out []string
	add := func(set bool, key string) {
		if set {
			out = append(out, key)
		}
	}
	add(pc.MMProjPath != "", "mmproj_path")
	add(pc.LibraryPath != "", "library_path")
	add(pc.GPULayers != nil, "gpu_layers")
	add(ov.GPULayers != nil, "--gpu-layers")
	add(pc.Threads != 0, "threads")
	add(pc.ThreadsBatch != 0, "threads_batch")
	add(pc.BatchSize != 0, "batch_size")
	add(pc.UBatchSize != 0, "ubatch_size")
	add(pc.MoECacheMiB != 0, "moe_cache_mib")
	add(pc.ChatTemplate != "", "chat_template")
	add(pc.ToolFormat != "", "tool_format")
	add(pc.SWAFull, "swa_full")
	add(pc.KVCacheType != "", "kv_cache_type")
	add(pc.KVCache != nil, "kv_cache")
	add(pc.FlashAttention != "", "flash_attention")
	add(pc.Reasoning != nil, "reasoning")
	add(pc.Speculative != nil, "speculative")
	add(pc.RopeScalingType != "" || pc.RopeFreqBase != nil || pc.RopeFreqScale != nil || pc.YarnExtFactor != nil ||
		pc.YarnAttnFactor != nil || pc.YarnBetaFast != nil || pc.YarnBetaSlow != nil || pc.YarnOrigCtx != nil, "rope/yarn scaling")
	if sc := pc.Sampling; sc != nil {
		add(sc.RepeatPenalty != 0, "sampling.repeat_penalty")
		add(sc.RepeatLastN != 0, "sampling.repeat_last_n")
		add(sc.PresencePenalty != 0, "sampling.presence_penalty")
		add(sc.DRYMultiplier != 0 || sc.DRYBase != nil || sc.DRYAllowedLength != nil || sc.DRYPenaltyLastN != nil || sc.DRYSequenceBreakers != nil, "sampling.dry_*")
	}
	sort.Strings(out)
	return out
}
