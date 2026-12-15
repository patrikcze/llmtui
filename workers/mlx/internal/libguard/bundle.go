package libguard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MandatoryLicenseFiles lists the upstream license and NOTICE files required
// for redistribution of a staged MLX runtime bundle (Audit F-01).
var MandatoryLicenseFiles = []string{
	"OLLAMA_LICENSE",
	"MLX_LICENSE",
	"MLX_C_LICENSE",
	"XGRAMMAR_LICENSE",
	"XGRAMMAR_NOTICE",
	"DLPACK_LICENSE",
	"PICOJSON_LICENSE",
}

// RuntimeMeta mirrors RUNTIME_META.json written by workers/mlx/build.sh.
type RuntimeMeta struct {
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

// ValidateStagedLicenses checks that every mandatory license and Apache-2.0
// NOTICE file exists as a non-empty regular file under <runtimeDir>/licenses.
func ValidateStagedLicenses(runtimeDir string) ([]string, error) {
	licDir := filepath.Join(runtimeDir, "licenses")
	var missing []string
	for _, name := range MandatoryLicenseFiles {
		info, err := os.Lstat(filepath.Join(licDir, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return missing, fmt.Errorf("staged MLX runtime is missing mandatory license/notice file(s): %s", strings.Join(missing, ", "))
	}
	return nil, nil
}

// ReadRuntimeMeta parses RUNTIME_META.json from runtimeDir and validates its
// core fields.
func ReadRuntimeMeta(runtimeDir string) (RuntimeMeta, error) {
	data, err := os.ReadFile(filepath.Join(runtimeDir, "RUNTIME_META.json"))
	if err != nil {
		return RuntimeMeta{}, err
	}
	var meta RuntimeMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return RuntimeMeta{}, fmt.Errorf("parse RUNTIME_META.json: %w", err)
	}
	if meta.Engine != "mlx" {
		return RuntimeMeta{}, fmt.Errorf("unexpected runtime engine %q", meta.Engine)
	}
	if _, err := ValidateVariant(meta.Variant); err != nil {
		return RuntimeMeta{}, err
	}
	if _, err := CompareOSVersion(meta.EffectiveMinMacOS, "14.0"); err != nil {
		return RuntimeMeta{}, fmt.Errorf("invalid effective_min_macos %q: %w", meta.EffectiveMinMacOS, err)
	}
	return meta, nil
}
