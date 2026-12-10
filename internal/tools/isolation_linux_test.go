//go:build linux

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/isolation"
)

// run_command goes through the isolated launch end to end: workspace writes
// land, the host environment does not leak, and output is captured.
func TestStrictIsolationRunsCommand(t *testing.T) {
	t.Setenv("HARMLESS_LOOKING", "host-value")
	root := t.TempDir()
	r := NewRunner(root, 64)
	r.Isolation = isolation.Policy{Mode: isolation.ModeStrict}
	if _, err := isolation.Probe(context.Background(), r.Isolation, root); err != nil {
		if os.Getenv("LLMTUI_TEST_BWRAP") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}

	res := r.Execute(Call{Tool: ToolRunCommand, Body: "echo made > out.txt && env"})

	if res.Err != nil {
		t.Fatalf("%v: %s", res.Err, res.Output)
	}
	if strings.Contains(res.Output, "host-value") || !strings.Contains(res.Output, "HOME=/tmp") {
		t.Errorf("environment not clean:\n%s", res.Output)
	}
	if b, err := os.ReadFile(filepath.Join(root, "out.txt")); err != nil || string(b) != "made\n" {
		t.Fatalf("workspace write = %q, %v", b, err)
	}
}

// On a host where bubblewrap cannot start a sandbox, such as Ubuntu with
// unprivileged user namespaces restricted, strict mode must refuse the
// command and run nothing. LLMTUI_TEST_BWRAP=refused asserts that; CI sets it
// only on a host it has checked is restricted.
func TestStrictIsolationRefusesWhereTheSandboxCannotStart(t *testing.T) {
	if os.Getenv("LLMTUI_TEST_BWRAP") != "refused" {
		t.Skip("set LLMTUI_TEST_BWRAP=refused on a host where bubblewrap cannot create a sandbox")
	}
	root := t.TempDir()
	r := NewRunner(root, 64)
	r.Isolation = isolation.Policy{Mode: isolation.ModeStrict}
	if _, err := isolation.Probe(context.Background(), r.Isolation, root); !errors.Is(err, isolation.ErrUnavailable) {
		t.Fatalf("probe = %v, want %v", err, isolation.ErrUnavailable)
	}
	res := r.Execute(Call{Tool: ToolRunCommand, Body: "echo ran > out.txt"})
	if res.Err == nil || !errors.Is(res.Err, isolation.ErrUnavailable) {
		t.Fatalf("run_command err = %v, want a refusal (%s)", res.Err, res.Output)
	}
	if _, err := os.Stat(filepath.Join(root, "out.txt")); !os.IsNotExist(err) {
		t.Fatal("the command ran even though strict isolation was unavailable")
	}
}
