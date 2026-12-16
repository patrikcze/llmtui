package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/patrikcze/llmtui/internal/app"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
	"github.com/patrikcze/llmtui/internal/provider/embedded/mlxrt"
)

// newMLXCmd manages the optional MLX engine (ADR 0019). Nothing here runs
// unless the user types it.
func newMLXCmd(r *Root) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mlx",
		Short: "Manage MLX models for embedded providers with engine: mlx (experimental)",
		Long: "Import MLX checkpoints into llmtui's private MLX store and check the MLX worker.\n\n" +
			"The MLX engine is experimental and runs only on macOS on Apple Silicon. It uses a\n" +
			"separately built worker (workers/mlx/build.sh); see docs/embedded-mlx.md.",
	}
	cmd.AddCommand(newMLXImportCmd(r), newMLXStatusCmd(r), newMLXPruneCmd(r))
	return cmd
}

// mlxDirs resolves the runtime and store for a named provider, the active
// provider when it uses engine: mlx, or the defaults.
func mlxDirs(r *Root, providerName string) (embedded.MLXOptions, error) {
	if providerName != "" {
		pc, ok := r.cfg.Providers[strings.ToLower(providerName)]
		if !ok {
			return embedded.MLXOptions{}, fmt.Errorf("provider %q is not configured", providerName)
		}
		if pc.Type != "embedded" || !strings.EqualFold(strings.TrimSpace(pc.Engine), string(embedded.EngineMLX)) {
			return embedded.MLXOptions{}, fmt.Errorf("provider %q is not an embedded provider with engine: mlx", providerName)
		}
		return app.ResolveMLXDirs(pc.MLX)
	}
	var mlxCfg *config.EmbeddedMLXConfig
	if _, pc, ok := r.cfg.ActiveProvider(); ok && strings.EqualFold(strings.TrimSpace(pc.Engine), string(embedded.EngineMLX)) {
		mlxCfg = pc.MLX
	}
	return app.ResolveMLXDirs(mlxCfg)
}

func newMLXImportCmd(r *Root) *cobra.Command {
	var providerName, renderer, parser string
	cmd := &cobra.Command{
		Use:   "import <model-dir>",
		Short: "Import an MLX checkpoint directory into the private MLX store",
		Long: "Copies the checkpoint's weights into llmtui's private MLX store (it needs about as much\n" +
			"free disk as the checkpoint) and records it for engine: mlx. The source directory is only\n" +
			"read, nothing is downloaded, and no model code from the checkpoint is executed.\n\n" +
			"Use the same path as the provider's model_path. Re-run the import after the checkpoint\n" +
			"or the MLX worker changes.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dirs, err := mlxDirs(r, providerName)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Hour)
			defer cancel()
			fmt.Fprintf(os.Stderr, "Importing %s\n  store: %s\n", args[0], dirs.StoreDir)
			res, err := mlxrt.Import(ctx, mlxrt.ImportOptions{
				Source: args[0], RuntimeDir: dirs.RuntimeDir, StoreDir: dirs.StoreDir,
				Renderer: renderer, Parser: parser, Progress: os.Stderr,
			})
			if err != nil {
				return fmt.Errorf("mlx import: %w", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "✓ Imported %s\n", res.Source)
			fmt.Fprintf(out, "  architecture: %s\n", res.Architecture)
			fmt.Fprintf(out, "  content:      %s\n", res.ManifestDigest)
			fmt.Fprintf(out, "  prompt/tools: %s / %s\n", mlxOrNone(res.Renderer), mlxOrNone(res.Parser))
			if mlxrt.NativeToolsVerified(res) {
				fmt.Fprintln(out, "  native tools: verified pair")
			} else {
				fmt.Fprintln(out, "  native tools: not verified; llmtui uses its prompt-based tool protocol")
			}
			if len(res.Normalized) > 0 {
				fmt.Fprintf(out, "  normalized:   %s (in the import only; the source is unchanged)\n", strings.Join(res.Normalized, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&providerName, "provider", "", "use this provider's mlx.runtime_dir and mlx.store_dir")
	cmd.Flags().StringVar(&renderer, "renderer", "", "override the inferred built-in prompt renderer (e.g. qwen3-vl-instruct)")
	cmd.Flags().StringVar(&parser, "parser", "", "override the inferred built-in tool/reasoning parser")
	return cmd
}

func newMLXStatusCmd(r *Root) *cobra.Command {
	var providerName string
	cmd := &cobra.Command{
		Use:   "status [model-dir]",
		Short: "Verify the MLX worker and, optionally, a model's import",
		Long:  "Checks the platform, verifies every MLX worker file against SHA256SUMS and reports whether a\nmodel directory is imported and current. It starts no worker and loads no model.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			dirs, err := mlxDirs(r, providerName)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "runtime: %s\nstore:   %s\n", dirs.RuntimeDir, dirs.StoreDir)
			if !mlxrt.Supported() {
				return mlxrt.ErrUnsupportedPlatform
			}
			ver, err := mlxrt.VerifyRuntimeDetail(dirs.RuntimeDir)
			if err != nil {
				return fmt.Errorf("MLX runtime: %w", err)
			}
			sums := ver.Sums
			fmt.Fprintf(out, "✓ worker: %s (SHA256SUMS %s)\n", ver.TrustClass.Summary(), sums[:16])
			if ver.HasMeta && ver.Meta.Variant != "" {
				fmt.Fprintf(out, "  variant: %s (effective min macOS %s, licenses_complete=%t)\n", ver.Meta.Variant, ver.Meta.EffectiveMinMacOS, ver.Meta.LicensesComplete)
			}
			if len(args) == 0 {
				return nil
			}
			source, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			side, err := mlxrt.ReadSidecar(dirs.StoreDir, source)
			if errors.Is(err, mlxrt.ErrNotImported) {
				return fmt.Errorf("%s is not imported; run: llmtui mlx import %q", source, source)
			}
			if err != nil {
				return err
			}
			if err := mlxrt.CheckFresh(side); err != nil {
				return fmt.Errorf("%w; run: llmtui mlx import %q", err, source)
			}
			if side.WorkerSums != sums {
				return fmt.Errorf("%s was imported with a different worker build; run: llmtui mlx import %q", source, source)
			}
			fmt.Fprintf(out, "✓ %s imported (%s, %s / %s)\n", source, side.Architecture, mlxOrNone(side.Renderer), mlxOrNone(side.Parser))
			return nil
		},
	}
	cmd.Flags().StringVar(&providerName, "provider", "", "use this provider's mlx.runtime_dir and mlx.store_dir")
	return cmd
}

func newMLXPruneCmd(r *Root) *cobra.Command {
	var providerName string
	var apply bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Inspect or remove unreferenced blobs from llmtui's private MLX store",
		Long: "Inspects llmtui's private MLX store for unreferenced tensor blobs left behind by\n" +
			"re-imports. Defaults to dry-run (non-destructive). Pass --apply to delete\n" +
			"unreferenced blobs. Refuses to delete while an MLX worker or import is active,\n" +
			"or if any manifest/sidecar metadata cannot be read cleanly. Never touches source\n" +
			"checkpoints or ~/.ollama.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dirs, err := mlxDirs(r, providerName)
			if err != nil {
				return err
			}
			rep, err := mlxrt.PruneStore(dirs.StoreDir, apply)
			if err != nil {
				return fmt.Errorf("mlx prune: %w", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "store: %s\n", rep.StoreDir)
			fmt.Fprintf(out, "  manifests: %d, sidecars: %d, referenced blobs: %d\n", rep.ManifestCount, rep.SidecarCount, rep.ReferencedBlobs)
			if rep.StoreBusy {
				fmt.Fprintln(out, "  warning: store is currently locked by an active MLX worker or import; --apply will refuse until idle")
			}
			if len(rep.SkippedEntries) > 0 {
				fmt.Fprintf(out, "  skipped non-blob entries: %d\n", len(rep.SkippedEntries))
			}
			if len(rep.Unreferenced) == 0 {
				fmt.Fprintln(out, "✓ no unreferenced blobs found")
				return nil
			}
			if rep.DryRun {
				fmt.Fprintf(out, "dry-run: %d unreferenced blob(s), %d bytes reclaimable (pass --apply to delete)\n", len(rep.Unreferenced), rep.ReclaimableSize)
				return nil
			}
			fmt.Fprintf(out, "✓ deleted %d unreferenced blob(s), reclaimed %d bytes\n", rep.DeletedBlobs, rep.ReclaimedSize)
			return nil
		},
	}
	cmd.Flags().StringVar(&providerName, "provider", "", "use this provider's mlx.store_dir")
	cmd.Flags().BoolVar(&apply, "apply", false, "delete unreferenced blobs (default is dry-run)")
	return cmd
}

func mlxOrNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
