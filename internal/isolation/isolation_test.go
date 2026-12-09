package isolation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestStrict(t *testing.T) {
	for mode, want := range map[string]bool{"": false, ModeOff: false, ModeStrict: true, "stict": true} {
		if got := (Policy{Mode: mode}).Strict(); got != want {
			t.Errorf("Strict(%q) = %v, want %v", mode, got, want)
		}
	}
}

func TestProbeOffEnforcesNothing(t *testing.T) {
	caps, err := Probe(context.Background(), Policy{}, t.TempDir())
	if err != nil || caps != (Capabilities{}) {
		t.Fatalf("Probe(off) = %+v, %v; want no capabilities", caps, err)
	}
}

func TestStrictUnavailableOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux has a backend")
	}
	cmd, err := Command(context.Background(), Policy{Mode: ModeStrict}, t.TempDir(), "true", nil)
	if cmd != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Command = %v, %v; want ErrUnavailable and no command", cmd, err)
	}
}

func fakeBackend(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBwrapArgsRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	ws := t.TempDir()
	backend := fakeBackend(t, 0o700)
	inside := filepath.Join(ws, "bwrap")
	if err := os.WriteFile(inside, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, workspace string
		policy          Policy
	}{
		{"root workspace", "/", Policy{BwrapPath: backend}},
		{"home workspace", home, Policy{BwrapPath: backend}},
		{"parent of home", filepath.Dir(home), Policy{BwrapPath: backend}},
		{"relative workspace", ".", Policy{BwrapPath: backend}},
		{"home as read-only path", ws, Policy{BwrapPath: backend, ReadOnlyPaths: []string{home}}},
		{"root as read-only path", ws, Policy{BwrapPath: backend, ReadOnlyPaths: []string{"/"}}},
		{"missing read-only path", ws, Policy{BwrapPath: backend, ReadOnlyPaths: []string{"/no/such/dir"}}},
		{"relative backend", ws, Policy{BwrapPath: "bwrap"}},
		{"missing backend", ws, Policy{BwrapPath: "/no/such/bwrap"}},
		{"world-writable backend", ws, Policy{BwrapPath: fakeBackend(t, 0o777)}},
		{"backend inside workspace", ws, Policy{BwrapPath: inside}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if argv, err := bwrapArgs(tc.policy, tc.workspace); err == nil {
				t.Fatalf("accepted: %v", argv)
			}
		})
	}
}

func TestBwrapArgsRefusesSymlinkedProtectedDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	for name, target := range map[string]string{"to a directory": t.TempDir(), "dangling": "/no/such/target"} {
		for _, entry := range []string{".git", ".llmtui", ".ssh", ".gnupg"} {
			t.Run(entry+" "+name, func(t *testing.T) {
				ws := t.TempDir()
				if err := os.Symlink(target, filepath.Join(ws, entry)); err != nil {
					t.Fatal(err)
				}
				if argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700)}, ws); err == nil {
					t.Fatalf("accepted: %v", argv)
				}
			})
		}
	}
}

func TestBwrapArgsBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ws, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700)}, ws)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(argv, " ")
	git := filepath.Join(ws, ".git")
	for _, want := range []string{"--unshare-all", "--die-with-parent", "--new-session", "--tmpfs /tmp",
		"--bind " + ws + " " + ws, "--ro-bind " + git + " " + git} {
		if !strings.Contains(line, want) {
			t.Errorf("arguments missing %q: %s", want, line)
		}
	}
	if slices.Contains(argv, "--share-net") {
		t.Error("network shared without allow_network")
	}
	if i := slices.Index(argv, "--bind"); i < 0 || i < slices.Index(argv, "--tmpfs") {
		t.Error("the workspace must be mounted after the private /tmp, or a workspace under /tmp is hidden")
	}
}

func TestBwrapArgsReadOnlyPathInsideWorkspaceOverridesWorkspaceBind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roInside := filepath.Join(ws, "pinned")
	if err := os.Mkdir(roInside, 0o700); err != nil {
		t.Fatal(err)
	}
	roOutside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	argv, err := bwrapArgs(Policy{
		BwrapPath:     fakeBackend(t, 0o700),
		ReadOnlyPaths: []string{roInside, roOutside},
	}, ws)
	if err != nil {
		t.Fatal(err)
	}
	wsBindIdx := mountIndex(argv, "--bind", ws, ws)
	roInsideIdx := mountIndex(argv, "--ro-bind", roInside, roInside)
	roOutsideIdx := mountIndex(argv, "--ro-bind", roOutside, roOutside)
	if wsBindIdx < 0 || roInsideIdx < 0 || roOutsideIdx < 0 {
		t.Fatalf("missing expected mounts in argv: %v", argv)
	}
	if roInsideIdx < wsBindIdx {
		t.Fatalf("workspace-internal --ro-bind at %d precedes --bind workspace at %d (workspace mount overrides read-only protection): %v",
			roInsideIdx, wsBindIdx, argv)
	}
	if roOutsideIdx > wsBindIdx {
		t.Fatalf("external --ro-bind at %d should precede --bind workspace at %d: %v",
			roOutsideIdx, wsBindIdx, argv)
	}
}

func TestBwrapArgsRefusesSymlinkedReadOnlyPathInsideWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ws, "planted-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if argv, err := bwrapArgs(Policy{
		BwrapPath:     fakeBackend(t, 0o700),
		ReadOnlyPaths: []string{link},
	}, ws); err == nil {
		t.Fatalf("accepted symlinked read-only path inside workspace: %v", argv)
	}
}

func TestBwrapArgsHomeProtectionWithEmptyHOME(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	backend := fakeBackend(t, 0o700)
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	if argv, err := bwrapArgs(Policy{BwrapPath: backend}, home); err == nil {
		t.Fatalf("accepted real home directory as workspace when HOME is empty: %v", argv)
	}
	if argv, err := bwrapArgs(Policy{BwrapPath: backend, ReadOnlyPaths: []string{home}}, ws); err == nil {
		t.Fatalf("accepted real home directory as read-only path when HOME is empty: %v", argv)
	}

	// When neither HOME nor user.Current can resolve a home directory, mountable fails closed.
	prev := homeDirs
	homeDirs = func() ([]string, error) { return nil, errors.New("passwd unavailable") }
	t.Cleanup(func() { homeDirs = prev })
	if argv, err := bwrapArgs(Policy{BwrapPath: backend}, ws); err == nil {
		t.Fatalf("accepted workspace when home directory could not be resolved: %v", argv)
	}
}

func TestBwrapArgsProtectsLLMTUIAndKeyDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".git", ".llmtui", ".ssh", ".gnupg"} {
		if err := os.Mkdir(filepath.Join(ws, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700)}, ws)
	if err != nil {
		t.Fatal(err)
	}
	wsBindIdx := mountIndex(argv, "--bind", ws, ws)
	for _, dir := range []string{".git", ".llmtui", ".ssh", ".gnupg"} {
		full := filepath.Join(ws, dir)
		idx := mountIndex(argv, "--ro-bind", full, full)
		if idx < 0 || idx < wsBindIdx {
			t.Errorf("protected workspace path %s not mounted read-only after workspace bind (idx=%d, wsIdx=%d): %v",
				dir, idx, wsBindIdx, argv)
		}
	}

	// Symlinked .llmtui must be refused just like symlinked .git.
	wsLink := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(wsLink, ".llmtui")); err != nil {
		t.Fatal(err)
	}
	if argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700)}, wsLink); err == nil {
		t.Fatalf("accepted symlinked .llmtui: %v", argv)
	}

	// Mounting a .ssh or .gnupg directory directly as workspace or read-only path is refused.
	sshDir := filepath.Join(t.TempDir(), ".ssh")
	if err := os.Mkdir(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700), ReadOnlyPaths: []string{sshDir}}, ws); err == nil {
		t.Fatalf("accepted .ssh as read-only path: %v", argv)
	}
}

func mountIndex(argv []string, flag, src, dst string) int {
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == src && argv[i+2] == dst {
			return i
		}
	}
	return -1
}
