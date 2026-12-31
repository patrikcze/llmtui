package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVerificationSaysWhatWasChecked(t *testing.T) {
	names := []string{"libllama.so", "libggml.so"}
	files := map[string]string{}
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		write(name, name)
		hash, err := computeFileSHA256(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = hash
	}
	quick := func(files map[string]string) *VerificationResult {
		t.Helper()
		result, err := VerifyQuickForPlatform(dir, files, "b1", "linux")
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	full := func() *VerificationResult {
		t.Helper()
		result, err := VerifyFull(dir, files)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	baseline, err := VerifyBaseline(dir, files, "b1", false)
	if err != nil || !baseline.Valid || baseline.Level != LevelPresent {
		t.Errorf("baseline %+v, err %v", baseline, err)
	}
	if got := quick(files); !got.Valid || got.Level != LevelPrimary {
		t.Errorf("quick %+v", got)
	}
	if got := full(); !got.Valid || got.Level != LevelFull {
		t.Errorf("full %+v", got)
	}
	if got := quick(map[string]string{"libggml.so": files["libggml.so"]}); got.Valid {
		t.Error("passed without an expected hash of the primary library")
	}
	write("libggml.so", "changed")
	if got := quick(files); got.Level == LevelFull {
		t.Error("the quick check claims to have checked every file")
	}
	if got := full(); got.Valid {
		t.Error("a changed secondary library passed the full check")
	}
	if err := os.Remove(filepath.Join(dir, "libggml.so")); err != nil {
		t.Fatal(err)
	}
	if quick(files).Valid || full().Valid {
		t.Error("a missing library passed")
	}
}

func TestResolutionCanBeCheckedInFull(t *testing.T) {
	root := t.TempDir()
	pin, platform := testPin(), testPlatform(t)
	platform.DataDir = func() (string, error) { return root, nil }
	dir := filepath.Join(root, "llmtui", "runtime", pin.LlamaTag)
	writeManaged(t, dir, pin)
	resolution, err := Resolve(ResolveConfig{Pin: pin, Platform: platform})
	if err != nil || resolution.Level != LevelPrimary {
		t.Fatalf("resolution %+v, err %v", resolution, err)
	}
	if err := resolution.VerifyAll(); err != nil || resolution.Level != LevelFull {
		t.Fatalf("level %v, err %v", resolution.Level, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "LICENSE"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := resolution.VerifyAll(); err == nil || resolution.Level == LevelFull {
		t.Fatalf("level %v, err %v", resolution.Level, err)
	}
	if err := (&Resolution{Tier: 1}).VerifyAll(); err == nil {
		t.Error("an explicit path passed as verified")
	}
}
