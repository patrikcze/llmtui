// Package libguard enforces LLMTUI's runtime-directory boundary and variant
// policy for llmtui-mlx-worker's native libraries (Audit F-02 and F-03).
package libguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var metalVariantDirPattern = regexp.MustCompile(`^mlx_metal_v([0-9]+)$`)

// SupportedVariants lists the MLX Metal runtime variants built by
// workers/mlx/build-mlx-libs.sh and supported by llmtui-mlx-worker.
var SupportedVariants = map[string]string{
	"metal_v3": "14.0",
	"metal_v4": "26.2",
}

// ValidateVariant checks that variant is a known MLX Metal variant name
// ("metal_v3" or "metal_v4") and returns its effective minimum macOS version.
func ValidateVariant(variant string) (string, error) {
	minos, ok := SupportedVariants[variant]
	if !ok {
		return "", fmt.Errorf("unsupported MLX Metal variant %q (supported: metal_v3, metal_v4)", variant)
	}
	return minos, nil
}

// VariantDirName returns the runtime library subdirectory name (e.g.
// "mlx_metal_v4") for a validated variant.
func VariantDirName(variant string) (string, error) {
	if _, err := ValidateVariant(variant); err != nil {
		return "", err
	}
	return "mlx_" + variant, nil
}

// CompareOSVersion compares dotted numeric OS versions (e.g. "26.2" vs "14.0"
// or "26.10" vs "26.2") numerically rather than lexicographically.
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func CompareOSVersion(a, b string) (int, error) {
	pa, err := parseVersion(a)
	if err != nil {
		return 0, fmt.Errorf("parse OS version %q: %w", a, err)
	}
	pb, err := parseVersion(b)
	if err != nil {
		return 0, fmt.Errorf("parse OS version %q: %w", b, err)
	}
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		va, vb := 0, 0
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1, nil
		}
		if va > vb {
			return 1, nil
		}
	}
	return 0, nil
}

func parseVersion(v string) ([]int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, errors.New("empty version")
	}
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid version segment %q", p)
		}
		out[i] = n
	}
	return out, nil
}

// ValidateLoadedLibrary verifies as defense-in-depth that the loaded libmlxc
// path resides strictly inside <exeDir>/lib/ollama/mlx_metal_v<N>/libmlxc.dylib
// with no symlinks under <exeDir>, and returns the matched variant name (e.g.
// "metal_v4").
func ValidateLoadedLibrary(exePath, loadedPath string) (string, error) {
	if exePath == "" || loadedPath == "" {
		return "", errors.New("empty executable or loaded library path")
	}
	rawExeDir := filepath.Clean(filepath.Dir(exePath))
	resolvedExe, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		return "", fmt.Errorf("resolve worker executable: %w", err)
	}
	exeDir := filepath.Clean(filepath.Dir(resolvedExe))

	cleanLoaded := filepath.Clean(loadedPath)
	if !filepath.IsAbs(cleanLoaded) {
		return "", fmt.Errorf("loaded MLX library path %q is not absolute", loadedPath)
	}

	rel, err := filepath.Rel(exeDir, cleanLoaded)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		// Handle OS-level ancestor symlinks (such as macOS /var -> /private/var)
		// only when rawExeDir and exeDir refer to the exact same directory inode.
		rawInfo, rawErr := os.Stat(rawExeDir)
		resInfo, resErr := os.Stat(exeDir)
		if rawErr != nil || resErr != nil || !os.SameFile(rawInfo, resInfo) {
			return "", fmt.Errorf("loaded MLX library %q is outside verified runtime root %q", loadedPath, exeDir)
		}
		rel, err = filepath.Rel(rawExeDir, cleanLoaded)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("loaded MLX library %q is outside verified runtime root %q", loadedPath, exeDir)
		}
	}

	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 4 || parts[0] != "lib" || parts[1] != "ollama" || parts[3] != "libmlxc.dylib" {
		return "", fmt.Errorf("loaded MLX library %q does not match expected layout lib/ollama/mlx_metal_v<N>/libmlxc.dylib", rel)
	}
	m := metalVariantDirPattern.FindStringSubmatch(parts[2])
	if m == nil {
		return "", fmt.Errorf("loaded MLX library variant directory %q is not an allowed Metal variant", parts[2])
	}
	variant := "metal_v" + m[1]
	if _, err := ValidateVariant(variant); err != nil {
		return "", err
	}

	// Refuse any symlink anywhere inside exeDir along the path to libmlxc.dylib.
	cur := exeDir
	for _, seg := range parts {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("stat loaded MLX path %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("loaded MLX library path contains disallowed symlink %q", cur)
		}
	}
	return variant, nil
}
