// Package isolation runs one shell command inside an operating-system
// enforced boundary. It is separate from approval and command
// classification: those decide whether a command may run, this decides what
// a running command can reach.
//
// There is one backend, bubblewrap on Linux. On every other platform, and
// whenever the backend cannot be shown to work, strict mode returns
// ErrUnavailable and nothing runs; there is no fallback to an unisolated
// launch. macOS has no supported sandbox API (sandbox-exec is deprecated) and
// Windows Job Objects do not confine files or network, so neither is offered.
//
// What strict mode does not do: it sets no CPU, memory, process-count or disk
// limits and installs no seccomp filter, and it isolates run_command only —
// not MCP servers, personal apps, the app's own git status, or native
// inference. The package imports no other llmtui package.
package isolation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Modes for tools.isolation.mode.
const (
	// ModeOff keeps the application guardrails only. It is not a sandbox.
	ModeOff = "off"
	// ModeStrict requires an enforcing backend and refuses otherwise.
	ModeStrict = "strict"
)

// DefaultBwrapPath is used when no path is configured. PATH is never
// searched, so a workspace or environment cannot substitute the backend.
const DefaultBwrapPath = "/usr/bin/bwrap"

// ErrUnavailable means strict mode could not enforce the boundary.
var ErrUnavailable = errors.New("strict isolation is unavailable")

// probeTimeout bounds the backend self-test run before each command.
const probeTimeout = 10 * time.Second

// Policy is the user's configured boundary. The zero value is ModeOff.
type Policy struct {
	Mode          string
	BwrapPath     string
	ReadOnlyPaths []string
	AllowNetwork  bool
}

// Strict reports whether commands must run isolated. Any mode other than
// empty or "off" is strict, so an unrecognised value cannot disable it.
func (p Policy) Strict() bool { return p.Mode != "" && p.Mode != ModeOff }

// Capabilities lists what a policy actually enforces on this host.
type Capabilities struct {
	Backend          string
	FilesystemScope  bool // only the workspace is writable; host files are not mounted
	NetworkBlocked   bool
	ProcessTree      bool // every descendant dies with the command
	CleanEnvironment bool
	ResourceLimits   bool // always false: only the caller's timeout and output cap apply
}

// Command returns the isolated form of `sh -c line` for workspace. env is the
// extra environment for this command; the host environment is not inherited.
// It probes the backend first, so an error means line did not run.
func Command(ctx context.Context, p Policy, workspace, line string, env []string) (*exec.Cmd, error) {
	argv, err := prepare(ctx, p, workspace)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], append(argv[1:], "/bin/sh", "-c", line)...)
	cmd.Env = append(baseEnv(), env...)
	return cmd, nil
}

// Probe reports what p enforces for workspace, running the backend once.
func Probe(ctx context.Context, p Policy, workspace string) (Capabilities, error) {
	if !p.Strict() {
		return Capabilities{}, nil
	}
	if _, err := prepare(ctx, p, workspace); err != nil {
		return Capabilities{}, err
	}
	return Capabilities{
		Backend:          "bubblewrap",
		FilesystemScope:  true,
		NetworkBlocked:   !p.AllowNetwork,
		ProcessTree:      true,
		CleanEnvironment: true,
	}, nil
}

// prepare validates the policy, builds the backend argument list and proves
// the backend can create that exact boundary by running `true` inside it.
func prepare(ctx context.Context, p Policy, workspace string) ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("%w: no enforcing backend for %s", ErrUnavailable, runtime.GOOS)
	}
	if p.Mode != ModeStrict {
		return nil, fmt.Errorf("%w: unknown isolation mode %q", ErrUnavailable, p.Mode)
	}
	argv, err := bwrapArgs(p, workspace)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	probe := exec.CommandContext(probeCtx, argv[0], append(argv[1:], "/bin/sh", "-c", "true")...)
	probe.Env = baseEnv()
	probe.WaitDelay = time.Second
	if out, err := probe.CombinedOutput(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		detail, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return nil, fmt.Errorf("%w: bubblewrap could not create the sandbox: %v %s", ErrUnavailable, err, detail)
	}
	return argv, nil
}

// baseEnv is the whole environment a command starts from.
func baseEnv() []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C.UTF-8",
	}
	if term := os.Getenv("TERM"); term != "" {
		env = append(env, "TERM="+term)
	}
	return env
}

// bwrapArgs builds the argument list, backend path first.
func bwrapArgs(p Policy, workspace string) ([]string, error) {
	root, err := mountable(workspace, "workspace")
	if err != nil {
		return nil, err
	}
	backend, err := trustedBackend(p.BwrapPath, root)
	if err != nil {
		return nil, err
	}
	argv := []string{
		backend,
		"--unshare-all", "--die-with-parent", "--new-session",
		"--ro-bind", "/usr", "/usr",
	}
	// Merged-usr distributions make these links into /usr; older ones keep
	// real directories.
	for _, dir := range []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32"} {
		info, err := os.Lstat(dir)
		switch {
		case err != nil:
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(dir)
			if err != nil {
				return nil, fmt.Errorf("read link %s: %w", dir, err)
			}
			argv = append(argv, "--symlink", target, dir)
		default:
			argv = append(argv, "--ro-bind", dir, dir)
		}
	}
	etc := []string{"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/alternatives"}
	if p.AllowNetwork {
		argv = append(argv, "--share-net")
		etc = append(etc, "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/ssl", "/etc/pki", "/etc/ca-certificates")
	}
	for _, path := range etc {
		argv = append(argv, "--ro-bind-try", path, path)
	}
	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	for _, path := range p.ReadOnlyPaths {
		resolved, err := mountable(path, "read-only path")
		if err != nil {
			return nil, err
		}
		argv = append(argv, "--ro-bind", resolved, path)
	}
	argv = append(argv, "--bind", root, root)
	// A command that can write .git can plant hooks or core.fsmonitor that
	// the user's next unisolated git command runs. A worktree's .git is a
	// file. Anything else, such as a link an earlier command created, is
	// refused: mounting it would mount its target.
	git := filepath.Join(root, ".git")
	switch info, err := os.Lstat(git); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("inspect .git: %w", err)
	case info.IsDir() || info.Mode().IsRegular():
		argv = append(argv, "--ro-bind", git, git)
	default:
		return nil, fmt.Errorf("%s is not a directory or a regular file; remove it", git)
	}
	return append(argv, "--chdir", root, "--"), nil
}

// mountable resolves path and refuses one that would expose the whole
// filesystem or the user's home directory.
func mountable(path, what string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s %q is not absolute", what, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", what, path, err)
	}
	if resolved == string(filepath.Separator) {
		return "", fmt.Errorf("%s %q is the filesystem root", what, path)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if real, err := filepath.EvalSymlinks(home); err == nil && within(resolved, real) {
			return "", fmt.Errorf("%s %q contains the home directory", what, path)
		}
	}
	return resolved, nil
}

// trustedBackend accepts only an absolute, regular executable outside the
// workspace that other users cannot rewrite.
func trustedBackend(path, root string) (string, error) {
	if path == "" {
		path = DefaultBwrapPath
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("bubblewrap path %q is not absolute", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("bubblewrap not found at %s: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("bubblewrap %s: %w", resolved, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("bubblewrap %s must be an executable file that only its owner can write", resolved)
	}
	if within(root, resolved) {
		return "", fmt.Errorf("bubblewrap %s is inside the workspace", resolved)
	}
	return resolved, nil
}

// within reports whether target is dir or below it.
func within(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
