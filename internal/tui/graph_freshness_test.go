package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

func readNotesStep() agentScriptStep {
	return agentScriptStep{toolCalls: []provider.ToolCall{{ID: "r", Name: tools.ToolReadFile, Arguments: `{"path":"notes.txt"}`}}}
}

func withAttempts(node string, n int) string {
	return strings.TrimSuffix(node, "}") + `,"max_attempts":` + string(rune('0'+n)) + `}`
}

// changeNotes returns a step that, while a later node runs, changes the file
// an earlier node read, as an editor or another process would.
func changeNotes(m **Model, content string) func() {
	return func() {
		if err := os.WriteFile(filepath.Join((*m).toolRunner.Root(), "notes.txt"), []byte(content), 0o600); err != nil {
			panic(err)
		}
	}
}

func lastNodeBrief(prov *scriptedAgentProvider, id string) string {
	brief := ""
	for _, req := range prov.requests {
		if text := lastUserContent(req); strings.HasPrefix(text, "[task graph node "+id+" ") {
			brief = text
		}
	}
	return brief
}

func TestGraphRerunsAReadNodeWhoseFileChanged(t *testing.T) {
	var m *Model
	b := answerStep("ANSWER-B")
	b.before = changeNotes(&m, "changed\n")
	m, prov := configureGraphTestModel(t,
		graphPlanStep(withAttempts(graphNodeJSON("a", "read", []string{tools.ToolReadFile}), 2),
			graphNodeJSON("b", "read", nil), graphNodeJSON("z", "read", nil, "a")),
		readNotesStep(), answerStep("OLD-A"), passStep(),
		b, passStep(),
		readNotesStep(), answerStep("NEW-A"), passStep(),
		answerStep("SUMMARY"), passStep())
	planAndApprove(t, m, "summarise notes")
	if st := m.graph.run.Status("a"); st.State != taskgraph.StateSucceeded || st.Attempts != 2 {
		t.Fatalf("a = %s after %d attempt(s), want a second, fresh run (%s)", st.State, st.Attempts, st.Reason)
	}
	brief := lastNodeBrief(prov, "z")
	if !strings.Contains(brief, "NEW-A") || strings.Contains(brief, "OLD-A") {
		t.Fatalf("z did not get the fresh result:\n%s", brief)
	}
	if got := nodeStates(m)["z"]; got != taskgraph.StateSucceeded {
		t.Fatalf("z = %s", got)
	}
}

func TestGraphBlocksConsumersOfAStaleResultWithNoAttemptsLeft(t *testing.T) {
	var m *Model
	b := answerStep("ANSWER-B")
	b.before = changeNotes(&m, "changed\n")
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
			graphNodeJSON("b", "read", nil), graphNodeJSON("z", "read", nil, "a")),
		readNotesStep(), answerStep("OLD-A"), passStep(), b, passStep())
	planAndApprove(t, m, "summarise notes")
	got := nodeStates(m)
	if got["a"] == taskgraph.StateSucceeded || got["z"] != taskgraph.StateBlocked {
		t.Fatalf("states = %v (a: %s)", got, m.graph.run.Status("a").Reason)
	}
	if !strings.Contains(m.graph.run.Status("a").Reason, "notes.txt") {
		t.Errorf("reason does not name the file: %q", m.graph.run.Status("a").Reason)
	}
	if lastNodeBrief(prov, "z") != "" {
		t.Fatal("z ran on a stale result")
	}
}

func TestGraphIgnoresChangesNoUnfinishedNodeDependsOn(t *testing.T) {
	var m *Model
	zPass := passStep()
	zPass.before = changeNotes(&m, "changed\n")
	m, _ = configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
			graphNodeJSON("z", "read", nil, "a"), graphNodeJSON("zz", "read", nil)),
		readNotesStep(), answerStep("A"), passStep(),
		answerStep("Z"), zPass,
		answerStep("ZZ"), passStep())
	planAndApprove(t, m, "x")
	for id, state := range nodeStates(m) {
		if state != taskgraph.StateSucceeded {
			t.Fatalf("%s = %s (%s)", id, state, m.graph.run.Status(id).Reason)
		}
	}
}

func TestGraphNeverReplaysAWriteWhoseFileChanged(t *testing.T) {
	var m *Model
	b := answerStep("ANSWER-X")
	b.before = func() {
		_ = os.WriteFile(filepath.Join(m.toolRunner.Root(), "out.txt"), []byte("edited by someone\n"), 0o600)
	}
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile}),
			graphNodeJSON("x", "read", nil), graphNodeJSON("z", "read", nil, "w")),
		writeStep("out.txt"), answerStep("WROTE"), passStep(),
		b, passStep())
	m.toolsAutoApprove = true
	planAndApprove(t, m, "write then report")
	got := nodeStates(m)
	if got["w"] != taskgraph.StateBlocked || got["z"] != taskgraph.StateBlocked {
		t.Fatalf("states = %v", got)
	}
	if st := m.graph.run.Status("w"); st.Attempts != 1 || !strings.Contains(st.Reason, "reconciliation") {
		t.Fatalf("w = %+v, want one attempt and a reconciliation reason", st)
	}
	_ = prov
}

func TestGraphTreatsAMissingOrRedirectedFileAsStale(t *testing.T) {
	for name, change := range map[string]func(root string){
		"removed": func(root string) { _ = os.Remove(filepath.Join(root, "notes.txt")) },
		// Same bytes, but the path now leads outside the workspace: the check
		// must not follow it, so the result counts as stale.
		"symlink outside": func(root string) {
			outside := filepath.Join(filepath.Dir(root), "outside-notes.txt")
			_ = os.WriteFile(outside, []byte("hello\n"), 0o600)
			_ = os.Remove(filepath.Join(root, "notes.txt"))
			_ = os.Symlink(outside, filepath.Join(root, "notes.txt"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var m *Model
			b := answerStep("ANSWER-B")
			b.before = func() { change(m.toolRunner.Root()) }
			m, _ = configureGraphTestModel(t,
				graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
					graphNodeJSON("b", "read", nil), graphNodeJSON("z", "read", nil, "a")),
				readNotesStep(), answerStep("A"), passStep(), b, passStep())
			planAndApprove(t, m, "x")
			if got := nodeStates(m); got["z"] != taskgraph.StateBlocked {
				t.Fatalf("states = %v", got)
			}
		})
	}
}

// If the workspace itself is gone, every result that rests on it is stale,
// and the check must not crash the program.
func TestGraphTreatsAMissingWorkspaceAsStale(t *testing.T) {
	var m *Model
	mid := answerStep("MOVED")
	mid.before = func() {
		root := m.toolRunner.Root()
		if err := os.Rename(root, root+"-moved"); err != nil {
			panic(err)
		}
	}
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
			graphNodeJSON("c", "read", []string{tools.ToolReadFile}),
			graphNodeJSON("m", "read", nil),
			strings.Replace(graphNodeJSON("z", "read", nil, "a", "c"), `"inputs":["a/out"]`, `"inputs":["a/out","c/out"]`, 1)),
		readNotesStep(), answerStep("A"), passStep(),
		readNotesStep(), answerStep("C"), passStep(),
		mid, passStep())
	planAndApprove(t, m, "x")
	got := nodeStates(m)
	if got["a"] == taskgraph.StateSucceeded || got["c"] == taskgraph.StateSucceeded || got["z"] != taskgraph.StateBlocked {
		t.Fatalf("states = %v", got)
	}
	if lastNodeBrief(prov, "z") != "" {
		t.Fatal("z ran")
	}
}

// A change the graph made itself, by a node that depends on the reader, is
// expected: it must not block a plan that reads, then edits, then reports.
func TestGraphAcceptsChangesByLaterNodesOfTheSamePlan(t *testing.T) {
	w := graphNodeJSON("w", "write", []string{tools.ToolWriteFile}, "a")
	z := strings.Replace(graphNodeJSON("z", "read", nil, "a", "w"), `"inputs":["a/out"]`, `"inputs":["a/out","w/out"]`, 1)
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}), w, z),
		readNotesStep(), answerStep("A"), passStep(),
		writeStep("notes.txt"), answerStep("EDITED"), passStep(),
		answerStep("REPORT"), passStep())
	m.toolsAutoApprove = true
	planAndApprove(t, m, "read, edit, report")
	for id, state := range nodeStates(m) {
		if state != taskgraph.StateSucceeded {
			t.Fatalf("%s = %s (%s)", id, state, m.graph.run.Status(id).Reason)
		}
	}
	if lastNodeBrief(prov, "z") == "" {
		t.Fatal("z did not run")
	}
}

// Interrupting while results are being checked stops the graph; the check's
// late result must not start a node.
func TestGraphInterruptDuringFreshnessCheck(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEscape}, {Code: 'c', Mod: tea.ModCtrl}} {
		t.Run(key.String(), func(t *testing.T) {
			m, prov := configureGraphTestModel(t,
				graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
					graphNodeJSON("z", "read", nil, "a")),
				readNotesStep(), answerStep("A"), passStep(), answerStep("Z"), passStep())
			driveAgentCommands(t, m, cmdGraph(m, "plan x"))
			queue := []tea.Cmd{cmdGraph(m, "approve "+m.graph.digest()[:8])}
			var held tea.Cmd
			for steps := 0; len(queue) > 0 && held == nil; steps++ {
				if steps > 200 {
					t.Fatal("never reached the freshness check")
				}
				cmd := queue[0]
				queue = queue[1:]
				if cmd == nil {
					continue
				}
				msg := cmd()
				if batch, ok := msg.(tea.BatchMsg); ok {
					queue = append(queue, batch...)
					continue
				}
				_, next := m.Update(msg)
				if m.graph.phase == graphChecking {
					held = next
				} else if next != nil {
					queue = append(queue, next)
				}
			}
			if held == nil {
				t.Fatal("no freshness check was started")
			}
			before := len(prov.requests)
			_, cmd := m.Update(key)
			driveAgentCommands(t, m, tea.Batch(append(queue, cmd, held)...))
			if m.graph.phase != graphIdle || len(prov.requests) != before {
				t.Fatalf("phase=%s requests %d -> %d", m.graph.phase, before, len(prov.requests))
			}
			if got := nodeStates(m)["z"]; got == taskgraph.StateSucceeded || got == taskgraph.StateRunning {
				t.Fatalf("z = %s", got)
			}
		})
	}
}

// A write by a node that does not depend on the reader is not an expected
// change: a consumer of the reader must not use the old result.
func TestGraphTreatsAWriteByAnUnrelatedNodeAsStale(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
			graphNodeJSON("w", "write", []string{tools.ToolWriteFile}),
			graphNodeJSON("z", "read", nil, "a")),
		readNotesStep(), answerStep("A"), passStep(),
		writeStep("notes.txt"), answerStep("WROTE"), passStep())
	m.toolsAutoApprove = true
	planAndApprove(t, m, "x")
	got := nodeStates(m)
	if got["w"] != taskgraph.StateSucceeded || got["a"] == taskgraph.StateSucceeded || got["z"] != taskgraph.StateBlocked {
		t.Fatalf("states = %v", got)
	}
	if lastNodeBrief(prov, "z") != "" {
		t.Fatal("z ran on a stale result")
	}
}
