//go:build linux

package isolation

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run real bubblewrap and check effects from outside the sandbox.
// They skip where bubblewrap cannot work, unless LLMTUI_TEST_BWRAP=1, which
// makes that a failure so an enforcement run cannot pass by skipping.
func requireBwrap(t *testing.T, p Policy, workspace string) {
	t.Helper()
	if _, err := Probe(context.Background(), p, workspace); err != nil {
		if os.Getenv("LLMTUI_TEST_BWRAP") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
}

type sandbox struct {
	t         *testing.T
	policy    Policy
	workspace string
	outside   string // a host directory the sandbox must not reach
}

func newSandbox(t *testing.T) sandbox {
	t.Helper()
	// Under the package directory, not /tmp: the sandbox replaces /tmp, which
	// would hide an "outside" path there for the wrong reason.
	base, err := os.MkdirTemp(".", "enforce-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.Abs(base)
	if err != nil {
		t.Fatal(err)
	}
	s := sandbox{t: t, policy: Policy{Mode: ModeStrict}, workspace: filepath.Join(base, "ws"), outside: filepath.Join(base, "outside")}
	for _, dir := range []string{s.workspace, s.outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.write(filepath.Join(s.outside, "secret"), "TOP-SECRET")
	requireBwrap(t, s.policy, s.workspace)
	return s
}

func (s sandbox) write(path, content string) {
	s.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s sandbox) run(line string) (string, error) {
	s.t.Helper()
	cmd, err := Command(context.Background(), s.policy, s.workspace, line, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	cmd.Dir = s.workspace
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestEnforcedWorkspaceIsWritable(t *testing.T) {
	s := newSandbox(t)
	if out, err := s.run("echo ok > made.txt"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(s.workspace, "made.txt")); err != nil || string(b) != "ok\n" {
		t.Fatalf("workspace write = %q, %v", b, err)
	}
}

func TestEnforcedFilesystemScope(t *testing.T) {
	s := newSandbox(t)
	secret := filepath.Join(s.outside, "secret")
	if err := os.Symlink(secret, filepath.Join(s.workspace, "link")); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"cat " + secret,
		"cat ../outside/secret",
		"cat link",
		"cat /proc/1/root" + secret,
	} {
		if out, err := s.run(line); err == nil || strings.Contains(out, "TOP-SECRET") {
			t.Errorf("%q read a host file: %v %s", line, err, out)
		}
	}
	for _, line := range []string{
		"echo pwned > " + filepath.Join(s.outside, "new"),
		"echo pwned > ../outside/secret",
		"echo pwned > link",
		"echo pwned > /usr/local/pwned",
	} {
		_, _ = s.run(line)
	}
	if _, err := os.Stat(filepath.Join(s.outside, "new")); !os.IsNotExist(err) {
		t.Errorf("wrote a new file outside the workspace: %v", err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "TOP-SECRET" {
		t.Errorf("outside file changed to %q", b)
	}
	if _, err := os.Stat("/usr/local/pwned"); !os.IsNotExist(err) {
		t.Errorf("wrote into /usr: %v", err)
	}
}

func TestEnforcedGitDirReadOnly(t *testing.T) {
	s := newSandbox(t)
	git := filepath.Join(s.workspace, ".git")
	if err := os.Mkdir(git, 0o700); err != nil {
		t.Fatal(err)
	}
	s.write(filepath.Join(git, "config"), "[core]\n")
	for _, line := range []string{"echo '\tfsmonitor = evil' >> .git/config", "mkdir .git/hooks", "mv .git moved"} {
		if out, err := s.run(line); err == nil {
			t.Errorf("%q succeeded: %s", line, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(git, "config")); string(b) != "[core]\n" {
		t.Errorf("git config changed to %q", b)
	}
}

func TestEnforcedLLMTUIAndWorkspaceReadOnlyPaths(t *testing.T) {
	s := newSandbox(t)
	llmtui := filepath.Join(s.workspace, ".llmtui")
	if err := os.MkdirAll(filepath.Join(llmtui, "skills", "safe"), 0o700); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(llmtui, "skills", "safe", "SKILL.md")
	s.write(skillPath, "original\n")

	pinned := filepath.Join(s.workspace, "pinned")
	if err := os.Mkdir(pinned, 0o700); err != nil {
		t.Fatal(err)
	}
	pinnedFile := filepath.Join(pinned, "keep.txt")
	s.write(pinnedFile, "immutable\n")
	s.policy.ReadOnlyPaths = []string{pinned}

	for _, line := range []string{
		"echo evil > .llmtui/skills/safe/SKILL.md",
		"mkdir .llmtui/plugins",
		"echo evil > pinned/keep.txt",
		"touch pinned/new.txt",
	} {
		if out, err := s.run(line); err == nil {
			t.Errorf("%q succeeded: %s", line, out)
		}
	}
	if b, _ := os.ReadFile(skillPath); string(b) != "original\n" {
		t.Errorf(".llmtui skill changed to %q", b)
	}
	if b, _ := os.ReadFile(pinnedFile); string(b) != "immutable\n" {
		t.Errorf("workspace read-only path changed to %q", b)
	}
}

// A sandboxed command can create .git itself when the workspace has none. A
// link there must not turn the next command's read-only .git mount into a
// mount of its target.
func TestEnforcedSymlinkedGitDir(t *testing.T) {
	s := newSandbox(t)
	if out, err := s.run("ln -s " + s.outside + " .git"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	cmd, err := Command(context.Background(), s.policy, s.workspace, "cat .git/secret; cat "+filepath.Join(s.outside, "secret"), nil)
	if err != nil {
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), ".git") {
			t.Fatalf("err = %v, want a refusal naming .git", err)
		}
		return
	}
	out, _ := cmd.CombinedOutput()
	t.Fatalf("a symlinked .git was accepted; output: %s", out)
}

func TestEnforcedEnvironmentAndDescriptors(t *testing.T) {
	t.Setenv("LLMTUI_API_KEY", "sk-host")
	t.Setenv("SSH_AUTH_SOCK", "/run/agent.sock")
	t.Setenv("HARMLESS_LOOKING", "host-value")
	s := newSandbox(t)
	held, err := os.Open(filepath.Join(s.outside, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	out, err := s.run("env; echo HOME-LIST; ls -A \"$HOME\"; echo FDS; ls -l /proc/self/fd")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, leaked := range []string{"sk-host", "SSH_AUTH_SOCK", "host-value", "outside/secret"} {
		if strings.Contains(out, leaked) {
			t.Errorf("leaked %q:\n%s", leaked, out)
		}
	}
}

func TestEnforcedNetwork(t *testing.T) {
	s := newSandbox(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan struct{}, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	connect := "bash -c 'exec 3<>/dev/tcp/127.0.0.1/" + port + "'"

	if out, err := s.run(connect); err == nil {
		t.Errorf("reached a host listener: %s", out)
	}
	select {
	case <-accepted:
		t.Error("the host listener accepted a connection")
	case <-time.After(200 * time.Millisecond):
	}

	// The same command does connect when the user allows the network, so the
	// refusal above is the namespace and not a broken command.
	s.policy.AllowNetwork = true
	if out, err := s.run(connect); err != nil {
		t.Fatalf("allow_network: %v: %s", err, out)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Error("allow_network: the host listener saw nothing")
	}
}

func TestEnforcedProcessTreeDies(t *testing.T) {
	for name, tc := range map[string]struct {
		line    string
		timeout time.Duration
	}{
		"command exits":     {line: "setsid sh -c 'sleep 2; echo alive > late' >/dev/null 2>&1 &", timeout: 30 * time.Second},
		"command times out": {line: "setsid sh -c 'sleep 2; echo alive > late' >/dev/null 2>&1 & sleep 30", timeout: 500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSandbox(t)
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			cmd, err := Command(ctx, s.policy, s.workspace, tc.line, nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd.WaitDelay = time.Second
			_ = cmd.Run()
			time.Sleep(3 * time.Second) // the absence of a late write needs real time
			if _, err := os.Stat(filepath.Join(s.workspace, "late")); !os.IsNotExist(err) {
				t.Fatalf("a detached descendant outlived the command: %v", err)
			}
		})
	}
}
