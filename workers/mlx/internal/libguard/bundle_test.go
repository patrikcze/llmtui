package libguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateStagedLicenses(t *testing.T) {
	dir := t.TempDir()
	licDir := filepath.Join(dir, "licenses")
	if err := os.MkdirAll(licDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range MandatoryLicenseFiles {
		if err := os.WriteFile(filepath.Join(licDir, name), []byte("license text\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if missing, err := ValidateStagedLicenses(dir); err != nil || len(missing) != 0 {
		t.Fatalf("complete bundle failed: missing=%v err=%v", missing, err)
	}

	// Removing Apache-2.0 XGRAMMAR_NOTICE must fail validation.
	if err := os.Remove(filepath.Join(licDir, "XGRAMMAR_NOTICE")); err != nil {
		t.Fatal(err)
	}
	missing, err := ValidateStagedLicenses(dir)
	if err == nil || len(missing) != 1 || missing[0] != "XGRAMMAR_NOTICE" {
		t.Fatalf("missing NOTICE: missing=%v err=%v", missing, err)
	}

	// Empty license file must also be rejected.
	if err := os.WriteFile(filepath.Join(licDir, "XGRAMMAR_NOTICE"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateStagedLicenses(dir); err == nil || !strings.Contains(err.Error(), "XGRAMMAR_NOTICE") {
		t.Fatalf("empty NOTICE should fail: %v", err)
	}
}

func TestReadRuntimeMeta(t *testing.T) {
	dir := t.TempDir()
	meta := `{
  "engine": "mlx",
  "variant": "metal_v3",
  "arch": "arm64",
  "effective_min_macos": "14.0",
  "protocol_version": 3,
  "trust_class": "local_user_built",
  "ollama_version": "v0.40.22",
  "licenses_complete": true
}`
	if err := os.WriteFile(filepath.Join(dir, "RUNTIME_META.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRuntimeMeta(dir)
	if err != nil {
		t.Fatalf("ReadRuntimeMeta: %v", err)
	}
	if got.Variant != "metal_v3" || got.EffectiveMinMacOS != "14.0" || !got.LicensesComplete {
		t.Fatalf("meta = %+v", got)
	}
}
