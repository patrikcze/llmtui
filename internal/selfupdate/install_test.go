package selfupdate

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// stagePayload creates a staging directory with a valid fake binary and,
// optionally, a runtime tree, returning a Payload ready for Install.
func stagePayload(t *testing.T, withRuntime bool) *Payload {
	t.Helper()
	stage := t.TempDir()
	bin := filepath.Join(stage, binaryName(runtime.GOOS))
	if err := os.WriteFile(bin, fakeBinary(runtime.GOOS), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &Payload{Dir: stage, BinPath: bin}
	if withRuntime {
		rt := filepath.Join(stage, "lib", "llmtui", "runtime")
		if err := os.MkdirAll(rt, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rt, "libllama.so"), []byte("NEW-RUNTIME"), 0o755); err != nil {
			t.Fatal(err)
		}
		p.RuntimeDir = rt
	}
	return p
}

func TestInstallFresh(t *testing.T) {
	prefix := t.TempDir()
	target, _ := TargetForScope(ScopeSystem, prefix)
	p := stagePayload(t, true)

	if err := p.Install(target, InstallMeta{Version: "v1.0.24", By: "self update"}, true); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if fi, err := os.Stat(target.BinPath); err != nil {
		t.Fatalf("binary not installed: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("binary not executable: %v", fi.Mode())
	}
	if got, _ := os.ReadFile(filepath.Join(target.RuntimeDir, "libllama.so")); string(got) != "NEW-RUNTIME" {
		t.Errorf("runtime content = %q", got)
	}
	m, err := ReadManifest(target.ManifestPath)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.Version != "v1.0.24" || m.InstalledBy != "self update" {
		t.Errorf("manifest = %+v", m)
	}
}

func TestInstallUpgradeReplacesAndCleansBackups(t *testing.T) {
	prefix := t.TempDir()
	target, _ := TargetForScope(ScopeSystem, prefix)

	// Pre-existing installation.
	if err := os.MkdirAll(filepath.Dir(target.BinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target.BinPath, []byte("OLD-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target.RuntimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target.RuntimeDir, "libllama.so"), []byte("OLD-RUNTIME"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := stagePayload(t, true)
	if err := p.Install(target, InstallMeta{Version: "v2.0.0", By: "self update"}, true); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if got, _ := os.ReadFile(target.BinPath); string(got) == "OLD-BINARY" {
		t.Error("binary not replaced")
	}
	if got, _ := os.ReadFile(filepath.Join(target.RuntimeDir, "libllama.so")); string(got) != "NEW-RUNTIME" {
		t.Errorf("runtime not replaced: %q", got)
	}
	// No backup leftovers.
	for _, dir := range []string{filepath.Dir(target.BinPath), filepath.Dir(target.RuntimeDir)} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".llmtui-bak-") {
				t.Errorf("backup left behind: %s", e.Name())
			}
		}
	}
}

func TestInstallRefusesSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows CI")
	}
	prefix := t.TempDir()
	target, _ := TargetForScope(ScopeSystem, prefix)
	if err := os.MkdirAll(filepath.Dir(target.BinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/shadow", target.BinPath); err != nil {
		t.Fatal(err)
	}
	p := stagePayload(t, false)
	err := p.Install(target, InstallMeta{Version: "v1.0.0", By: "self install"}, false)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("got %v, want a symlink refusal", err)
	}
	// The symlink is still there, untouched.
	if fi, _ := os.Lstat(target.BinPath); fi == nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink target was modified")
	}
}

func TestTransactionRollback(t *testing.T) {
	root := t.TempDir()
	liveRuntime := filepath.Join(root, "runtime")
	if err := os.MkdirAll(liveRuntime, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveRuntime, "lib"), []byte("ORIGINAL-RUNTIME"), 0o644); err != nil {
		t.Fatal(err)
	}
	liveBin := filepath.Join(root, "llmtui")
	if err := os.WriteFile(liveBin, []byte("ORIGINAL-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}

	stagedRuntime := t.TempDir()
	if err := os.WriteFile(filepath.Join(stagedRuntime, "lib"), []byte("STAGED-RUNTIME"), 0o644); err != nil {
		t.Fatal(err)
	}

	tx := &transaction{}
	if err := tx.swapPath(stagedRuntime, liveRuntime, liveRuntime+".bak"); err != nil {
		t.Fatalf("runtime swap: %v", err)
	}
	// Second step fails: staged source does not exist.
	err := tx.swapPath(filepath.Join(root, "does-not-exist"), liveBin, liveBin+".bak")
	if err == nil {
		t.Fatal("expected swap failure")
	}
	tx.rollback()

	if got, _ := os.ReadFile(filepath.Join(liveRuntime, "lib")); string(got) != "ORIGINAL-RUNTIME" {
		t.Errorf("runtime not rolled back: %q", got)
	}
	if got, _ := os.ReadFile(liveBin); string(got) != "ORIGINAL-BINARY" {
		t.Errorf("binary changed despite rollback: %q", got)
	}
	for _, e := range mustReadDir(t, root) {
		if strings.HasSuffix(e, ".bak") {
			t.Errorf("backup left after rollback: %s", e)
		}
	}
}

func TestCleanStaleArtifactsRemovesOnlyOwnLeftovers(t *testing.T) {
	prefix := t.TempDir()
	target, _ := TargetForScope(ScopeSystem, prefix)
	binDir, libDir := filepath.Dir(target.BinPath), filepath.Dir(target.RuntimeDir)
	bin, lib := filepath.Base(target.BinPath), filepath.Base(target.RuntimeDir)
	now := time.Now()
	recent := fmt.Sprint(now.Add(-time.Minute).UnixNano())
	mkdir := func(path string, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "content"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	week := 7 * 24 * time.Hour
	stale := []string{
		mkdir(filepath.Join(binDir, bin+".llmtui-bak-1-2"), 0),
		mkdir(filepath.Join(binDir, bin+".llmtui-bak-1-2.old"), 0),
		mkdir(filepath.Join(libDir, lib+".llmtui-bak-1-2"), 0),
		mkdir(filepath.Join(prefix, ".llmtui-stage-123"), week),
	}
	kept := []string{
		mkdir(target.RuntimeDir, week),
		mkdir(filepath.Join(binDir, "my-scripts.old"), week),
		mkdir(filepath.Join(binDir, bin+".old"), week),
		mkdir(filepath.Join(binDir, "other.llmtui-bak-1-2"), week),
		mkdir(filepath.Join(binDir, bin+".llmtui-bak-notes"), week),
		mkdir(filepath.Join(libDir, "models.old"), week),
		mkdir(filepath.Join(binDir, bin+".llmtui-bak-1-"+recent), 0),
		mkdir(filepath.Join(prefix, ".llmtui-stage-456"), time.Minute),
		mkdir(filepath.Join(prefix, ".llmtui-stage-notes"), week),
	}
	link := filepath.Join(binDir, bin+".llmtui-bak-3-4")
	if err := os.Symlink(target.RuntimeDir, link); err == nil {
		kept = append(kept, link)
	}

	cleanStaleArtifacts(target, now)

	for _, path := range stale {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("own leftover not removed: %s", path)
		}
	}
	for _, path := range kept {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("unrelated or active path removed: %s", path)
		}
	}
}

func TestConfirmedInstallCleansOwnLeftovers(t *testing.T) {
	target, _ := TargetForScope(ScopeSystem, t.TempDir())
	if err := os.MkdirAll(filepath.Dir(target.BinPath), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := target.BinPath + ".llmtui-bak-1-2.old"
	unrelated := filepath.Join(filepath.Dir(target.BinPath), "notes.old")
	for _, path := range []string{stale, unrelated} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := stagePayload(t, false).Install(target, InstallMeta{Version: "v1.0.0"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("own leftover survived a confirmed install")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Error("an unrelated file was removed")
	}
}

func TestEnsureWritablePrefixPermissionHint(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission checks do not apply")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod-based read-only dir is not reliable on Windows")
	}
	prefix := t.TempDir()
	if err := os.Chmod(prefix, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(prefix, 0o700) })

	target, _ := TargetForScope(ScopeSystem, filepath.Join(prefix, "root"))
	target.Scope = ScopeSystem
	err := ensureWritablePrefix(target)
	if err == nil || !strings.Contains(err.Error(), "elevated shell") {
		t.Fatalf("got %v, want an elevation hint", err)
	}
}

func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
