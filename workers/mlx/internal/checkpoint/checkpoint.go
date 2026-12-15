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

type quantBlockRef struct {
	label string
	block map[string]json.RawMessage
}

type quantSummary struct {
	label     string
	hasBits   bool
	bits      int
	hasGroup  bool
	groupSize int
	hasMode   bool
	mode      string
}

func summarizeQuantBlock(label string, block map[string]json.RawMessage) (quantSummary, error) {
	s := quantSummary{label: label}
	if b, ok := block["bits"]; ok {
		if err := json.Unmarshal(b, &s.bits); err != nil {
			return s, fmt.Errorf("%s.bits: %w", label, err)
		}
		s.hasBits = true
	}
	if g, ok := block["group_size"]; ok {
		if err := json.Unmarshal(g, &s.groupSize); err != nil {
			return s, fmt.Errorf("%s.group_size: %w", label, err)
		}
		s.hasGroup = true
	}
	if m, ok := block["mode"]; ok {
		if err := json.Unmarshal(m, &s.mode); err != nil {
			return s, fmt.Errorf("%s.mode: %w", label, err)
		}
		s.mode = strings.TrimSpace(s.mode)
		if s.mode != "" {
			s.hasMode = true
		}
	}
	return s, nil
}

func checkQuantConflicts(blocks []quantBlockRef) error {
	var first *quantSummary
	for _, ref := range blocks {
		cur, err := summarizeQuantBlock(ref.label, ref.block)
		if err != nil {
			return err
		}
		if !cur.hasBits && !cur.hasGroup && !cur.hasMode {
			continue
		}
		if first == nil {
			c := cur
			first = &c
			continue
		}
		if first.hasBits && cur.hasBits && first.bits != cur.bits {
			return fmt.Errorf("conflicting quantization metadata: %s.bits=%d differs from %s.bits=%d", first.label, first.bits, cur.label, cur.bits)
		}
		if first.hasGroup && cur.hasGroup && first.groupSize != cur.groupSize {
			return fmt.Errorf("conflicting quantization metadata: %s.group_size=%d differs from %s.group_size=%d", first.label, first.groupSize, cur.label, cur.groupSize)
		}
		if first.hasMode && cur.hasMode && !strings.EqualFold(first.mode, cur.mode) {
			return fmt.Errorf("conflicting quantization metadata: %s.mode=%q differs from %s.mode=%q", first.label, first.mode, cur.label, cur.mode)
		}
	}
	return nil
}

// CheckUniformQuantization refuses mlx-lm mixed-precision checkpoints and
// checkpoints with conflicting quantization blocks across quantization,
// quantization_config, and text_config.quantization. The pinned Ollama import
// reads only global bits/group_size, so mixed-precision checkpoints otherwise
// import cleanly and fail inside MLX at load.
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
	refs := []quantBlockRef{
		{label: "quantization", block: cfg.Quantization},
		{label: "quantization_config", block: cfg.QuantizationConfig},
		{label: "text_config.quantization", block: cfg.TextConfig.Quantization},
	}
	if err := checkQuantConflicts(refs); err != nil {
		return err
	}
	for _, ref := range refs {
		block := ref.block
		if len(block) == 0 {
			continue
		}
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
// Consistently inspects quantization, quantization_config, and
// text_config.quantization (matching CheckUniformQuantization) and refuses
// conflicting metadata rather than guessing (Audit F-10).
//
// When any quantization block omits mode and every quantized tensor in the
// safetensors headers has the affine ".biases" companion, the import reads
// from a staging directory inside the store: symlinks to every source file,
// and a copy of config.json with "mode": "affine" added. The source directory
// is never written.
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

	parseBlock := func(raw json.RawMessage) (map[string]json.RawMessage, bool) {
		if len(raw) == 0 {
			return nil, false
		}
		var block map[string]json.RawMessage
		if json.Unmarshal(raw, &block) != nil || len(block) == 0 {
			return nil, false
		}
		return block, true
	}

	qBlock, hasQ := parseBlock(cfg["quantization"])
	qcBlock, hasQC := parseBlock(cfg["quantization_config"])
	var textCfg map[string]json.RawMessage
	var tqBlock map[string]json.RawMessage
	var hasTQ bool
	if rawText, ok := cfg["text_config"]; ok && len(rawText) > 0 {
		if json.Unmarshal(rawText, &textCfg) == nil && len(textCfg) > 0 {
			tqBlock, hasTQ = parseBlock(textCfg["quantization"])
		}
	}

	var refs []quantBlockRef
	if hasQ {
		refs = append(refs, quantBlockRef{label: "quantization", block: qBlock})
	}
	if hasQC {
		refs = append(refs, quantBlockRef{label: "quantization_config", block: qcBlock})
	}
	if hasTQ {
		refs = append(refs, quantBlockRef{label: "text_config.quantization", block: tqBlock})
	}
	if len(refs) == 0 {
		return source, nil, cleanup, nil
	}
	if err := checkQuantConflicts(refs); err != nil {
		return "", nil, cleanup, err
	}

	needsMode := func(label string, block map[string]json.RawMessage) (bool, string, error) {
		s, err := summarizeQuantBlock(label, block)
		if err != nil {
			return false, "", err
		}
		return s.hasBits && !s.hasMode, s.mode, nil
	}

	explicitMode := ""
	needQ, needQC, needTQ := false, false, false
	if hasQ {
		var m string
		if needQ, m, err = needsMode("quantization", qBlock); err != nil {
			return "", nil, cleanup, err
		}
		if m != "" {
			explicitMode = m
		}
	}
	if hasQC {
		var m string
		if needQC, m, err = needsMode("quantization_config", qcBlock); err != nil {
			return "", nil, cleanup, err
		}
		if m != "" {
			explicitMode = m
		}
	}
	if hasTQ {
		var m string
		if needTQ, m, err = needsMode("text_config.quantization", tqBlock); err != nil {
			return "", nil, cleanup, err
		}
		if m != "" {
			explicitMode = m
		}
	}

	if !needQ && !needQC && !needTQ {
		return source, nil, cleanup, nil
	}
	if explicitMode != "" && !strings.EqualFold(explicitMode, "affine") {
		return "", nil, cleanup, fmt.Errorf("conflicting quantization metadata: one block declares mode %q while another omits mode; refusing to guess", explicitMode)
	}

	affine, err := allQuantizedTensorsAffine(source)
	if err != nil {
		return "", nil, cleanup, err
	}
	if !affine {
		return "", nil, cleanup, errors.New("quantization block has no mode and the tensors are not in MLX affine layout (.scales with .biases); refusing to guess")
	}

	if needQ {
		qBlock["mode"] = json.RawMessage(`"affine"`)
		if cfg["quantization"], err = json.Marshal(qBlock); err != nil {
			return "", nil, cleanup, err
		}
		normalized = append(normalized, "quantization.mode=affine")
	}
	if needQC {
		qcBlock["mode"] = json.RawMessage(`"affine"`)
		if cfg["quantization_config"], err = json.Marshal(qcBlock); err != nil {
			return "", nil, cleanup, err
		}
		normalized = append(normalized, "quantization_config.mode=affine")
	}
	if needTQ {
		tqBlock["mode"] = json.RawMessage(`"affine"`)
		if textCfg["quantization"], err = json.Marshal(tqBlock); err != nil {
			return "", nil, cleanup, err
		}
		if cfg["text_config"], err = json.Marshal(textCfg); err != nil {
			return "", nil, cleanup, err
		}
		normalized = append(normalized, "text_config.quantization.mode=affine")
	}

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
