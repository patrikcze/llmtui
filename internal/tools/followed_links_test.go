package tools

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLinkFollowingTraversalIsConfined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix traversal programs")
	}
	root, outside := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "src/in.txt", "NEEDLE inside\n")
	writeTestFile(t, outside, "out.txt", "NEEDLE outside\n")
	p := DefaultGuardrails()
	p.RequireApprovalForSecretReads = false
	following := []string{
		"find -L . -name in.txt", "find . -follow -name in.txt", "grep -R NEEDLE .", "grep -S -r NEEDLE .",
		"rg --follow NEEDLE", "rg -nL NEEDLE", "tree -l", "du -L .", "ls -LR",
	}
	requireVerdict(t, p, root, VerdictAsk, following...)

	// An approved traversal over in-workspace links works.
	symlinkOrSkip(t, "src", filepath.Join(root, "alias"))
	r := NewRunner(root, 64)
	if res := r.Execute(Call{Tool: ToolRunCommand, Body: "find -L . -name in.txt"}); res.Err != nil || !strings.Contains(res.Output, "alias/in.txt") {
		t.Fatalf("in-workspace traversal = %q, %v", res.Output, res.Err)
	}

	// Once a reachable link leaves the workspace, approval does not help.
	symlinkOrSkip(t, outside, filepath.Join(root, "src", "exit"))
	for _, cmd := range append(following, "find -L alias -name in.txt", "cat src/in.txt | grep -rS NEEDLE .", `"find" -L . -name in.txt`) {
		res := r.Execute(Call{Tool: ToolRunCommand, Body: cmd})
		if res.Err == nil || !strings.Contains(res.Err.Error(), "outside the workspace") || strings.Contains(res.Output, "out") {
			t.Errorf("%q = %q, %v, want a confinement refusal", cmd, res.Output, res.Err)
		}
	}
	// Without following links the same tree is still searchable.
	if res := r.Execute(Call{Tool: ToolRunCommand, Body: "find . -name in.txt"}); res.Err != nil || !strings.Contains(res.Output, "in.txt") {
		t.Fatalf("plain find = %q, %v", res.Output, res.Err)
	}
}
