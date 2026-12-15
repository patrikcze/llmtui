package mlxrt

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// WorkerName is the worker executable inside the runtime directory.
const WorkerName = "llmtui-mlx-worker"

// SumsName lists "<sha256>  ./<path>" for every file of the runtime.
const SumsName = "SHA256SUMS"

// Supported reports whether this platform can run the MLX engine.
func Supported() bool { return supportedPlatform() }

// supportedPlatform is a variable so tests run the client on every platform.
var supportedPlatform = func() bool { return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" }

// ErrUnsupportedPlatform is returned when engine: mlx is selected elsewhere.
var ErrUnsupportedPlatform = fmt.Errorf("engine: mlx requires macOS on Apple Silicon (darwin/arm64); this is %s/%s and llmtui does not fall back to llama.cpp", runtime.GOOS, runtime.GOARCH)

// ProbeRuntime is the cheap check used by health probes: the worker and
// the sums file exist. It reads no file contents.
func ProbeRuntime(dir string) error {
	for _, name := range []string{WorkerName, SumsName} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("MLX runtime incomplete at %s: %w (build it with workers/mlx/build.sh)", dir, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("MLX runtime file %s is not a regular file", filepath.Join(dir, name))
		}
	}
	return nil
}

// VerifyRuntime checks every file under dir against SHA256SUMS. A file that
// is missing, differs, is not listed, or is a symlink fails verification. It
// returns the digest of SHA256SUMS itself, which identifies the runtime
// build.
func VerifyRuntime(dir string) (string, error) {
	if err := ProbeRuntime(dir); err != nil {
		return "", err
	}
	sumsData, err := os.ReadFile(filepath.Join(dir, SumsName))
	if err != nil {
		return "", err
	}
	want := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(sumsData)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		digest, name, ok := strings.Cut(line, "  ")
		if !ok || len(digest) != 64 {
			return "", fmt.Errorf("malformed %s line %q", SumsName, line)
		}
		rel := filepath.Clean(strings.TrimPrefix(name, "./"))
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%s names a path outside the runtime: %q", SumsName, name)
		}
		want[rel] = strings.ToLower(digest)
	}
	if _, ok := want[WorkerName]; !ok {
		return "", fmt.Errorf("%s does not list %s", SumsName, WorkerName)
	}
	seen := map[string]bool{}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("MLX runtime contains a symlink, which is not allowed: %s", rel)
		}
		if d.IsDir() || rel == SumsName {
			return nil
		}
		digest, ok := want[rel]
		if !ok {
			return fmt.Errorf("MLX runtime contains an unlisted file: %s", rel)
		}
		got, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if got != digest {
			return fmt.Errorf("MLX runtime file %s does not match %s", rel, SumsName)
		}
		seen[rel] = true
		return nil
	})
	if err != nil {
		return "", err
	}
	for rel := range want {
		if !seen[rel] {
			return "", fmt.Errorf("MLX runtime file listed in %s is missing: %s", SumsName, rel)
		}
	}
	sum := sha256.Sum256(sumsData)
	return hex.EncodeToString(sum[:]), nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
