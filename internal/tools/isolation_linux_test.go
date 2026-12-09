//go:build linux

package tools

import (
	"context"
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
