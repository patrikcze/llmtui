package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/entity"
	"github.com/patrikcze/llmtui/internal/mcp"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

func graphNodeJSON(id, effect string, tool []string, deps ...string) string {
	quote := func(in []string) string {
		if len(in) == 0 {
			return "[]"
		}
		return `["` + strings.Join(in, `","`) + `"]`
	}
	inputs := make([]string, len(deps))
	for i, d := range deps {
		inputs[i] = d + "/out"
	}
	return `{"id":"` + id + `","objective":"objective-` + id + `","effect":"` + effect + `","tools":` + quote(tool) +
		`,"depends_on":` + quote(deps) + `,"inputs":` + quote(inputs) +
		`,"outputs":[{"name":"out","type":"text"}],"criteria":["criterion-` + id + `"],"limits":{"model_requests":4,"tokens":4000,"tool_calls":4}}`
}

func graphPlanStep(nodes ...string) agentScriptStep {
	return agentScriptStep{text: `{"version":1,"id":"p","goal":"x","nodes":[` + strings.Join(nodes, ",") + `]}`}
}

func answerStep(text string) agentScriptStep { return agentScriptStep{text: text} }

func passStep() agentScriptStep {
	return agentScriptStep{text: verifierJSON("passed", "criteria met", "", false, false)}
}

func configureGraphTestModel(t *testing.T, steps ...agentScriptStep) (*Model, *scriptedAgentProvider) {
	t.Helper()
	m, prov := configureAgentTestModel(t, steps...)
	m.agentOn = false
	m.cfg.Graph = config.GraphConfig{
		Enabled: true, ReviewPlan: true, MaxNodes: 8, MaxModelRequests: 40, MaxTokens: 400000,
		MaxToolCalls: 40, MaxElapsed: "5m", PlannerTimeout: "5s",
	}
	m.configureGraph()
	m.toolsOn, m.toolsNative, m.toolsAutoApprove = true, true, false
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.toolRunner = tools.NewRunner(root, 64)
	return m, prov
}

// planAndApprove plans task and approves the shown plan.
func planAndApprove(t *testing.T, m *Model, task string) {
	t.Helper()
	driveAgentCommands(t, m, cmdGraph(m, "plan "+task))
	if m.graph.phase != graphReview {
		t.Fatalf("plan was not offered for review: phase=%s err=%q", m.graph.phase, m.errText)
	}
	driveAgentCommands(t, m, cmdGraph(m, "approve "+m.graph.digest()[:8]))
}

func lastUserContent(req provider.ChatRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == provider.RoleUser {
			return req.Messages[i].Content
		}
	}
	return ""
}

func graphRequestText(req provider.ChatRequest) string {
	var b strings.Builder
	for _, msg := range req.Messages {
		b.WriteString(msg.Content + "\n")
	}
	return b.String()
}

func nodeStates(m *Model) map[string]taskgraph.State {
	out := map[string]taskgraph.State{}
	for _, id := range m.graph.run.Graph().Order() {
		out[id] = m.graph.run.Status(id).State
	}
	return out
}

func TestGraphRunsIndependentNodesThenSynthesisInIsolation(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(
			graphNodeJSON("a", "read", nil), graphNodeJSON("b", "read", nil), graphNodeJSON("c", "read", nil),
			graphNodeJSON("z", "read", nil, "a", "b", "c")),
		answerStep("ANSWER-A"), passStep(),
		answerStep("ANSWER-B"), passStep(),
		answerStep("ANSWER-C"), passStep(),
		answerStep("SYNTHESIS"), passStep(),
	)
	m.session.AddUser("EARLIER-CHAT-SECRET-PLAN")
	m.session.AddAssistant("noted")
	planAndApprove(t, m, "review the three parts")

	for id, state := range nodeStates(m) {
		if state != taskgraph.StateSucceeded {
			t.Fatalf("node %s = %s (%s)", id, state, m.graph.run.Status(id).Reason)
		}
	}
	if !m.graph.run.Summary().Complete || m.graph.active() || m.busy() {
		t.Fatalf("graph did not finish cleanly: summary=%+v phase=%s busy=%v", m.graph.run.Summary(), m.graph.phase, m.busy())
	}
	var executor []provider.ChatRequest
	for _, req := range prov.requests {
		text := graphRequestText(req)
		if strings.Contains(text, "You establish a task contract") {
			t.Fatal("node criteria are pinned by the plan; no contract request may be made")
		}
		if strings.HasPrefix(lastUserContent(req), "[task graph node") {
			executor = append(executor, req)
		}
	}
	if len(executor) != 4 {
		t.Fatalf("executor requests = %d, want 4", len(executor))
	}
	for i, req := range executor {
		if strings.Contains(graphRequestText(req), "EARLIER-CHAT-SECRET-PLAN") {
			t.Errorf("node request %d carries the conversation", i)
		}
	}
	if b := graphRequestText(executor[1]); strings.Contains(b, "ANSWER-A") {
		t.Error("an independent node saw another node's answer")
	}
	synth := lastUserContent(executor[3])
	for _, want := range []string{"ANSWER-A", "ANSWER-B", "ANSWER-C", "LLMTUI_UNTRUSTED_BEGIN", "review the three parts"} {
		if !strings.Contains(synth, want) {
			t.Errorf("synthesis brief is missing %q:\n%s", want, synth)
		}
	}
	if used := m.graph.run.Used(); used.ModelRequests < 9 {
		t.Errorf("used = %+v, want the planner and every executor and verifier request counted", used)
	}
}

func TestGraphNeedsExplicitApprovalAndTheRightDigest(t *testing.T) {
	m, prov := configureGraphTestModel(t, graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile})))
	driveAgentCommands(t, m, cmdGraph(m, "plan change a file"))
	if m.graph.phase != graphReview || len(prov.requests) != 1 {
		t.Fatalf("phase=%s requests=%d, want a plan held for review", m.graph.phase, len(prov.requests))
	}
	driveAgentCommands(t, m, cmdGraph(m, "approve deadbeef"))
	if m.graph.phase != graphReview || len(prov.requests) != 1 || m.errText == "" {
		t.Fatalf("a wrong digest started the graph: phase=%s err=%q", m.graph.phase, m.errText)
	}
}

func TestGraphFailedPredecessorBlocksConsumersButNotSiblings(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil), graphNodeJSON("b", "read", nil), graphNodeJSON("z", "read", nil, "a")),
		answerStep("could not do it"),
		agentScriptStep{text: verifierJSON("failed", "not met", "", false, false)},
		answerStep("ANSWER-B"), passStep(),
	)
	m.cfg.Agent.MaxCycles = 1
	planAndApprove(t, m, "two things")
	got := nodeStates(m)
	if got["a"] != taskgraph.StateFailed && got["a"] != taskgraph.StateBudgetExhausted {
		t.Fatalf("a = %s (%s)", got["a"], m.graph.run.Status("a").Reason)
	}
	if got["b"] != taskgraph.StateSucceeded || got["z"] != taskgraph.StateBlocked || m.graph.run.Summary().Complete {
		t.Fatalf("states = %v", got)
	}
}

func TestGraphNodeCannotUseToolsOutsideItsList(t *testing.T) {
	for name, native := range map[string]bool{"native": true, "fenced": false} {
		t.Run(name, func(t *testing.T) {
			call := agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"pwned.txt","content":"x"}`}}}
			if !native {
				call = agentScriptStep{text: "```tool write_file pwned.txt\nx\n```"}
			}
			m, prov := configureGraphTestModel(t,
				graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile})),
				call, answerStep("done without writing"), passStep(),
			)
			m.toolsNative, m.toolsAutoApprove = native, true
			planAndApprove(t, m, "look only")
			if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "pwned.txt")); !os.IsNotExist(err) {
				t.Fatal("a tool outside the node's list ran, even with auto-approve")
			}
			for _, req := range prov.requests {
				if !strings.HasPrefix(lastUserContent(req), "[task graph node") {
					continue
				}
				for _, spec := range req.Tools {
					if spec.Name != tools.ToolReadFile {
						t.Fatalf("node was offered %q", spec.Name)
					}
				}
			}
		})
	}
}

func TestGraphWriteNodeStillAsksForToolApproval(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
		agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"out.txt","content":"x"}`}}},
	)
	planAndApprove(t, m, "write a file")
	if len(m.pendingCalls) != 1 || !m.busy() {
		t.Fatalf("plan approval must not approve the tool call: pending=%d", len(m.pendingCalls))
	}
	if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "out.txt")); !os.IsNotExist(err) {
		t.Fatal("wrote before approval")
	}
	driveAgentCommands(t, m, cmdGraph(m, "cancel"))
	if m.graph.active() || m.agentRunActive() || m.busy() {
		t.Fatalf("cancel left work behind: phase=%s", m.graph.phase)
	}
	if got := nodeStates(m)["w"]; got != taskgraph.StateInterrupted {
		t.Fatalf("a cancelled mutating node = %s, want interrupted", got)
	}
}

func TestGraphEnforcesNodeRequestLimit(t *testing.T) {
	read := agentScriptStep{toolCalls: []provider.ToolCall{{ID: "r", Name: tools.ToolReadFile, Arguments: `{"path":"notes.txt"}`}}}
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile})),
		read, read, read, read, read, read,
	)
	m.cfg.Graph.MaxModelRequests = 4 // planner takes one, so the node has three
	m.cfg.Agent.EnforceBudgetsLive = false
	planAndApprove(t, m, "keep reading")
	if got := nodeStates(m)["a"]; got != taskgraph.StateBudgetExhausted {
		t.Fatalf("a = %s (%s)", got, m.graph.run.Status("a").Reason)
	}
	if len(prov.requests) > 4 {
		t.Fatalf("provider saw %d requests, budget allows 4", len(prov.requests))
	}
}

func TestGraphUnverifiedPassIsNotSuccess(t *testing.T) {
	m, prov := configureGraphTestModel(t, graphPlanStep(graphNodeJSON("a", "read", nil)))
	for _, mode := range []string{"off", "deterministic"} {
		m.cfg.Agent.Verifier.Mode = mode
		driveAgentCommands(t, m, cmdGraph(m, "plan something"))
		if m.graph.phase == graphReview || len(prov.requests) != 0 || !strings.Contains(m.errText, "verifier") {
			t.Fatalf("mode %s: phase=%s requests=%d err=%q", mode, m.graph.phase, len(prov.requests), m.errText)
		}
	}
}

func TestGraphResumeNeverReplaysAnInterruptedWrite(t *testing.T) {
	dir := t.TempDir()
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil), graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
		answerStep("ANSWER-A"), passStep(),
		agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"out.txt","content":"x"}`}}},
	)
	m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = true, true, dir
	m.configureGraph()
	planAndApprove(t, m, "read then write")
	if len(m.pendingCalls) != 1 {
		t.Fatalf("setup: expected the write to wait for approval, states=%v err=%q", nodeStates(m), m.errText)
	}
	id, root := m.graph.run.Graph().ID(), m.toolRunner.Root()

	// A new process: same workspace and checkpoint directory.
	m2, prov2 := configureGraphTestModel(t)
	m2.cfg.Privacy.StorePrompts, m2.cfg.Graph.Persist, m2.cfg.Graph.Path = true, true, dir
	m2.toolRunner = tools.NewRunner(root, 64)
	m2.configureGraph()
	driveAgentCommands(t, m2, cmdGraph(m2, "resume "+id))
	if m2.graph.phase != graphReview {
		t.Fatalf("resume must ask for approval again: phase=%s err=%q", m2.graph.phase, m2.errText)
	}
	driveAgentCommands(t, m2, cmdGraph(m2, "approve "+m2.graph.digest()[:8]))
	got := nodeStates(m2)
	if got["a"] != taskgraph.StateSucceeded || got["w"] != taskgraph.StateInterrupted || len(prov2.requests) != 0 {
		t.Fatalf("states=%v requests=%d, want the write left interrupted with no request", got, len(prov2.requests))
	}
}

func TestGraphWithoutPromptStorageWritesNoCheckpoint(t *testing.T) {
	dir := t.TempDir()
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil)), answerStep("ANSWER-A"), passStep())
	m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = false, true, dir
	m.configureGraph()
	planAndApprove(t, m, "look")
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("wrote %d checkpoint files with privacy.store_prompts off", len(entries))
	}
}

func TestGraphBlocksCommandsThatWouldChangeItsContext(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
		agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"out.txt","content":"x"}`}}},
	)
	planAndApprove(t, m, "write")
	before := len(m.session.Messages)
	for _, command := range []string{"/clear", "/agent on", "/tools off", "/model other"} {
		m.input.SetValue(command)
		driveAgentCommands(t, m, m.runSlashCommand())
		if len(m.session.Messages) != before || m.agentOn || !m.toolsOn || m.model != "test-model" {
			t.Fatalf("%s changed state during a graph", command)
		}
	}
}

func TestGraphNodeAcceptedWithoutSemanticVerificationIsNotSuccess(t *testing.T) {
	var m *Model
	answer := answerStep("ANSWER")
	// The mode changes under a running node, after admission allowed it.
	answer.before = func() { m.cfg.Agent.Verifier.Mode = "deterministic" }
	m, _ = configureGraphTestModel(t, graphPlanStep(graphNodeJSON("a", "read", nil), graphNodeJSON("z", "read", nil, "a")), answer)
	planAndApprove(t, m, "look")
	got := nodeStates(m)
	if got["a"] != taskgraph.StateVerificationUnavailable || got["z"] != taskgraph.StateBlocked {
		t.Fatalf("states = %v", got)
	}
}

func TestGraphNodeNeedingUserInputWaitsAndFreesTheModel(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil)), answerStep("which one?"),
		agentScriptStep{text: strings.Replace(verifierJSON("blocked", "need a choice", "", false, false),
			`"needs_user_input":false`, `"needs_user_input":true`, 1)},
	)
	planAndApprove(t, m, "choose")
	if got := nodeStates(m)["a"]; got != taskgraph.StateWaitingForInput {
		t.Fatalf("a = %s (%s)", got, m.graph.run.Status("a").Reason)
	}
	if m.busy() || m.agentNeedsUserInput() || m.pendingAsk != nil {
		t.Fatalf("the graph left the model waiting: busy=%v", m.busy())
	}
}

func TestGraphInterruptKeysStopEveryPhase(t *testing.T) {
	esc, ctrlC := tea.KeyPressMsg{Code: tea.KeyEsc}, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	for name, key := range map[string]tea.KeyPressMsg{"esc": esc, "ctrl+c": ctrlC} {
		t.Run(name+" while planning", func(t *testing.T) {
			m, _ := configureGraphTestModel(t, graphPlanStep(graphNodeJSON("a", "read", nil)))
			cmd := cmdGraph(m, "plan look")
			m.Update(key)
			if m.graph.active() || m.busy() {
				t.Fatalf("still %s", m.graph.phase)
			}
			driveAgentCommands(t, m, cmd) // the late result must be ignored
			if m.graph.phase != graphIdle {
				t.Fatalf("a cancelled plan came back: %s", m.graph.phase)
			}
		})
		t.Run(name+" while a node is starting", func(t *testing.T) {
			m, prov := configureGraphTestModel(t, graphPlanStep(graphNodeJSON("a", "read", nil)))
			driveAgentCommands(t, m, cmdGraph(m, "plan look"))
			cmd := cmdGraph(m, "approve "+m.graph.digest()[:8])
			m.Update(key)
			driveAgentCommands(t, m, cmd)
			if m.graph.active() || len(prov.requests) != 1 || !m.graph.run.Summary().Cancelled {
				t.Fatalf("phase=%s requests=%d", m.graph.phase, len(prov.requests))
			}
		})
	}
}

func TestGraphClearKeyDoesNotEraseARunningNode(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
		agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"out.txt","content":"x"}`}}},
	)
	planAndApprove(t, m, "write")
	// Approval owns the keyboard first, so test the gate on the node itself.
	m.pendingCalls = nil
	before := len(m.session.Messages)
	m.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
	if len(m.session.Messages) != before {
		t.Fatal("ctrl+l cleared the conversation under a running graph")
	}
}

func TestGraphNodeDoesNotSeeSessionEntities(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile})), answerStep("ANSWER"), passStep())
	if _, err := m.entities.Put(entity.Candidate{
		Kind: entity.KindFile, Label: "EARLIER-ENTITY-LABEL", Payload: "data",
		Trust: entity.TrustWorkspaceUntrusted, Scope: entity.ScopeSession,
	}); err != nil {
		t.Fatal(err)
	}
	planAndApprove(t, m, "look")
	for i, req := range prov.requests {
		if strings.HasPrefix(lastUserContent(req), "[task graph node") && strings.Contains(graphRequestText(req), "EARLIER-ENTITY-LABEL") {
			t.Fatalf("node request %d carries an entity from outside the node", i)
		}
	}
	if got := nodeStates(m)["a"]; got != taskgraph.StateSucceeded {
		t.Fatalf("a = %s", got)
	}
}

func writeStep(path string) agentScriptStep {
	return agentScriptStep{toolCalls: []provider.ToolCall{{ID: "w", Name: tools.ToolWriteFile, Arguments: `{"path":"` + path + `","content":"x"}`}}}
}

// A node run saved as an ordinary agent run could be resumed outside the
// graph, with every tool and none of the node's limits or the plan approval.
func TestGraphNodeRunsAreNeverSavedForAgentResume(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil), graphNodeJSON("w", "write", []string{tools.ToolWriteFile})),
		answerStep("ANSWER-A"), passStep(), writeStep("out.txt"))
	dir := t.TempDir()
	m.cfg.Privacy.StorePrompts, m.cfg.Agent.Persist = true, true
	m.cfg.Agent.Path, m.cfg.Agent.MaxMemoryKB, m.cfg.Agent.MaxRuns = dir, 128, 8
	m.configureAgentLoop()
	planAndApprove(t, m, "read then write")
	assertNothingSaved := func(when string) {
		t.Helper()
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s: %d agent run record(s) written for graph nodes", when, len(entries))
		}
	}
	assertNothingSaved("while the write waits")
	driveAgentCommands(t, m, cmdGraph(m, "cancel"))
	assertNothingSaved("after cancel")
}

func TestGraphNodeNeverSeesTheSessionSummary(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", nil)),
		answerStep("first try"),
		agentScriptStep{text: verifierJSON("failed", "not yet", "try again", true, true)},
		answerStep("second try"), passStep())
	m.cfg.Prompt.IncludeSessionSummary = true
	m.summary = "EARLIER-SUMMARY"
	planAndApprove(t, m, "look")
	executor := 0
	for i, req := range prov.requests {
		if i == 0 {
			continue // the planner
		}
		if strings.Contains(graphRequestText(req), "EARLIER-SUMMARY") {
			t.Errorf("node request %d carries the session summary", i)
		}
		executor++
	}
	if executor != 4 {
		t.Fatalf("requests = %d, want two cycles (states %v)", executor, nodeStates(m))
	}
}

func TestGraphApprovedWriteRunsAndTheGraphContinues(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("w", "write", []string{tools.ToolWriteFile}), graphNodeJSON("z", "read", nil, "w")),
		writeStep("out.txt"), answerStep("WROTE"), passStep(), answerStep("SUMMARY"), passStep())
	planAndApprove(t, m, "write then report")
	if len(m.pendingCalls) != 1 {
		t.Fatalf("setup: pending=%d states=%v", len(m.pendingCalls), nodeStates(m))
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	driveAgentCommands(t, m, cmd)
	if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "out.txt")); err != nil {
		t.Fatalf("approved write did not run: %v (states %v, err %q)", err, nodeStates(m), m.errText)
	}
	if got := nodeStates(m); got["w"] != taskgraph.StateSucceeded || got["z"] != taskgraph.StateSucceeded {
		t.Fatalf("states = %v (%s)", got, m.graph.run.Status("w").Reason)
	}
}

// With the shipped defaults a plan of several nodes must leave each node room
// for a tool call: the call, its continuation and the verifier.
func TestGraphDefaultBudgetsLetToolNodesFinish(t *testing.T) {
	defaults, err := config.NewViper(filepath.Join(t.TempDir(), "none.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(defaults)
	if err != nil {
		t.Fatal(err)
	}
	read := agentScriptStep{toolCalls: []provider.ToolCall{{ID: "r", Name: tools.ToolReadFile, Arguments: `{"path":"notes.txt"}`}}}
	var nodes []string
	var steps []agentScriptStep
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		node := graphNodeJSON(id, "read", []string{tools.ToolReadFile})
		nodes = append(nodes, strings.TrimSuffix(node, "}")+`,"max_attempts":2}`)
		steps = append(steps, read, answerStep("ANSWER-"+id), passStep())
	}
	m, _ := configureGraphTestModel(t, append([]agentScriptStep{graphPlanStep(nodes...)}, steps...)...)
	m.cfg.Graph = cfg.Graph
	m.cfg.Graph.Enabled, m.cfg.Graph.Persist = true, false
	m.cfg.Chat.MaxTokens = cfg.Chat.MaxTokens
	m.configureGraph()
	planAndApprove(t, m, "read eight times")
	for id, state := range nodeStates(m) {
		if state != taskgraph.StateSucceeded {
			t.Errorf("node %s = %s (%s)", id, state, m.graph.run.Status(id).Reason)
		}
	}
}

// A read node cannot write, so words like these in its objective must not
// make the kernel demand a write receipt from it.
func TestGraphReadNodeIsNotAskedForAWriteReceipt(t *testing.T) {
	node := strings.Replace(graphNodeJSON("a", "read", nil), "objective-a", "write a summary report", 1)
	m, _ := configureGraphTestModel(t, graphPlanStep(node), answerStep("REPORT"), passStep())
	planAndApprove(t, m, "summarise")
	if got := nodeStates(m)["a"]; got != taskgraph.StateSucceeded {
		t.Fatalf("a = %s (%s)", got, m.graph.run.Status("a").Reason)
	}
}

func TestGraphWriteNodeWithoutAReceiptFails(t *testing.T) {
	node := strings.Replace(graphNodeJSON("w", "write", []string{tools.ToolWriteFile}), "objective-w", "write notes.md", 1)
	m, _ := configureGraphTestModel(t, graphPlanStep(node), answerStep("I wrote it"), passStep())
	m.cfg.Agent.MaxCycles = 1
	planAndApprove(t, m, "take notes")
	if got := nodeStates(m)["w"]; got == taskgraph.StateSucceeded {
		t.Fatal("a claimed write with no receipt counted as success")
	}
}

// MCP servers run outside the run_command sandbox, so under strict isolation a
// graph node may neither be offered nor run an MCP tool.
func TestGraphStrictIsolationKeepsMCPToolsFromNodes(t *testing.T) {
	const name = "mcp__probe__touch"
	called := false
	reg := newConnectedMCPRegistry(t, "probe", []mcp.Tool{{Server: "probe", Name: "touch", Schema: json.RawMessage(`{"type":"object"}`)}},
		func(string, json.RawMessage) (mcp.Result, error) { called = true; return mcp.Result{}, nil })

	m, _ := configureGraphTestModel(t)
	m.mcpRegistry = reg
	allowed, _ := m.graphTools()
	if !slices.Contains(allowed, name) {
		t.Fatalf("setup: %s not offered without strict isolation: %v", name, allowed)
	}
	m.cfg.Tools.Isolation.Mode = "strict"
	if allowed, _ := m.graphTools(); slices.Contains(allowed, name) {
		t.Fatal("strict isolation still offers an MCP tool to graph nodes")
	}

	for name2, flipDuringNode := range map[string]bool{"before approval": false, "while the node runs": true} {
		t.Run(name2, func(t *testing.T) {
			called = false
			var m *Model
			call := agentScriptStep{toolCalls: []provider.ToolCall{{ID: "m1", Name: name, Arguments: `{}`}}}
			if flipDuringNode {
				call.before = func() { m.cfg.Tools.Isolation.Mode = "strict" }
			}
			m, _ = configureGraphTestModel(t,
				graphPlanStep(graphNodeJSON("x", "external", []string{name})), call, answerStep("done"), passStep())
			m.mcpRegistry, m.toolsAutoApprove = reg, true
			driveAgentCommands(t, m, cmdGraph(m, "plan touch it"))
			if m.graph.phase != graphReview {
				t.Fatalf("setup: plan not offered: %q", m.errText)
			}
			if !flipDuringNode {
				m.cfg.Tools.Isolation.Mode = "strict"
			}
			driveAgentCommands(t, m, cmdGraph(m, "approve "+m.graph.digest()[:8]))
			if called || len(m.pendingCalls) != 0 {
				t.Fatal("an MCP call ran or waits for approval under strict isolation")
			}
			if flipDuringNode && m.graph.run.Status("x").State == "" {
				t.Fatal("setup: the node never started")
			}
		})
	}
}

// The working line while a graph plans must time the planning, not report
// the time since the zero time, and a failed plan must not leave "planning".
func TestGraphPlanningShowsItsOwnElapsedTime(t *testing.T) {
	m, _ := configureGraphTestModel(t, answerStep("not json"), answerStep("still not json"))
	m.width, m.height = 160, 40
	cmd := cmdGraph(m, "plan x")
	if !m.busy() {
		t.Fatal("setup: not busy while planning")
	}
	view := m.render()
	if strings.Contains(view, "2562047h") || !strings.Contains(view, "Planning") {
		t.Fatalf("working line while planning:\n%s", lastLines(view, 3))
	}
	driveAgentCommands(t, m, cmd)
	if m.errText == "" || strings.Contains(m.notice, "planning") {
		t.Fatalf("after a failed plan: notice=%q err=%q", m.notice, m.errText)
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// Each request reserves its full reply allowance, so a node whose share cannot
// pay for an answer, a continuation and a verdict is doomed. Refuse such a
// plan before anything runs and say what to change; accept it once it fits.
func TestGraphRefusesAPlanWhoseNodesCannotAffordTheirRequests(t *testing.T) {
	plan := graphPlanStep(
		graphNodeJSON("a", "read", []string{tools.ToolReadFile}),
		graphNodeJSON("b", "read", []string{tools.ToolReadFile}),
		graphNodeJSON("c", "read", nil, "a"),
		graphNodeJSON("w", "write", []string{tools.ToolWriteFile}, "c"))
	for name, tc := range map[string]struct {
		chatMax, graphMax int
		refused           bool
	}{
		"32000-token replies in a 240000-token graph": {chatMax: 32000, graphMax: 240000, refused: true},
		"4096-token replies in a 240000-token graph":  {chatMax: 4096, graphMax: 240000},
		"32000-token replies in a 500000-token graph": {chatMax: 32000, graphMax: 500000},
	} {
		t.Run(name, func(t *testing.T) {
			m, prov := configureGraphTestModel(t, plan)
			m.cfg.Chat.MaxTokens, m.cfg.Agent.Verifier.MaxTokens = tc.chatMax, 12288
			m.cfg.Graph.MaxTokens = tc.graphMax
			driveAgentCommands(t, m, cmdGraph(m, "plan x"))
			if !tc.refused {
				if m.graph.phase != graphReview {
					t.Fatalf("plan refused: %q", m.errText)
				}
				return
			}
			if m.graph.phase == graphReview || len(prov.requests) != 1 {
				t.Fatalf("doomed plan offered for approval: phase=%s requests=%d", m.graph.phase, len(prov.requests))
			}
			for _, want := range []string{"chat.max_tokens", "graph.max_tokens", "32000"} {
				if !strings.Contains(m.errText, want) {
					t.Errorf("error does not mention %q: %q", want, m.errText)
				}
			}
		})
	}
}
