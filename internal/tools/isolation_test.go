package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/isolation"
)

// A strict policy that cannot be enforced refuses the command before anything
// runs; it never falls back to an unisolated launch.
func TestStrictIsolationUnavailableRunsNothing(t *testing.T) {
	root := t.TempDir()
	r := NewRunner(root, 64)
	r.Isolation = isolation.Policy{Mode: isolation.ModeStrict, BwrapPath: "/no/such/bwrap"}

	res := r.Execute(Call{Tool: ToolRunCommand, Body: "touch ran.txt"})

	if res.Err == nil || !strings.Contains(res.Err.Error(), "strict isolation is unavailable") {
		t.Fatalf("err = %v, want strict isolation unavailable", res.Err)
	}
	if res.Meta.Effect != EffectNone {
		t.Errorf("effect = %v, want none", res.Meta.Effect)
	}
	if _, err := os.Stat(filepath.Join(root, "ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("the command ran: %v", err)
	}
}
