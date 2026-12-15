package mlxrt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/patrikcze/llmtui/internal/atomicfile"
)

// SidecarVersion is bumped on an incompatible change to Sidecar.
const SidecarVersion = 1

// importsDir is the store subdirectory holding llmtui's import records.
const importsDir = "llmtui-imports"

// ErrNotImported means the model directory has no import record in the
// store.
var ErrNotImported = errors.New("MLX model is not imported")

// ErrStale means the source directory changed after it was imported.
var ErrStale = errors.New("MLX import is stale: the source directory changed since it was imported")

// SourceFile records one top-level source file as it was when imported.
type SourceFile struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime_ns"`
}

// Sidecar is llmtui's record of one import, kept next to the store's own
// manifests. The worker owns the manifest; llmtui owns this file.
type Sidecar struct {
	Version         int          `json:"version"`
	Name            string       `json:"name"`
	Source          string       `json:"source"`
	Files           []SourceFile `json:"files"`
	ManifestDigest  string       `json:"manifest_digest"`
	Renderer        string       `json:"renderer"`
	Parser          string       `json:"parser"`
	Architecture    string       `json:"architecture"`
	ContextLength   int          `json:"context_length,omitempty"`
	Normalized      []string     `json:"normalized,omitempty"`
	ToolSupport     bool         `json:"tool_support"`
	Thinking        bool         `json:"thinking_support"`
	OllamaVersion   string       `json:"ollama_version,omitempty"`
	ProtocolVersion int          `json:"protocol_version,omitempty"`
	WorkerSums      string       `json:"worker_sums"`
}

// ImportName is the store name for a source directory: deterministic, so
// the provider can find an import from model_path alone.
func ImportName(source string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(source)))
	return "llmtui-" + hex.EncodeToString(sum[:8])
}

func sidecarPath(store, name string) string {
	return filepath.Join(store, importsDir, name+".json")
}

// ReadSidecar loads the import record for source, or ErrNotImported.
func ReadSidecar(store, source string) (Sidecar, error) {
	var s Sidecar
	data, err := os.ReadFile(sidecarPath(store, ImportName(source)))
	if errors.Is(err, os.ErrNotExist) {
		return s, ErrNotImported
	}
	if err != nil {
		return s, fmt.Errorf("read MLX import record: %w", err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("parse MLX import record: %w", err)
	}
	if s.Version != SidecarVersion {
		return s, fmt.Errorf("MLX import record version %d is not supported (want %d); re-run llmtui mlx import", s.Version, SidecarVersion)
	}
	if filepath.Clean(s.Source) != filepath.Clean(source) {
		return s, fmt.Errorf("MLX import record names %q, not %q", s.Source, source)
	}
	return s, nil
}

// WriteSidecar stores the import record with private permissions.
func WriteSidecar(store string, s Sidecar) error {
	dir := filepath.Join(store, importsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create MLX import records: %w", err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(sidecarPath(store, s.Name), append(data, '\n'), 0o600)
}

// SnapshotSource lists the top-level regular files of an MLX checkpoint
// directory (following symlinks, as Hugging Face snapshots use them) with
// their size and modification time.
func SnapshotSource(source string) ([]SourceFile, error) {
	entries, err := os.ReadDir(source)
	if err != nil {
		return nil, err
	}
	var files []SourceFile
	for _, e := range entries {
		info, err := os.Stat(filepath.Join(source, e.Name()))
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		files = append(files, SourceFile{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime().UnixNano()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

// CheckFresh compares the source directory with the import record using
// stat calls only, never reading weights.
func CheckFresh(s Sidecar) error {
	now, err := SnapshotSource(s.Source)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStale, err)
	}
	if len(now) != len(s.Files) {
		return ErrStale
	}
	for i := range now {
		if now[i] != s.Files[i] {
			return fmt.Errorf("%w (%s changed)", ErrStale, now[i].Name)
		}
	}
	return nil
}

// SourceArchitecture reads architectures[0] (or model_type) from the
// checkpoint's config.json without loading anything else.
func SourceArchitecture(source string) (string, int, error) {
	data, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil {
		return "", 0, err
	}
	var cfg struct {
		Architectures         []string `json:"architectures"`
		ModelType             string   `json:"model_type"`
		MaxPositionEmbeddings int      `json:"max_position_embeddings"`
		TextConfig            struct {
			MaxPositionEmbeddings int `json:"max_position_embeddings"`
		} `json:"text_config"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", 0, fmt.Errorf("parse config.json: %w", err)
	}
	ctx := cfg.MaxPositionEmbeddings
	if ctx == 0 {
		ctx = cfg.TextConfig.MaxPositionEmbeddings
	}
	if len(cfg.Architectures) > 0 && cfg.Architectures[0] != "" {
		return cfg.Architectures[0], ctx, nil
	}
	return cfg.ModelType, ctx, nil
}
