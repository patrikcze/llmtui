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
	m.dispatchToolResults(tools.FormatResults([]tools.Result{{Call: tools.Call{Tool: tools.ToolListDir}, Output: "a.txt"}}), nil)
	if got := m.lastDebug.CacheStatus; got != "bypass" {
		t.Fatalf("cache status = %q, want bypass", got)
	}
}

// When an earlier round already fills the window, cutting the newest batch
// cannot keep the user's request in. The batch must then stay whole: older
// history is dropped as before.
func TestFencedBatchIsNotCutWhenTheTaskCannotFitAnyway(t *testing.T) {
	m := newTestModel(t)
	m.toolsOn, m.toolsNative = true, false
	m.toolRunner = tools.NewRunner(t.TempDir(), 64)
	window, _ := m.contextWindow()

	earlier := tools.Result{Call: tools.Call{Tool: tools.ToolRunCommand}, Output: strings.Repeat("x", window*4-1200)}
	m.session.AddUser("Compare the two outputs.")
	m.session.AddAssistant("```tool run_command\nfirst\n```")
	m.session.AddUser(tools.FormatResults([]tools.Result{earlier}))
	m.session.AddAssistant("```tool run_command\nsecond\n```")

	newest := tools.Result{Call: tools.Call{Tool: tools.ToolRunCommand}, Output: strings.Repeat("y", 3000)}
	if _, err := m.prepareRequest(tools.FormatResults([]tools.Result{newest}), nil, false); err != nil {
		t.Fatalf("setup: the uncut batch must fit once history is dropped: %v", err)
	}
	if got := m.boundToolResultsToBudget([]tools.Result{newest}); got[0].Output != newest.Output {
		t.Fatalf("the batch was cut from %d to %d bytes for nothing", len(newest.Output), len(got[0].Output))
	}
}

// The same oversized fenced batch inside an agent run, where the executor
// history is run-scoped and observations are retained in the directive.
func TestOversizedFencedBatchCompletesInAgentRun(t *testing.T) {
	m, prov := configureAgentTestModel(t,
		agentScriptStep{text: fencedThreeReads},
		agentScriptStep{text: "Summaries of a.txt, b.txt and c.txt."},
		agentScriptStep{text: `{"verdict":"pass","reason":"done","confidence":0.9}`},
	)
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		writeNumberedLines(t, filepath.Join(root, name+".txt"), 200)
	}
	m.toolsOn, m.toolsNative, m.toolsAutoApprove = true, false, true
	m.toolRunner = tools.NewRunner(root, 64)

	driveAgentCommands(t, m, m.startVerifiedRun("Summarize a.txt, b.txt and c.txt.", nil))

	if strings.Contains(m.errText, "context window") || strings.Contains(m.errText, "are available") {
		t.Fatalf("the run hit the context budget: %s", m.errText)
	}
	for _, req := range prov.requests {
		for _, msg := range req.Messages {
			if strings.HasPrefix(msg.Content, tools.ResultsPrefix) && strings.Contains(msg.Content, "truncated to fit the context window") {
				return
			}
		}
	}
	t.Fatalf("no request carried a cut fenced batch (%d requests, error %q)", len(prov.requests), m.errText)
}
