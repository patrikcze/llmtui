package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/cache"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tools"
)

const fencedThreeReads = "```tool read_file a.txt\n```\n```tool read_file b.txt\n```\n```tool read_file c.txt\n```"

// TestOversizedFencedBatchCompletesInSmallWindow is the fenced-protocol twin
// of TestOversizedReadBatchCompletesInSmallWindow: the same batch used to
// fail with "request overhead is too large" because fenced results were
// never bounded.
func TestOversizedFencedBatchCompletesInSmallWindow(t *testing.T) {
	m, prov := configureAgentTestModel(t,
		agentScriptStep{text: fencedThreeReads},
		agentScriptStep{text: "Summaries of a.txt, b.txt and c.txt."},
	)
	m.agentOn = false
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		writeNumberedLines(t, filepath.Join(root, name+".txt"), 200)
	}
	m.toolsOn, m.toolsNative, m.toolsAutoApprove = true, false, true
	m.toolRunner = tools.NewRunner(root, 64)

	const task = "Summarize a.txt, b.txt and c.txt."
	driveAgentCommands(t, m, m.dispatch(task, nil))

	if m.errText != "" {
		t.Fatalf("turn failed: %s", m.errText)
	}
	if len(prov.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(prov.requests))
	}
	var results, anchored bool
	for _, msg := range prov.requests[1].Messages {
		if msg.Role != provider.RoleUser {
			continue
		}
		if msg.Content == task {
			anchored = true
		}
		if strings.HasPrefix(msg.Content, tools.ResultsPrefix) {
			results = strings.Contains(msg.Content, "truncated to fit the context window")
		}
	}
	if !results {
		t.Fatal("the continuation carries no cut results")
	}
	if !anchored {
		t.Fatal("the original task was dropped from the continuation")
	}
}

// A fenced tool-result round never reads the response cache, like a native
// continuation: a cached reply could replay its tool blocks.
func TestFencedResultRoundBypassesCache(t *testing.T) {
	m := newTestModel(t)
	m.toolsOn, m.toolsNative = true, false
	m.responseCache = cache.New(t.TempDir(), time.Hour, 16, true)
	m.dispatch(tools.FormatResults([]tools.Result{{Call: tools.Call{Tool: tools.ToolListDir}, Output: "a.txt"}}), nil)
	if got := m.lastDebug.CacheStatus; got != "bypass" {
		t.Fatalf("cache status = %q, want bypass", got)
	}
}
