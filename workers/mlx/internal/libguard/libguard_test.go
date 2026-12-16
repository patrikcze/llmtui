package libguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupRuntimeTree(t *testing.T, variantDir string) (string, string) {
	t.Helper()
	root := t.TempDir()
	exe := filepath.Join(root, "llmtui-mlx-worker")
	if err := os.WriteFile(exe, []byte("bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(root, "lib", "ollama", variantDir)
	if err := os.MkdirAll(libDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(libDir, "libmlxc.dylib")
	if err := os.WriteFile(lib, []byte("dylib"), 0o600); err != nil {
		t.Fatal(err)
	}
	return exe, lib
}

func TestValidateLoadedLibraryAcceptsValidVariants(t *testing.T) {
	for _, tc := range []struct {
		dir, want string
	}{
		{"mlx_metal_v3", "metal_v3"},
		{"mlx_metal_v4", "metal_v4"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			exe, lib := setupRuntimeTree(t, tc.dir)
			got, err := ValidateLoadedLibrary(exe, lib)
			if err != nil || got != tc.want {
				t.Fatalf("ValidateLoadedLibrary = %q, %v; want %q, nil", got, err, tc.want)
			}
		})
	}
}

func TestValidateLoadedLibraryRejectsInvalidAndExternalPaths(t *testing.T) {
	exe, _ := setupRuntimeTree(t, "mlx_metal_v4")
	parentRoot := filepath.Dir(filepath.Dir(exe))

	// Parent-directory fallback attempt (exe_dir/../lib/ollama/...)
	parentLib := filepath.Join(parentRoot, "lib", "ollama", "mlx_metal_v4", "libmlxc.dylib")
	if err := os.MkdirAll(filepath.Dir(parentLib), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentLib, []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unsupported variant (cuda)
	_, cudaLib := setupRuntimeTree(t, "mlx_cuda_v13")

	// Symlinked dylib inside runtime tree
	symRoot := t.TempDir()
	symExe := filepath.Join(symRoot, "llmtui-mlx-worker")
	if err := os.WriteFile(symExe, []byte("bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(symRoot, "lib", "ollama", "mlx_metal_v4")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symLib := filepath.Join(symDir, "libmlxc.dylib")
	if err := os.Symlink(parentLib, symLib); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		exe     string
		lib     string
		wantErr string
	}{
		{"parent fallback", exe, parentLib, "outside verified runtime root"},
		{"external homebrew path", exe, "/opt/homebrew/lib/libmlxc.dylib", "outside verified runtime root"},
		{"relative path", exe, "lib/ollama/mlx_metal_v4/libmlxc.dylib", "not absolute"},
		{"cuda variant", filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(cudaLib)))), "llmtui-mlx-worker"), cudaLib, "not an allowed Metal variant"},
		{"symlink inside runtime", symExe, symLib, "disallowed symlink"},
		{"root dir fallback", exe, filepath.Join(filepath.Dir(exe), "libmlxc.dylib"), "expected layout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateLoadedLibrary(tc.exe, tc.lib); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestCompareOSVersionIsNumeric(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"14.0", "26.2", -1},
		{"26.2", "26.2", 0},
		{"26.10", "26.2", 1}, // lexicographic compare would fail here
		{"27.2.1", "26.2", 1},
		{"15.4", "14.0", 1},
	}
	for _, tc := range cases {
		got, err := CompareOSVersion(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareOSVersion(%q, %q) = %d, %v; want %d", tc.a, tc.b, got, err, tc.want)
		}
	}
}
