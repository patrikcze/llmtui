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

func TestBwrapArgsRefusesSymlinkedGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix paths and permission bits")
	}
	for name, target := range map[string]string{"to a directory": t.TempDir(), "dangling": "/no/such/target"} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			if err := os.Symlink(target, filepath.Join(ws, ".git")); err != nil {
				t.Fatal(err)
			}
			if argv, err := bwrapArgs(Policy{BwrapPath: fakeBackend(t, 0o700)}, ws); err == nil {
				t.Fatalf("accepted: %v", argv)
			}
		})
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
