package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tools"
)

func journaledModel(t *testing.T, root string) *Model {
	t.Helper()
	m := newTestModel(t)
	m.resize(120, 40)
	m.toolsOn = true
	m.toolRunner = tools.NewRunner(root, 64)
	m.configureOperationLog()
	if m.operationLog == nil || m.operationLogErr != nil {
		t.Fatalf("no operation log: %v", m.operationLogErr)
	}
	return m
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lastToolText(m *Model) string {
	return m.session.Messages[len(m.session.Messages)-1].Content
}

// The same check asked for twice must look at the workspace twice, whether or
// not the provider numbers its calls, and even when it reuses a number.
func TestRepeatedCommandReportsTheCurrentState(t *testing.T) {
	native := func(m *Model) tea.Cmd {
		m.thinking = true
		_, cmd := m.handleStreamEvent(streamEventMsg{event: provider.ChatEvent{
			Type:      provider.EventDone,
			ToolCalls: []provider.ToolCall{{ID: "call_1", Name: tools.ToolRunCommand, Arguments: `{"command":"cat state.txt"}`}},
		}, ok: true, gen: m.streamGen})
		return cmd
	}
	fenced := func(m *Model) tea.Cmd {
		m.thinking = true
		m.streamBuf.WriteString("```tool run_command\ncat state.txt\n```")
		_, cmd := m.handleStreamEvent(streamEventMsg{event: provider.ChatEvent{Type: provider.EventDone}, ok: true, gen: m.streamGen})
		return cmd
	}
	for name, reply := range map[string]func(*Model) tea.Cmd{"native": native, "fenced": fenced} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			state := filepath.Join(root, "state.txt")
			m := journaledModel(t, root)
			for _, content := range []string{"passing", "failing", "passing"} {
				writeFixture(t, state, content)
				m.resetTurn(m.cfg.Tools.NoProgress.Threshold, root)
				m.session.AddUser("check")
				finishToolBatch(t, m, reply(m))
				if got := lastToolText(m); !strings.Contains(got, content) {
					t.Fatalf("with %q in the workspace the model was told %q", content, got)
				}
			}
		})
	}
}

func TestTwoIdenticalCallsInOneReplyBothRun(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "state.txt"), "present")
	m := journaledModel(t, root)
	call := tools.Call{Tool: tools.ToolRunCommand, Body: "cat state.txt"}
	calls := []tools.Call{call, call}
	m.bindInvocations(calls)
	plan := newToolBatchPlan(calls)
	msg := runPlannedToolBatch(t.Context(), m.toolRunner, nil, plan, operationGuard{log: m.operationLog})().(mcpToolResultsMsg)
	for i, r := range msg.results {
		if !strings.Contains(r.Output, "present") {
			t.Errorf("result %d = %q, want the command's own output", i, r.Output)
		}
	}
}

// A duplicate is not a result: it may not count as work done or as evidence.
func TestDuplicateDeliveryIsNotEvidence(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "out.txt")
	m := journaledModel(t, root)
	calls := []tools.Call{{ID: "call_1", Tool: tools.ToolWriteFile, Path: "out.txt", Body: "from the model\n"}}
	m.bindInvocations(calls)
	run := func() mcpToolResultsMsg {
		return runPlannedToolBatch(t.Context(), m.toolRunner, nil, newToolBatchPlan(calls), operationGuard{log: m.operationLog})().(mcpToolResultsMsg)
	}
	if first := run(); first.results[0].Err != nil {
		t.Fatal(first.results[0].Err)
	}
	writeFixture(t, target, "edited by the user\n")
	msg := run()
	if data, _ := os.ReadFile(target); string(data) != "edited by the user\n" {
		t.Fatalf("the second delivery wrote %q", data)
	}
	if msg.statuses[0] != agent.ActionBlocked || len(msg.observed) != 0 {
		t.Errorf("status = %v with %d observed results, want blocked and none", msg.statuses[0], len(msg.observed))
	}
}

func TestResumedSessionExecutesADistinctWriteWithAReusedID(t *testing.T) {
	root := t.TempDir()
	first := journaledModel(t, root)
	write := func(m *Model, body string) {
		t.Helper()
		calls := []tools.Call{{ID: "call_1", Tool: tools.ToolWriteFile, Path: "out.txt", Body: body}}
		if cmd := m.startToolBatch(calls); cmd != nil {
			t.Fatal("the write ran without approval")
		}
		_, cmd := m.updateToolApproval(tea.KeyPressMsg{Code: 'y', Text: "y"})
		finishToolBatch(t, m, cmd)
	}
	write(first, "one\n")

	resumed := newTestModel(t)
	resumed.cfg.Chat.HistoryDir = first.cfg.Chat.HistoryDir
	resumed.sessionName = first.sessionName
	resumed.toolsOn, resumed.toolRunner = true, tools.NewRunner(root, 64)
	resumed.configureOperationLog()
	write(resumed, "two\n")
	if data, _ := os.ReadFile(filepath.Join(root, "out.txt")); string(data) != "two\n" {
		t.Fatalf("out.txt = %q, want the second write", data)
	}
}

func TestInterruptedOperationIsRepeatedOnlyAfterApproval(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "state.txt"), "present")
	call := tools.Call{Tool: tools.ToolRunCommand, Body: "cat state.txt"}
	setup := func(t *testing.T) *Model {
		m := journaledModel(t, root)
		m.toolsAutoApprove = true // must not cover this
		lost := call
		lost.Invocation = "earlier/1/0"
		if _, err := m.operationLog.Begin(lost); err != nil {
			t.Fatal(err)
		}
		if cmd := m.startToolBatch([]tools.Call{call}); cmd != nil || len(m.pendingCalls) != 1 {
			t.Fatal("an operation that may already have happened did not ask")
		}
		if !strings.Contains(m.renderApprovalPrompt(), "may already have taken effect") {
			t.Error("the prompt does not say why it asks")
		}
		return m
	}
	t.Run("approved", func(t *testing.T) {
		m := setup(t)
		_, cmd := m.updateToolApproval(tea.KeyPressMsg{Code: 'y', Text: "y"})
		finishToolBatch(t, m, cmd)
		if !strings.Contains(lastToolText(m), "present") {
			t.Fatalf("the approved repeat did not run: %q", lastToolText(m))
		}
		if m.operationLog.Unresolved(call) {
			t.Error("the operation still counts as unresolved")
		}
	})
	t.Run("denied", func(t *testing.T) {
		m := setup(t)
		m.updateToolApproval(tea.KeyPressMsg{Code: 'n', Text: "n"})
		if strings.Contains(lastToolText(m), "present") || !m.operationLog.Unresolved(call) {
			t.Fatal("a denied repeat ran or was marked resolved")
		}
	})
	t.Run("unapproved", func(t *testing.T) {
		m := setup(t)
		c := call
		c.Invocation = "other/1/0"
		ran := false
		result := executeDurableCall(c, operationGuard{log: m.operationLog}, func() tools.Result {
			ran = true
			return tools.Result{Call: c}
		})
		if ran || result.Err == nil {
			t.Fatal("the journal let an unconfirmed repeat through")
		}
	})
}
