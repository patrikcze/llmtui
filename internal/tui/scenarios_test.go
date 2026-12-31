package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/cache"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/mcp"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/rag"
	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

// The tests in this file follow one situation through several parts of the
// app. What each part does on its own is tested next to it.

func toolCallStep(name, arguments string) agentScriptStep {
	return agentScriptStep{toolCalls: []provider.ToolCall{{ID: "call_1", Name: name, Arguments: arguments}}}
}

func key(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Text: string(r)} }

// A file that must not be read stays out of everything the app keeps or
// sends, whichever way the model asks for it.
func TestExcludedFileReachesNothing(t *testing.T) {
	const sentinel = "inert-sentinel-4711"
	root, state := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(root, ".env"), "NAME="+sentinel+"\n")
	writeFixture(t, filepath.Join(root, "notes.txt"), "NAME=ordinary\n")
	if err := os.Symlink(".env", filepath.Join(root, "settings.txt")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	asks := []agentScriptStep{
		toolCallStep(tools.ToolReadFile, `{"path":".env"}`),
		toolCallStep(tools.ToolReadFile, `{"path":"settings.txt"}`),
		toolCallStep(tools.ToolGrep, `{"pattern":"NAME","path":"."}`),
		toolCallStep(tools.ToolGrep, `{"pattern":"NAME","path":".env"}`),
		toolCallStep(tools.ToolRunCommand, `{"command":"cat .env"}`),
		toolCallStep(tools.ToolRunCommand, `{"command":"cat settings.txt"}`),
		toolCallStep(tools.ToolRunCommand, `{"command":"grep -r NAME ."}`),
	}
	for name, native := range map[string]bool{"native": true, "fenced": false} {
		t.Run(name, func(t *testing.T) {
			m, prov := configureAgentTestModel(t)
			m.agentOn, m.toolsOn, m.toolsNative = false, true, native
			m.toolRunner = tools.NewRunner(root, 64)
			dir := filepath.Join(state, name)
			m.cfg.Chat.HistoryDir, m.historyDir = filepath.Join(dir, "history"), filepath.Join(dir, "history")
			m.configureOperationLog()
			m.responseCache = cache.New(filepath.Join(dir, "cache"), time.Hour, 16, true)
			m.cfg.Cache.CacheStreamedResponses = true
			m.cfg.RAG.Workspace.Root = root
			m.cfg.RAG.Workspace.Include, m.cfg.RAG.Workspace.Exclude = []string{"**/*"}, []string{"**/.env", ".env"}
			m.ragStore = rag.NewStore(filepath.Join(dir, "rag")).ForRoot(root)
			driveAgentCommands(t, m, cmdRag(m, "index"))
			if m.ragIndex == nil {
				t.Fatalf("no index: %s", m.errText)
			}

			denied := 0
			for i, step := range asks {
				if !native {
					call := step.toolCalls[0]
					var args map[string]string
					if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
						t.Fatal(err)
					}
					body := args["pattern"] + args["command"]
					step = agentScriptStep{text: strings.TrimSpace("```tool "+call.Name+" "+args["path"]) + "\n" + body + "\n```"}
				}
				prov.steps = append(prov.steps, step, agentScriptStep{text: "I could not see it."})
				driveAgentCommands(t, m, m.submit(fmt.Sprintf("question %d", i), nil))
				if len(m.pendingCalls) > 0 {
					denied++
					_, cmd := m.updateToolApproval(key('n'))
					driveAgentCommands(t, m, cmd)
				}
				if m.busy() || len(m.pendingCalls) > 0 {
					t.Fatalf("question %d is not over", i)
				}
			}
			if denied == 0 {
				t.Error("nothing asked for approval")
			}
			if _, err := m.saveSession(true); err != nil {
				t.Fatal(err)
			}

			seen := ""
			for _, req := range prov.requests {
				seen += graphRequestText(req)
			}
			if !strings.Contains(seen, "ordinary") {
				t.Error("the search did not find the ordinary file either")
			}
			diagnostics := fmt.Sprintf("%+v", m.lastDebug) + m.renderSettledTranscript() + m.render()
			if strings.Contains(seen, sentinel) || strings.Contains(diagnostics, sentinel) {
				t.Error("the content reached the model or the screen")
			}
			files := 0
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				files++
				data, err := os.ReadFile(path)
				if strings.Contains(string(data), sentinel) {
					t.Errorf("the content is in %s", path)
				}
				return err
			})
			if err != nil || files < 3 {
				t.Errorf("looked at %d files, %v", files, err)
			}
		})
	}
}

func TestDisabledToolsRunNothing(t *testing.T) {
	for name, step := range map[string]agentScriptStep{
		"native": toolCallStep(tools.ToolWriteFile, `{"path":"out.txt","content":"x"}`),
		"fenced": {text: "```tool write_file out.txt\nx\n```"},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := configureAgentTestModel(t, step, agentScriptStep{text: "done"})
			m.agentOn, m.toolsOn, m.toolsNative, m.toolsAutoApprove = false, false, name == "native", true
			m.toolRunner = tools.NewRunner(t.TempDir(), 64)
			driveAgentCommands(t, m, m.submit("hello", nil))
			if entries, _ := os.ReadDir(m.toolRunner.Root()); len(entries) != 0 || len(m.pendingCalls) != 0 || m.busy() {
				t.Errorf("files %v, %d pending calls, busy %v", entries, len(m.pendingCalls), m.busy())
			}
		})
	}
}

// countingClient is an MCP server that notes the calls it gets.
type countingClient struct {
	mcp.Client
	calls []string
}

func (c *countingClient) Connect(context.Context) error { return nil }
func (c *countingClient) Close() error                  { return nil }
func (c *countingClient) ListTools(context.Context) ([]mcp.Tool, error) {
	return []mcp.Tool{{Name: "create", Schema: json.RawMessage(`{"type":"object"}`)}}, nil
}
func (c *countingClient) CallTool(_ context.Context, _ string, input json.RawMessage) (mcp.Result, error) {
	c.calls = append(c.calls, string(input))
	return mcp.Result{Content: "created"}, nil
}

// An approval covers the request that was shown, once or for a while, and
// nothing that differs from it.
func TestGrantCoversExactlyTheShownCall(t *testing.T) {
	m, prov := configureAgentTestModel(t)
	m.agentOn, m.toolsOn, m.toolsNative = false, true, true
	m.toolRunner = tools.NewRunner(t.TempDir(), 64)
	client := &countingClient{}
	m.mcpRegistry = mcp.NewRegistry([]mcp.ServerConfig{{Name: "gh", Enabled: true, Transport: mcp.TransportStdio, Command: "x"}},
		func(mcp.ServerConfig) (mcp.Client, error) { return client, nil })
	if err := m.mcpRegistry.Connect(t.Context(), "gh"); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct {
		arguments string
		answer    rune // 0 when nothing may be asked
		calls     int
	}{
		{`{"title":"one"}`, 'n', 0},
		{`{"title":"one"}`, 'y', 1},
		{`{"title":"one"}`, 'a', 2}, // yes was for one call
		{`{ "title" : "one" }`, 0, 3},
		{`{"title":"two"}`, 'n', 3},
		{`{"title":"one","draft":false}`, 'n', 3},
	} {
		prov.steps = append(prov.steps, toolCallStep("mcp__gh__create", step.arguments), agentScriptStep{text: "ok"})
		driveAgentCommands(t, m, m.submit(fmt.Sprintf("request %d", i), nil))
		if asked := len(m.pendingCalls) > 0; asked != (step.answer != 0) {
			t.Fatalf("step %d: asked = %v (%s)", i, asked, m.errText)
		}
		if step.answer != 0 {
			_, cmd := m.updateToolApproval(key(step.answer))
			driveAgentCommands(t, m, cmd)
		}
		if len(client.calls) != step.calls {
			t.Fatalf("step %d: the server got %d calls, want %d", i, len(client.calls), step.calls)
		}
	}
}

// A run cannot earn a pass from an answer or evidence that has no end, and a
// tool call in such an answer does not run.
func TestIncompleteWorkNeverPasses(t *testing.T) {
	write := map[string]agentScriptStep{
		"native": toolCallStep(tools.ToolWriteFile, `{"path":"out.txt","content":"x"}`),
		"fenced": {text: "```tool write_file out.txt\nx\n```"},
	}
	run := func(t *testing.T, protocol string, steps ...agentScriptStep) (*Model, *scriptedAgentProvider) {
		t.Helper()
		m, prov := configureAgentTestModel(t, steps...)
		m.cfg.Agent.Verifier.Mode = config.VerifierModeDeterministic
		m.toolsOn, m.toolsNative, m.toolsAutoApprove = true, protocol == "native", true
		m.toolRunner = tools.NewRunner(t.TempDir(), 64)
		driveAgentCommands(t, m, m.startVerifiedRun("prepare the workspace", nil))
		return m, prov
	}
	written := func(m *Model) bool {
		_, err := os.Stat(filepath.Join(m.toolRunner.Root(), "out.txt"))
		return err == nil
	}
	for protocol, call := range write {
		for ending, change := range map[string]func(*agentScriptStep){
			"length":       func(s *agentScriptStep) { s.truncated = true },
			"stream error": func(s *agentScriptStep) { s.streamErr = errors.New("synthetic failure") },
		} {
			t.Run(protocol+" "+ending, func(t *testing.T) {
				call := call
				change(&call)
				var steps []agentScriptStep
				for range 40 {
					steps = append(steps, call)
				}
				m, prov := run(t, protocol, steps...)
				if written(m) {
					t.Error("a call from an unfinished answer ran")
				}
				if m.agentLoop.run.Status == agent.DecisionDone || m.agentRunActive() || len(prov.requests) > 20 {
					t.Errorf("status %s after %d requests", m.agentLoop.run.Status, len(prov.requests))
				}
			})
		}
		t.Run(protocol+" complete", func(t *testing.T) {
			m, _ := run(t, protocol, write[protocol], agentScriptStep{text: "Done."})
			if !written(m) || m.agentLoop.run.Status != agent.DecisionDone {
				t.Errorf("written %v, status %s (%s)", written(m), m.agentLoop.run.Status, m.agentLoop.run.StopReason)
			}
		})
	}
}

// Reading part of a file leaves the criterion open; reading it all closes it.
func TestPartOfAFileIsNotTheFile(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "report.txt"), strings.Repeat("line\n", 300))
	for name, tc := range map[string]struct {
		limit int
		want  agent.CriterionStatus
	}{"part": {100, agent.CriterionPending}, "all": {300, agent.CriterionSatisfied}} {
		t.Run(name, func(t *testing.T) {
			read := toolCallStep(tools.ToolReadFile, fmt.Sprintf(`{"path":"report.txt","offset":1,"limit":%d}`, tc.limit))
			steps := []agentScriptStep{read}
			for range 20 {
				steps = append(steps, agentScriptStep{text: "The report has been read in full."})
			}
			m, prov := configureAgentTestModel(t, steps...)
			m.cfg.Agent.Verifier.Mode = config.VerifierModeAdaptive
			prov.contractReplies = []string{`{"criteria":["Read the file report.txt"],"needs_user_input":false,"question":"","user_options":[]}`}
			m.toolsOn, m.toolsNative = true, true
			m.toolRunner = tools.NewRunner(root, 64)
			driveAgentCommands(t, m, m.startVerifiedRun("Read report.txt", nil))
			if got := m.agentLoop.run.Criteria[0].Status; got != tc.want {
				t.Errorf("criterion %s, want %s", got, tc.want)
			}
			if done := m.agentLoop.run.Status == agent.DecisionDone; done != (tc.want == agent.CriterionSatisfied) {
				t.Errorf("status %s", m.agentLoop.run.Status)
			}
		})
	}
}

// A search that could not see everything says so to the model and to the
// verifier, so "nothing found" cannot be taken for an answer.
func TestIncompleteSearchIsNamedToTheVerifier(t *testing.T) {
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user can read the directory anyway")
	}
	m, prov := configureAgentTestModel(t,
		toolCallStep(tools.ToolGrep, `{"pattern":"needle","path":"."}`),
		agentScriptStep{text: "There is no needle."},
		agentScriptStep{text: verifierJSON("passed", "checked", "", false, false)},
	)
	m.toolsOn, m.toolsNative = true, true
	m.toolRunner = tools.NewRunner(root, 64)
	driveAgentCommands(t, m, m.startVerifiedRun("Is there a needle?", nil))
	if len(prov.requests) != 4 {
		t.Fatalf("%d requests, want contract, two for the answer, and the verifier", len(prov.requests))
	}
	for name, req := range map[string]provider.ChatRequest{"model": prov.requests[2], "verifier": prov.requests[3]} {
		if text := graphRequestText(req); !strings.Contains(text, "unreadable") {
			t.Errorf("the %s is not told that the search was incomplete:\n%s", name, text)
		}
	}
}

// After a restart the lost results of reading steps are made again and reach
// their consumer; the finished write is not repeated.
func TestResumedGraphRebuildsLostInputs(t *testing.T) {
	dir := t.TempDir()
	m, _ := configureGraphTestModel(t,
		graphPlanStep(withAttempts(graphNodeJSON("a", "read", nil), 2), withAttempts(graphNodeJSON("b", "read", nil, "a"), 2),
			graphNodeJSON("w", "write", []string{tools.ToolWriteFile}), withAttempts(graphNodeJSON("z", "read", nil, "b"), 2)),
		answerStep("A-FIRST"), passStep(), answerStep("B-FIRST"), passStep(),
		writeStep("out.txt"), answerStep("WROTE"), passStep(),
		answerStep("Z"), passStep())
	m.cfg.Privacy.StorePrompts, m.cfg.Graph.Persist, m.cfg.Graph.Path = true, true, dir
	m.toolsAutoApprove = true
	m.configureGraph()
	driveAgentCommands(t, m, cmdGraph(m, "plan read write report"))
	snaps := driveCapturingCheckpoints(t, m, cmdGraph(m, "approve "+m.graph.digest()[:8]), dir)
	if len(snaps) != 5 || !m.graph.run.Summary().Complete {
		t.Fatalf("setup: %d checkpoints, %v", len(snaps), nodeStates(m))
	}
	id, root := m.graph.run.Graph().ID(), m.toolRunner.Root()
	writeFixture(t, filepath.Join(root, "out.txt"), "edited since")

	// The process stopped while z ran.
	m2, prov := configureGraphTestModel(t,
		answerStep("A-SECOND"), passStep(), answerStep("B-SECOND"), passStep(), answerStep("Z-SECOND"), passStep())
	m2.cfg.Privacy.StorePrompts, m2.cfg.Graph.Persist, m2.cfg.Graph.Path = true, true, snaps[3]
	m2.toolsAutoApprove = true
	m2.toolRunner = tools.NewRunner(root, 64)
	m2.configureGraph()
	driveAgentCommands(t, m2, cmdGraph(m2, "resume "+id))
	if m2.graph.phase != graphReview || len(prov.requests) != 0 {
		t.Fatalf("phase %s after %d requests: %s", m2.graph.phase, len(prov.requests), m2.errText)
	}
	before := m2.graph.digest()
	driveAgentCommands(t, m2, cmdGraph(m2, "approve deadbeef"))
	if len(prov.requests) != 0 {
		t.Fatal("a wrong digest resumed the graph")
	}
	driveAgentCommands(t, m2, cmdGraph(m2, "approve "+before[:8]))
	for id, state := range nodeStates(m2) {
		if state != taskgraph.StateSucceeded {
			t.Errorf("%s = %s (%s)", id, state, m2.graph.run.Status(id).Reason)
		}
	}
	for node, attempts := range map[string]int{"a": 2, "b": 2, "w": 1, "z": 2} {
		if got := m2.graph.run.Status(node).Attempts; got != attempts {
			t.Errorf("%s took %d attempts, want %d", node, got, attempts)
		}
	}
	if len(prov.requests) != 6 {
		t.Fatalf("%d requests, want an answer and a check for a, b and z", len(prov.requests))
	}
	if brief := lastUserContent(prov.requests[4]); !strings.Contains(brief, "B-SECOND") || strings.Contains(brief, "B-FIRST") {
		t.Errorf("z did not get the new result:\n%s", brief)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "out.txt")); string(data) != "edited since" {
		t.Errorf("the write was repeated: %q", data)
	}
}

// Nothing of a conversation or a provider survives a reload and a clear.
func TestReloadThenClearStartsFresh(t *testing.T) {
	m, old, client := reloadModel(t)
	m.submit("OLD-SENTINEL question", nil)
	oldGen := m.streamGen
	m.Update(streamEventMsg{gen: oldGen, ok: true, event: provider.ChatEvent{Type: provider.EventDelta, Delta: "OLD-SENTINEL answer"}})
	if reload(t, m, goodConfig); old.closed.Load() != 0 {
		t.Fatal("a provider in use was closed")
	}
	m.Update(streamEventMsg{gen: oldGen, ok: true, event: provider.ChatEvent{Type: provider.EventDone}})
	if reload(t, m, goodConfig); m.errText != "" || old.closed.Load() != 1 || client.closed.Load() != 1 {
		t.Fatalf("closed %d and %d times: %s", old.closed.Load(), client.closed.Load(), m.errText)
	}
	current := m.prov
	if reload(t, m, badConfig); m.prov != current || m.errText == "" {
		t.Fatal("a failed reload replaced the provider")
	}

	m.clearConversation()
	m.Update(streamEventMsg{gen: oldGen, ok: true, event: provider.ChatEvent{Type: provider.EventDelta, Delta: "OLD-SENTINEL late"}})
	if m.retryLast(); m.busy() {
		t.Error("the old question can be retried in the new conversation")
	}
	next := &scriptedAgentProvider{steps: []agentScriptStep{{text: "fresh"}}}
	m.prov = next
	driveAgentCommands(t, m, m.submit("new question", nil))
	if len(next.requests) != 1 || strings.Contains(graphRequestText(next.requests[0]), "OLD-SENTINEL") {
		t.Errorf("%d requests; the old conversation is in the new one: %+v", len(next.requests), next.requests)
	}
}
