package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

// A denied tool call is never turned into a success by a verifier that says
// "passed": the write node fails, its consumer is blocked, an independent node
// still runs, and nothing is written.
func TestGraphDeniedWriteFailsTheNodeAndBlocksItsConsumers(t *testing.T) {
	w := strings.Replace(graphNodeJSON("w", "write", []string{tools.ToolWriteFile}), "objective-w", "write out.txt", 1)
	m, _ := configureGraphTestModel(t,
		graphPlanStep(w, graphNodeJSON("x", "read", nil), graphNodeJSON("z", "read", nil, "w")),
		writeStep("out.txt"), answerStep("I wrote it"), passStep(),
		answerStep("ANSWER-X"), passStep())
	m.cfg.Agent.MaxCycles = 1
	planAndApprove(t, m, "write then report")
	if len(m.pendingCalls) != 1 {
		t.Fatalf("setup: pending=%d states=%v", len(m.pendingCalls), nodeStates(m))
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	driveAgentCommands(t, m, cmd)
	if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "out.txt")); !os.IsNotExist(err) {
		t.Fatal("a denied write happened")
	}
	got := nodeStates(m)
	if got["w"] == taskgraph.StateSucceeded || got["z"] != taskgraph.StateBlocked || got["x"] != taskgraph.StateSucceeded {
		t.Fatalf("states = %v (w: %s)", got, m.graph.run.Status("w").Reason)
	}
}

// Approval is for one exact plan. A new plan withdraws the old approval, and
// a checkpoint whose plan was edited on disk is not resumed.
func TestGraphApprovalCoversOnlyTheExactPlan(t *testing.T) {
	t.Run("a new plan replaces the old one", func(t *testing.T) {
		m, prov := configureGraphTestModel(t,
			graphPlanStep(graphNodeJSON("a", "read", nil)),
			graphPlanStep(graphNodeJSON("b", "read", nil)))
		driveAgentCommands(t, m, cmdGraph(m, "plan first"))
		old := m.graph.digest()
		driveAgentCommands(t, m, cmdGraph(m, "plan second"))
		if m.graph.digest() == old {
			t.Fatal("setup: the plans have the same digest")
		}
		driveAgentCommands(t, m, cmdGraph(m, "approve "+old[:8]))
		if m.graph.phase != graphReview || len(prov.requests) != 2 {
			t.Fatalf("the replaced plan's digest started a run: phase=%s", m.graph.phase)
		}
	})
	t.Run("an edited checkpoint", func(t *testing.T) {
		dir := t.TempDir()
		m, _ := configureGraphTestModel(t,
			graphPlanStep(graphNodeJSON("a", "read", nil), graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
			answerStep("A"), passStep(), writeStep("out.txt"))
		m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = true, true, dir
		m.configureGraph()
		planAndApprove(t, m, "read then write")
		id, root := m.graph.run.Graph().ID(), m.toolRunner.Root()
		file := filepath.Join(dir, id+".json")
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(data), "objective-w", "objective-w and also delete everything", 1)
		if edited == string(data) {
			t.Fatal("setup: objective not found in the checkpoint")
		}
		if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		m2, prov2 := configureGraphTestModel(t)
		m2.cfg.Privacy.StorePrompts, m2.cfg.Graph.Persist, m2.cfg.Graph.Path = true, true, dir
		m2.toolRunner = tools.NewRunner(root, 64)
		m2.configureGraph()
		driveAgentCommands(t, m2, cmdGraph(m2, "resume "+id))
		if m2.graph.phase == graphReview || m2.errText == "" || len(prov2.requests) != 0 {
			t.Fatalf("an edited checkpoint was offered for approval: phase=%s err=%q", m2.graph.phase, m2.errText)
		}
	})
}

func TestGraphRefusesPlansWithUnsupportedOrDanglingOutputs(t *testing.T) {
	for name, node := range map[string]string{
		"json output": strings.Replace(graphNodeJSON("a", "read", nil), `"type":"text"`, `"type":"json"`, 1),
		"file output": strings.Replace(graphNodeJSON("a", "read", nil), `"type":"text"`, `"type":"file"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := configureGraphTestModel(t, graphPlanStep(node))
			driveAgentCommands(t, m, cmdGraph(m, "plan x"))
			if m.graph.phase == graphReview || !strings.Contains(m.errText, "text") {
				t.Fatalf("phase=%s err=%q", m.graph.phase, m.errText)
			}
		})
	}
	t.Run("input names an output that does not exist", func(t *testing.T) {
		z := strings.Replace(graphNodeJSON("z", "read", nil, "a"), `"inputs":["a/out"]`, `"inputs":["a/missing"]`, 1)
		m, _ := configureGraphTestModel(t, graphPlanStep(graphNodeJSON("a", "read", nil), z))
		driveAgentCommands(t, m, cmdGraph(m, "plan x"))
		if m.graph.phase == graphReview || m.errText == "" {
			t.Fatalf("phase=%s err=%q", m.graph.phase, m.errText)
		}
	})
}

// driveCapturingCheckpoints is driveAgentCommands that copies the checkpoint
// directory after every checkpoint write, so each saved state can be resumed.
func driveCapturingCheckpoints(t *testing.T, m *Model, first tea.Cmd, dir string) []string {
	t.Helper()
	var snaps []string
	queue := []tea.Cmd{first}
	for steps := 0; len(queue) > 0; steps++ {
		if steps > 300 {
			t.Fatal("driver exceeded 300 messages")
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
		if next != nil {
			queue = append(queue, next)
		}
		if _, saved := msg.(graphSavedMsg); saved {
			snap := t.TempDir()
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(snap, e.Name()), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			snaps = append(snaps, snap)
		}
	}
	return snaps
}

// A restart can happen after any checkpoint. Resuming each one must give the
// state the rules promise: a read node that was running runs again, a write
// that was running is interrupted and never replayed, a finished producer
// whose in-memory result is still needed runs again, and a finished graph
// stays finished without a single request.
func TestGraphResumeFromEveryCheckpoint(t *testing.T) {
	dir := t.TempDir()
	m, _ := configureGraphTestModel(t,
		graphPlanStep(withAttempts(graphNodeJSON("a", "read", nil), 2),
			graphNodeJSON("w", "write", []string{tools.ToolWriteFile}), graphNodeJSON("z", "read", nil, "a")),
		answerStep("A"), passStep(),
		writeStep("out.txt"), answerStep("WROTE"), passStep(),
		answerStep("Z"), passStep())
	m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = true, true, dir
	m.toolsAutoApprove = true
	m.configureGraph()
	driveAgentCommands(t, m, cmdGraph(m, "plan read write report"))
	snaps := driveCapturingCheckpoints(t, m, cmdGraph(m, "approve "+m.graph.digest()[:8]), dir)
	if !m.graph.run.Summary().Complete {
		t.Fatalf("setup: graph incomplete: %v", nodeStates(m))
	}
	id, root := m.graph.run.Graph().ID(), m.toolRunner.Root()

	type want struct {
		next   string // node started first after approval, "" for none
		states map[string]taskgraph.State
	}
	wants := []want{
		{next: "a", states: map[string]taskgraph.State{"w": taskgraph.StatePending, "z": taskgraph.StatePending}},
		{next: "a", states: map[string]taskgraph.State{"w": taskgraph.StateInterrupted, "z": taskgraph.StatePending}},
		// z was running with its only attempt: an interrupted attempt counts,
		// so it fails rather than running a second time, and a is not rerun
		// for a consumer that can no longer run.
		{next: "", states: map[string]taskgraph.State{"a": taskgraph.StateSucceeded, "w": taskgraph.StateSucceeded, "z": taskgraph.StateFailed}},
		{next: "", states: map[string]taskgraph.State{"a": taskgraph.StateSucceeded, "w": taskgraph.StateSucceeded, "z": taskgraph.StateSucceeded}},
	}
	if len(snaps) != len(wants) {
		t.Fatalf("captured %d checkpoints, want %d (launch a, launch w, launch z, finish)", len(snaps), len(wants))
	}
	for i, snap := range snaps {
		m2, prov2 := configureGraphTestModel(t)
		m2.cfg.Privacy.StorePrompts, m2.cfg.Graph.Persist, m2.cfg.Graph.Path = true, true, snap
		m2.toolRunner = tools.NewRunner(root, 64)
		m2.configureGraph()
		driveAgentCommands(t, m2, cmdGraph(m2, "resume "+id))
		if m2.graph.phase != graphReview {
			t.Fatalf("checkpoint %d: resume did not ask for approval: %q", i, m2.errText)
		}
		// Approve without running anything: inspect the restored run as the
		// first node is reserved.
		_ = cmdGraph(m2, "approve "+m2.graph.digest()[:8])
		run := m2.graph.run
		if run == nil {
			t.Fatalf("checkpoint %d: approval failed: %q", i, m2.errText)
		}
		started := ""
		for _, n := range run.Graph().Order() {
			if run.Status(n).State == taskgraph.StateRunning {
				started = n
			}
		}
		if started != wants[i].next {
			t.Errorf("checkpoint %d: started %q, want %q", i, started, wants[i].next)
		}
		for n, state := range wants[i].states {
			if got := run.Status(n).State; got != state {
				t.Errorf("checkpoint %d: %s = %s, want %s (%s)", i, n, got, state, run.Status(n).Reason)
			}
		}
		if len(prov2.requests) != 0 {
			t.Errorf("checkpoint %d: %d request(s) before anything ran", i, len(prov2.requests))
		}
	}
}

func TestGraphCancelledRunCannotBeResumed(t *testing.T) {
	dir := t.TempDir()
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile})), writeStep("out.txt"))
	m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = true, true, dir
	m.configureGraph()
	planAndApprove(t, m, "write")
	id, root := m.graph.run.Graph().ID(), m.toolRunner.Root()
	driveAgentCommands(t, m, cmdGraph(m, "cancel"))

	m2, prov2 := configureGraphTestModel(t)
	m2.cfg.Privacy.StorePrompts, m2.cfg.Graph.Persist, m2.cfg.Graph.Path = true, true, dir
	m2.toolRunner = tools.NewRunner(root, 64)
	m2.configureGraph()
	driveAgentCommands(t, m2, cmdGraph(m2, "resume "+id))
	if m2.graph.phase == graphReview || !strings.Contains(m2.errText, "cancelled") || len(prov2.requests) != 0 {
		t.Fatalf("phase=%s err=%q", m2.graph.phase, m2.errText)
	}
}
