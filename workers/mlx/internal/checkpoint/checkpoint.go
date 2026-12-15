// Package checkpoint validates and, where provably safe, normalizes local
// MLX/SafeTensors checkpoint directories before the pinned Ollama import
// reads them. It never writes to the source directory.
package checkpoint

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CheckUniformQuantization refuses mlx-lm mixed-precision checkpoints. Their
// config.json "quantization" block carries per-module overrides (for example
// 8-bit MLP projections in a 4-bit model). The pinned Ollama import reads only
// the global bits/group_size and labels every tensor with it, so such a model
// imports cleanly and then fails inside MLX at load
// ("[quantized_matmul] The shapes of the weight and scales are incompatible").
func CheckUniformQuantization(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return err
	}
	var cfg struct {
		Quantization       map[string]json.RawMessage `json:"quantization"`
		QuantizationConfig map[string]json.RawMessage `json:"quantization_config"`
		TextConfig         struct {
			Quantization map[string]json.RawMessage `json:"quantization"`
		} `json:"text_config"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config.json: %w", err)
	}
	for _, block := range []map[string]json.RawMessage{cfg.Quantization, cfg.QuantizationConfig, cfg.TextConfig.Quantization} {
		var global struct {
			Bits      int `json:"bits"`
			GroupSize int `json:"group_size"`
		}
		if b, ok := block["bits"]; ok {
			_ = json.Unmarshal(b, &global.Bits)
		}
		if g, ok := block["group_size"]; ok {
			_ = json.Unmarshal(g, &global.GroupSize)
		}
		mixed, example := 0, ""
		for key, raw := range block {
			var override struct {
				Bits      *int `json:"bits"`
				GroupSize *int `json:"group_size"`
			}
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &override) != nil {
				continue
			}
			if (override.Bits != nil && *override.Bits != global.Bits) ||
				(override.GroupSize != nil && *override.GroupSize != global.GroupSize) {
				mixed++
				if example == "" || key < example {
					example = key
				}
			}
		}
		if mixed > 0 {
			return fmt.Errorf("unsupported mixed-precision checkpoint: %d modules override the global %d-bit/group %d quantization (for example %q); the pinned MLX runtime supports only uniformly quantized MLX checkpoints",
				mixed, global.Bits, global.GroupSize, example)
		}
	}
	return nil
}

// NormalizeAffineMode works around the pinned Ollama import, which maps an
// MLX quantization block without "mode" to no quantization metadata at all.
// The runner then asks MLX to dequantize with mode "" and fails at load.
// mlx-lm itself treats a missing mode as "affine", and older mlx-lm wrote no
// mode, so many mlx-community checkpoints look like this.
//
// When mode is missing and every quantized tensor in the safetensors headers
// has the affine ".biases" companion, the import reads from a staging
// directory inside the store: symlinks to every source file, and a copy of
// config.json with "mode": "affine" added to that block. The source directory
// is never written. Otherwise the source is imported as is.
func NormalizeAffineMode(store, source string) (dir string, normalized []string, cleanup func(), err error) {
	cleanup = func() {}
	data, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil {
		return "", nil, cleanup, err
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", nil, cleanup, fmt.Errorf("parse config.json: %w", err)
	}
	needs := func(raw json.RawMessage) (map[string]json.RawMessage, bool) {
		var block map[string]json.RawMessage
		if json.Unmarshal(raw, &block) != nil {
			return nil, false
		}
		_, hasBits := block["bits"]
		_, hasMode := block["mode"]
		return block, hasBits && !hasMode
	}
	block, ok := needs(cfg["quantization"])
	if !ok {
		return source, nil, cleanup, nil
	}
	affine, err := allQuantizedTensorsAffine(source)
	if err != nil {
		return "", nil, cleanup, err
	}
	if !affine {
		return "", nil, cleanup, errors.New("quantization block has no mode and the tensors are not in MLX affine layout (.scales with .biases); refusing to guess")
	}
	block["mode"] = json.RawMessage(`"affine"`)
	if cfg["quantization"], err = json.Marshal(block); err != nil {
		return "", nil, cleanup, err
	}
	if raw, ok := cfg["quantization_config"]; ok {
		if qc, need := needs(raw); need {
			qc["mode"] = json.RawMessage(`"affine"`)
			if cfg["quantization_config"], err = json.Marshal(qc); err != nil {
				return "", nil, cleanup, err
			}
			normalized = append(normalized, "quantization_config.mode=affine")
		}
	}
	normalized = append([]string{"quantization.mode=affine"}, normalized...)

	staging, err := os.MkdirTemp(store, ".import-")
	if err != nil {
		return "", nil, cleanup, err
	}
	cleanup = func() { _ = os.RemoveAll(staging) }
	entries, err := os.ReadDir(source)
	if err != nil {
		cleanup()
		return "", nil, func() {}, err
	}
	for _, e := range entries {
		if e.Name() == "config.json" || e.IsDir() {
			continue
		}
		if err := os.Symlink(filepath.Join(source, e.Name()), filepath.Join(staging, e.Name())); err != nil {
			cleanup()
			return "", nil, func() {}, err
		}
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(staging, "config.json"), out, 0o600)
	}
	if err != nil {
		cleanup()
		return "", nil, func() {}, err
	}
	return staging, normalized, cleanup, nil
}

// allQuantizedTensorsAffine reads only the safetensors headers and reports
// whether at least one tensor is quantized and every ".scales" tensor has a
// matching ".biases" tensor, the MLX affine layout.
func allQuantizedTensorsAffine(dir string) (bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.safetensors"))
	if err != nil || len(files) == 0 {
		return false, fmt.Errorf("no safetensors files in %s", dir)
	}
	names := map[string]bool{}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return false, err
		}
		var n uint64
		err = binary.Read(f, binary.LittleEndian, &n)
		if err == nil && n > 256<<20 {
			err = fmt.Errorf("%s: safetensors header of %d bytes is too large", path, n)
		}
		var header map[string]json.RawMessage
		if err == nil {
			buf := make([]byte, n)
			if _, err = io.ReadFull(f, buf); err == nil {
				err = json.Unmarshal(buf, &header)
			}
		}
		f.Close()
		if err != nil {
			return false, fmt.Errorf("read %s header: %w", path, err)
		}
		for k := range header {
			names[k] = true
		}
	}
	quantized := 0
	for k := range names {
		if base, ok := strings.CutSuffix(k, ".scales"); ok {
			quantized++
			if !names[base+".biases"] {
				return false, nil
			}
		}
	}
	return quantized > 0, nil
}
