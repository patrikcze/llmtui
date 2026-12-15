package mlxrt

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// RuntimeMetaName is the optional build provenance metadata written by
// workers/mlx/build.sh alongside SHA256SUMS.
const RuntimeMetaName = "RUNTIME_META.json"

// RuntimeTrustClass distinguishes locally generated checksum verification from
// publisher-authenticated runtime pinning (Audit F-05).
type RuntimeTrustClass string

const (
	// TrustLocalUserBuilt indicates files match a locally generated SHA256SUMS
	// in the runtime directory, without a compiled-in publisher trust anchor.
	TrustLocalUserBuilt RuntimeTrustClass = "local_user_built"
	// TrustOfficialPinned is reserved for a future compiled-in pin_mlx.json.
	TrustOfficialPinned RuntimeTrustClass = "official_pinned"
)

// Summary returns an honest human-readable trust description.
func (t RuntimeTrustClass) Summary() string {
	switch t {
	case TrustOfficialPinned:
		return "official LLMTUI-managed runtime (pin verified)"
	default:
		return "local user-built runtime (local checksums verified; publisher provenance not independently established)"
	}
}

// RuntimeMetadata holds parsed RUNTIME_META.json fields when present.
type RuntimeMetadata struct {
	Engine            string `json:"engine"`
	Variant           string `json:"variant"`
	Arch              string `json:"arch"`
	EffectiveMinMacOS string `json:"effective_min_macos"`
	ProtocolVersion   int    `json:"protocol_version"`
	TrustClass        string `json:"trust_class"`
	OllamaVersion     string `json:"ollama_version"`
	OllamaCommit      string `json:"ollama_commit"`
	MLXCommit         string `json:"mlx_commit"`
	MLXCCommit        string `json:"mlx_c_commit"`
	XGrammarVersion   string `json:"xgrammar_version"`
	PatchSHA256       string `json:"patch_sha256"`
	LicensesComplete  bool   `json:"licenses_complete"`
}

// RuntimeVerification is the detailed result of VerifyRuntimeDetail.
type RuntimeVerification struct {
	Sums       string
	TrustClass RuntimeTrustClass
	Meta       RuntimeMetadata
	HasMeta    bool
}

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

// ReadRuntimeMeta reads RUNTIME_META.json from dir if present. Older locally
// built runtimes without RUNTIME_META.json return (zero, false).
func ReadRuntimeMeta(dir string) (RuntimeMetadata, bool) {
	data, err := os.ReadFile(filepath.Join(dir, RuntimeMetaName))
	if err != nil {
		return RuntimeMetadata{}, false
	}
	var m RuntimeMetadata
	if err := json.Unmarshal(data, &m); err != nil {
		return RuntimeMetadata{}, false
	}
	return m, true
}

// VerifyRuntime checks every file under dir against SHA256SUMS. A file that
// is missing, differs, is not listed, or is a symlink fails verification. It
// returns the digest of SHA256SUMS itself, which identifies the runtime
// build.
func VerifyRuntime(dir string) (string, error) {
	res, err := VerifyRuntimeDetail(dir)
	if err != nil {
		return "", err
	}
	return res.Sums, nil
}

// VerifyRuntimeDetail verifies every file under dir against SHA256SUMS and
// returns the runtime's trust classification and optional build metadata.
func VerifyRuntimeDetail(dir string) (RuntimeVerification, error) {
	if err := ProbeRuntime(dir); err != nil {
		return RuntimeVerification{}, err
	}
	sumsData, err := os.ReadFile(filepath.Join(dir, SumsName))
	if err != nil {
		return RuntimeVerification{}, err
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
			return RuntimeVerification{}, fmt.Errorf("malformed %s line %q", SumsName, line)
		}
		rel := filepath.Clean(strings.TrimPrefix(name, "./"))
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return RuntimeVerification{}, fmt.Errorf("%s names a path outside the runtime: %q", SumsName, name)
		}
		want[rel] = strings.ToLower(digest)
	}
	if _, ok := want[WorkerName]; !ok {
		return RuntimeVerification{}, fmt.Errorf("%s does not list %s", SumsName, WorkerName)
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
		return RuntimeVerification{}, err
	}
	for rel := range want {
		if !seen[rel] {
			return RuntimeVerification{}, fmt.Errorf("MLX runtime file listed in %s is missing: %s", SumsName, rel)
		}
	}
	sum := sha256.Sum256(sumsData)
	meta, hasMeta := ReadRuntimeMeta(dir)
	return RuntimeVerification{
		Sums:       hex.EncodeToString(sum[:]),
		TrustClass: TrustLocalUserBuilt,
		Meta:       meta,
		HasMeta:    hasMeta,
	}, nil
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
