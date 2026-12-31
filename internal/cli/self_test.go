package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubLaunch(*Root, string, bool) error { return nil }

func executeSelf(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd("v1.0.0", "abc123", "2026-01-01T00:00:00Z", stubLaunch)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestSelfCommandsRegistered(t *testing.T) {
	cmd := newRootCmd("dev", "none", "unknown", stubLaunch)
	self, _, err := cmd.Find([]string{"self"})
	if err != nil || self.Name() != "self" {
		t.Fatalf("self command not registered: %v", err)
	}
	for _, sub := range []string{"check", "update", "install", "path"} {
		c, _, err := cmd.Find([]string{"self", sub})
		if err != nil || c.Name() != sub {
			t.Errorf("self %s not registered: %v", sub, err)
		}
	}
}

func TestSelfPathOfflineAndConfigIndependent(t *testing.T) {
	// A malformed config must not stop `self path`.
	badCfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(badCfg, []byte("this: : : not yaml\n\t- broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := executeSelf(t, "--config", badCfg, "self", "path")
	if err != nil {
		t.Fatalf("self path failed with broken config: %v\n%s", err, out)
	}
	for _, want := range []string{"Executable:", "Resolved:", "Version:", "Scope:"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "v1.0.0") {
		t.Errorf("version not shown:\n%s", out)
	}
}

func TestSelfInstallDryRun(t *testing.T) {
	dest := t.TempDir()
	out, err := executeSelf(t, "self", "install", "--dest", dest, "--dry-run", "--yes")
	if err != nil {
		t.Fatalf("dry-run failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "No files changed") {
		t.Errorf("missing dry-run notice:\n%s", out)
	}
	entries, _ := os.ReadDir(dest)
	if len(entries) != 0 {
		t.Errorf("dry-run created files: %v", entries)
	}
}

func TestSelfInstallToDest(t *testing.T) {
	dest := t.TempDir()
	out, err := executeSelf(t, "self", "install", "--dest", dest, "--yes")
	if err != nil {
		t.Fatalf("install --dest failed: %v\n%s", err, out)
	}
	bin := filepath.Join(dest, "bin", "llmtui")
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("binary not installed at %s: %v\n%s", bin, err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "lib", "llmtui", "install.json")); err != nil {
		t.Errorf("install manifest not written: %v", err)
	}
}

func TestSelfInstallRejectsConflictingScopes(t *testing.T) {
	_, err := executeSelf(t, "self", "install", "--system", "--user")
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("got %v, want mutual-exclusion error", err)
	}
}

func treeListing(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		data := []byte(nil)
		if entry.Type().IsRegular() {
			if data, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		fmt.Fprintf(&b, "%s %s %q\n", path, entry.Type(), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A dry run and a declined prompt both promise to change nothing, including
// files that look like leftovers of an earlier install.
func TestSelfInstallWithoutConfirmationChangesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		args  []string
		stdin string
		want  string
	}{
		"dry run":  {[]string{"--dry-run"}, "", "No files changed."},
		"declined": {nil, "n\n", "Aborted."},
	} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			for _, path := range []string{"bin/my-scripts.old/keep.sh", "bin/llmtui.llmtui-bak-1-2", "lib/llmtui/data.old", ".llmtui-stage-1/x"} {
				path = filepath.Join(dest, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := treeListing(t, dest)
			cmd := newRootCmd("v1.0.0", "abc123", "2026-01-01T00:00:00Z", stubLaunch)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetIn(strings.NewReader(tc.stdin))
			cmd.SetArgs(append([]string{"self", "install", "--dest", dest}, tc.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output = %q, want %q", out.String(), tc.want)
			}
			if after := treeListing(t, dest); after != before {
				t.Errorf("tree changed\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}
