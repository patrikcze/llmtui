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
	"os/user"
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
	var internalRO []string
	for _, path := range p.ReadOnlyPaths {
		clean := filepath.Clean(path)
		resolved, err := mountable(path, "read-only path")
		if err != nil {
			return nil, err
		}
		if err := rejectWorkspaceSymlinkComponent(root, clean); err != nil {
			return nil, err
		}
		if within(root, resolved) {
			info, statErr := os.Lstat(resolved)
			if statErr != nil {
				return nil, fmt.Errorf("read-only path %q: %w", path, statErr)
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return nil, fmt.Errorf("read-only path %q must be a directory or regular file", path)
			}
			internalRO = append(internalRO, resolved)
			continue
		}
		argv = append(argv, "--ro-bind", resolved, clean)
	}
	argv = append(argv, "--bind", root, root)
	for _, resolved := range internalRO {
		argv = append(argv, "--ro-bind", resolved, resolved)
	}
	// Commands that can write .git, .llmtui, .ssh, or .gnupg inside the
	// workspace could plant git hooks/fsmonitor, inject workspace skills or
	// plugins for later sessions, or tamper with key material. Existing
	// directories or regular files (such as a git worktree .git file) are
	// remounted read-only after the workspace bind; symlinks or special files
	// are refused so mounting them cannot mount an unintended target.
	for _, protected := range []string{".git", ".llmtui", ".ssh", ".gnupg"} {
		entry := filepath.Join(root, protected)
		switch info, err := os.Lstat(entry); {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, fmt.Errorf("inspect %s: %w", protected, err)
		case info.IsDir() || info.Mode().IsRegular():
			argv = append(argv, "--ro-bind", entry, entry)
		default:
			return nil, fmt.Errorf("%s is not a directory or a regular file; remove it", entry)
		}
	}
	return append(argv, "--chdir", root, "--"), nil
}

// homeDirs returns every home-directory path discovered for the current user
// (from both the environment and the account database). It is a variable so
// tests can verify fail-closed behavior when neither source is available.
var homeDirs = defaultHomeDirs

func defaultHomeDirs() ([]string, error) {
	var homes []string
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		homes = append(homes, filepath.Clean(h))
	}
	if u, err := user.Current(); err == nil && filepath.IsAbs(u.HomeDir) {
		clean := filepath.Clean(u.HomeDir)
		if len(homes) == 0 || homes[0] != clean {
			homes = append(homes, clean)
		}
	}
	if len(homes) == 0 {
		return nil, errors.New("cannot determine user home directory")
	}
	return homes, nil
}

// rejectWorkspaceSymlinkComponent refuses a path that enters root and then
// crosses a symbolic link (or non-regular/non-directory entry) inside root.
func rejectWorkspaceSymlinkComponent(root, clean string) error {
	var suffix string
	for cur := clean; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved == root {
			rel, relErr := filepath.Rel(cur, clean)
			if relErr != nil {
				return relErr
			}
			suffix = rel
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
	if suffix == "" || suffix == "." {
		return nil
	}
	check := root
	for _, part := range strings.Split(filepath.ToSlash(suffix), "/") {
		if part == "" || part == "." {
			continue
		}
		check = filepath.Join(check, part)
		info, err := os.Lstat(check)
		if err != nil {
			return fmt.Errorf("read-only path %q: %w", clean, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("read-only path %q traverses a symbolic link inside the workspace", clean)
		}
	}
	return nil
}

// mountable resolves path and refuses one that would expose the whole
// filesystem, the user's home directory, or a key-material directory.
func mountable(path, what string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s %q is not absolute", what, path)
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if strings.EqualFold(part, ".ssh") || strings.EqualFold(part, ".gnupg") {
			return "", fmt.Errorf("%s %q exposes key-material directory %s", what, path, part)
		}
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", what, path, err)
	}
	if resolved == string(filepath.Separator) {
		return "", fmt.Errorf("%s %q is the filesystem root", what, path)
	}
	for _, part := range strings.Split(filepath.ToSlash(resolved), "/") {
		if strings.EqualFold(part, ".ssh") || strings.EqualFold(part, ".gnupg") {
			return "", fmt.Errorf("%s %q resolves into key-material directory %s", what, path, part)
		}
	}
	homes, err := homeDirs()
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", what, path, err)
	}
	for _, home := range homes {
		if within(resolved, home) {
			return "", fmt.Errorf("%s %q contains the home directory", what, path)
		}
		real, evalErr := filepath.EvalSymlinks(home)
		switch {
		case evalErr == nil:
			if within(resolved, real) {
				return "", fmt.Errorf("%s %q contains the home directory", what, path)
			}
		case errors.Is(evalErr, os.ErrNotExist):
		default:
			return "", fmt.Errorf("resolve home directory %q: %w", home, evalErr)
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
