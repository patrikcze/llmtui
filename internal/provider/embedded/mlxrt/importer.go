package mlxrt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
)

// ImportOptions describes one explicit `llmtui mlx import`.
type ImportOptions struct {
	Source     string
	RuntimeDir string
	StoreDir   string
	// Renderer and Parser override the worker's inferred prompt format and
	// tool parser by built-in name.
	Renderer string
	Parser   string
	// Progress receives the worker's diagnostic output.
	Progress io.Writer
}

// ImportResult is the stored import record.
type ImportResult = Sidecar

// Import copies an MLX checkpoint into the private store through the
// worker and records it for the provider. The source is only read. It runs
// only on explicit user action, never at startup.
func Import(ctx context.Context, o ImportOptions) (ImportResult, error) {
	if !Supported() {
		return ImportResult{}, ErrUnsupportedPlatform
	}
	if o.Source == "" {
		return ImportResult{}, errors.New("an MLX model directory is required")
	}
	source, err := filepath.Abs(o.Source)
	if err != nil {
		return ImportResult{}, err
	}
	if info, err := os.Stat(source); err != nil || !info.IsDir() {
		return ImportResult{}, fmt.Errorf("%s is not a directory", source)
	}
	arch, ctxLen, err := SourceArchitecture(source)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read %s: %w", filepath.Join(source, "config.json"), err)
	}
	sums, err := VerifyRuntime(o.RuntimeDir)
	if err != nil {
		return ImportResult{}, err
	}
	if err := os.MkdirAll(o.StoreDir, 0o700); err != nil {
		return ImportResult{}, fmt.Errorf("create MLX store: %w", err)
	}
	lock, err := acquireStoreLock(o.StoreDir, false)
	if err != nil {
		return ImportResult{}, err
	}
	defer lock.release()
	before, err := SnapshotSource(source)
	if err != nil {
		return ImportResult{}, err
	}

	name := ImportName(source)
	args := []string{"import", "--source", source, "--name", name}
	if o.Renderer != "" {
		args = append(args, "--renderer", o.Renderer)
	}
	if o.Parser != "" {
		args = append(args, "--parser", o.Parser)
	}
	proc, err := startWorker(o.RuntimeDir, o.StoreDir, args...)
	if err != nil {
		return ImportResult{}, err
	}
	_ = proc.stdin.Close() // import reads nothing from stdin
	var imported *wireImport
	for {
		ev, err := proc.waitEvent(ctx)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			proc.kill()
			return ImportResult{}, err
		}
		if err != nil {
			break // events closed: the worker exited
		}
		if ev.Event == "imported" {
			imported = &wireImport{wireEvent: ev}
		}
	}
	<-proc.exited
	if o.Progress != nil {
		_, _ = io.WriteString(o.Progress, proc.stderr.String())
	}
	if proc.waitErr != nil || imported == nil {
		return ImportResult{}, proc.exitError()
	}
	if imported.Protocol < MinProtocolVersion || imported.Protocol > ProtocolVersion {
		return ImportResult{}, fmt.Errorf("MLX worker speaks protocol %d, llmtui supports %d-%d; rebuild the worker", imported.Protocol, MinProtocolVersion, ProtocolVersion)
	}
	after, err := SnapshotSource(source)
	if err != nil {
		return ImportResult{}, err
	}
	if !reflect.DeepEqual(before, after) {
		return ImportResult{}, errors.New("the model directory changed during the import; run the import again")
	}
	side := Sidecar{
		Version:         SidecarVersion,
		Name:            name,
		Source:          source,
		Files:           before,
		ManifestDigest:  imported.ManifestDigest,
		Renderer:        imported.Renderer,
		Parser:          imported.Parser,
		Architecture:    arch,
		ContextLength:   ctxLen,
		Normalized:      imported.Normalized,
		ToolSupport:     imported.ToolSupport,
		Thinking:        imported.ThinkingSupport,
		OllamaVersion:   imported.Ollama,
		ProtocolVersion: imported.Protocol,
		WorkerSums:      sums,
	}
	if err := WriteSidecar(o.StoreDir, side); err != nil {
		return ImportResult{}, err
	}
	return side, nil
}

// wireImport is the worker's "imported" event.
type wireImport struct {
	wireEvent
}

// NativeToolsVerified reports whether an import's exact architecture, prompt
// format, tool parser, thinking mode, and worker compatibility profile have
// been verified end to end on real hardware (Audit F-08).
func NativeToolsVerified(s Sidecar) bool {
	if !s.ToolSupport {
		return false
	}
	if s.ProtocolVersion != 0 && (s.ProtocolVersion < MinProtocolVersion || s.ProtocolVersion > ProtocolVersion) {
		return false
	}
	for _, p := range verifiedToolProfiles {
		if s.Architecture != p.Architecture ||
			s.Renderer != p.Renderer ||
			s.Parser != p.Parser ||
			s.Thinking != p.Thinking {
			continue
		}
		// When the sidecar records OllamaVersion (protocol v3+), require an
		// exact match so an upstream bump cannot silently inherit verification.
		// Legacy v2 sidecars (OllamaVersion == "" && ProtocolVersion == 0)
		// remain accepted for the already-verified checkpoint.
		if s.OllamaVersion != "" && s.OllamaVersion != p.OllamaVersion {
			continue
		}
		if s.OllamaVersion == "" && s.ProtocolVersion >= ProtocolVersion {
			continue
		}
		return true
	}
	return false
}
