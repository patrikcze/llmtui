package tui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tools"
)

const simpleContract = `{"criteria":["complete the requested task"],"needs_user_input":false,"question":"","user_options":[]}`

func TestAgentSendsALongRequestWhole(t *testing.T) {
	const question = "\nWhich clause ends the contract?"
	for _, size := range []int{16*1024 - 1, 16 * 1024, 16*1024 + 1, 40 * 1024} {
		m, prov := configureAgentTestModel(t,
			agentScriptStep{text: "Clause 7."},
			agentScriptStep{text: verifierJSON("passed", "answered", "", false, false)})
		m.cfg.Context.MaxContextTokens = 200000
		request := strings.Repeat("ž", (size-len(question))/2) + question
		driveAgentCommands(t, m, m.startVerifiedRun(request, nil))
		if len(prov.requests) != 3 {
			t.Fatalf("%d bytes: %d requests, error %q", size, len(prov.requests), m.errText)
		}
		contract, executor := prov.requests[0].Messages, prov.requests[1].Messages
		if !strings.Contains(contract[len(contract)-1].Content, "Which clause ends the contract?") {
			t.Errorf("%d bytes: the contract request lost the question", size)
		}
		if got := executor[len(executor)-1]; got.Role != provider.RoleUser || got.Content != request {
			t.Errorf("%d bytes: the executor got %d bytes", size, len(got.Content))
		}
	}
}

func TestClarificationsAddUp(t *testing.T) {
	first, second := provider.Image{MIME: "image/png", Data: []byte("one")}, provider.Image{MIME: "image/png", Data: []byte("two")}
	m, prov := configureAgentTestModel(t, agentScriptStep{text: "done"},
		agentScriptStep{text: verifierJSON("passed", "ok", "", false, false)},
		agentScriptStep{text: "done"}, agentScriptStep{text: verifierJSON("passed", "ok", "", false, false)})
	prov.contractReplies = []string{askingContract("Which language?"), askingContract("Which tone?"), simpleContract}
	submit := func(text string, images ...provider.Image) {
		t.Helper()
		m.input.SetValue(text)
		m.attachments = images
		driveAgentCommands(t, m, m.send())
	}
	submit("translate the picture", first)
	submit("into French")
	submit("formal tone", second, first) // first is attached already

	contract := prov.requests[2].Messages[1].Content
	for _, want := range []string{"translate the picture", "into French", "formal tone"} {
		if !strings.Contains(contract, want) {
			t.Errorf("the last contract request lost %q", want)
		}
	}
	executor := prov.requests[3].Messages
	last := executor[len(executor)-1]
	if last.Content != "translate the picture" || len(last.Images) != 2 || string(last.Images[0].Data) != "one" || string(last.Images[1].Data) != "two" {
		t.Errorf("the executor got %q with %d images", last.Content, len(last.Images))
	}
	if all := fmt.Sprint(executor); !strings.Contains(all, "into French") || !strings.Contains(all, "formal tone") {
		t.Error("the executor was not told the answers")
	}

	submit("something else")
	next := prov.requests[len(prov.requests)-2].Messages
	if got := next[len(next)-1]; got.Content != "something else" || len(got.Images) != 0 {
		t.Errorf("the next run got %q with %d images", got.Content, len(got.Images))
	}
}

func TestTooLongClarificationIsRefusedNotCut(t *testing.T) {
	m, prov := configureAgentTestModel(t)
	prov.contractReplies = []string{askingContract("Which language?")}
	driveAgentCommands(t, m, m.startVerifiedRun("translate", nil))
	driveAgentCommands(t, m, m.submit(strings.Repeat("x", 17*1024), nil))
	if len(prov.requests) != 1 || !m.agentNeedsUserInput() || !strings.Contains(m.errText, "clarifications") {
		t.Fatalf("%d requests, waiting %v, error %q", len(prov.requests), m.agentNeedsUserInput(), m.errText)
	}
}

func TestShortenedStoredRequestIsNotRunAsTheOriginal(t *testing.T) {
	m, prov := configureAgentTestModel(t)
	run := &agent.AgentRun{Version: agent.SchemaVersion, ID: "r1", Request: "a […] b", RequestShortened: true,
		Stage: agent.StageContract, Status: agent.DecisionNeedsUserInput, Limits: agent.DefaultLimits()}
	_, cmd := m.handleAgentResume(agentResumeMsg{run: run})
	driveAgentCommands(t, m, cmd)
	if len(prov.requests) != 0 || !strings.Contains(m.errText, "send it again") {
		t.Fatalf("%d requests, error %q", len(prov.requests), m.errText)
	}
}

// The setup before a run is work like any other: input waits in the queue, and
// Esc stops it.
func TestInputDuringContractSetupIsQueuedOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		finish func(m *Model, cmd tea.Cmd) tea.Cmd
		sent   bool // the queue goes on by itself
	}{
		"success": {func(_ *Model, cmd tea.Cmd) tea.Cmd { return cmd }, true},
		"failure": {func(m *Model, _ tea.Cmd) tea.Cmd {
			_, next := m.Update(agentContractMsg{runID: m.agentLoop.run.ID, gen: m.agentLoop.contractGen, err: errors.New("server gone")})
			return next
		}, true},
		"cancelled": {func(m *Model, _ tea.Cmd) tea.Cmd {
			_, next := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
			return next
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			pass := agentScriptStep{text: verifierJSON("passed", "ok", "", false, false)}
			m, prov := configureAgentTestModel(t, agentScriptStep{text: "a"}, pass, agentScriptStep{text: "b"}, pass)
			m.input.SetValue("first task")
			cmd := m.send()
			run := m.agentLoop.run
			if !m.busy() {
				t.Fatal("contract setup does not count as work")
			}
			queueType(m, "second task")
			if m.agentLoop.run != run || strings.Join(queueTexts(m), ",") != "second task" {
				t.Fatalf("run replaced %v, queue %v", m.agentLoop.run != run, queueTexts(m))
			}
			driveAgentCommands(t, m, tc.finish(m, cmd))
			if m.busy() {
				t.Fatal("still busy")
			}
			ran := 0
			for _, req := range prov.requests {
				if req.Messages[len(req.Messages)-1].Content == "second task" {
					ran++
				}
			}
			if tc.sent && (ran != 1 || len(m.queue.items) != 0) {
				t.Fatalf("the queued task ran %d times, queue %v", ran, queueTexts(m))
			}
			if !tc.sent {
				if ran != 0 || !m.queue.paused {
					t.Fatalf("the queue went on after a cancel (%d)", ran)
				}
				before := len(prov.requests)
				driveAgentCommands(t, m, cmd) // the old contract arrives late
				if m.agentLoop.run.Status != agent.DecisionCancelled || len(prov.requests) > before+1 {
					t.Fatalf("a late contract revived the run: %s", m.agentLoop.run.Status)
				}
			}
		})
	}
}

func TestEscAnswersAnApprovalBeforeAnythingElse(t *testing.T) {
	m, _ := configureAgentTestModel(t)
	m.toolsOn, m.toolRunner = true, tools.NewRunner(t.TempDir(), 64)
	m.startToolBatch([]tools.Call{{Tool: tools.ToolWriteFile, Path: "a.txt", Body: "x"}})
	m.agentLoop.contracting = true
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if len(m.pendingCalls) != 0 || !m.agentLoop.contracting {
		t.Fatalf("esc left %d approvals and contracting %v", len(m.pendingCalls), m.agentLoop.contracting)
	}
}

func TestCutOffReadCountsOnlyCompleteLines(t *testing.T) {
	root := t.TempDir()
	line := strings.Repeat("a", 399) + "\n"
	writeFixture(t, filepath.Join(root, "report.txt"), strings.Repeat(line, 500)) // over the 64 KB read limit
	writeFixture(t, filepath.Join(root, "one.txt"), strings.Repeat("a", 100*1024))
	var execution agent.ExecutionResult
	read := func(path string, offset, limit int) agent.ReadObservation {
		t.Helper()
		ob, ok := readObservationFromResult(boundedTestRead(t, root, fmt.Sprintf(`{"path":%q,"offset":%d,"limit":%d}`, path, offset, limit)))
		if ok {
			agent.AppendReadObservation(&execution, ob)
		}
		return ob
	}
	if first := read("report.txt", 1, 200); first.EndLine != 64*1024/400 {
		t.Fatalf("credited up to line %d; 64 KB hold %d complete lines", first.EndLine, 64*1024/400)
	}
	for offset := 201; offset < 500; offset += 90 { // leaves a gap, then overlaps
		read("report.txt", offset, 100)
	}
	if agent.ReadCoverageComplete("report.txt", execution.ReadObservations) {
		t.Fatal("the lines that were cut off count as read")
	}
	read("report.txt", 160, 50)
	if covered, _ := agent.ReadCoverage("report.txt", execution.ReadObservations); covered != 500 {
		t.Fatalf("the whole file was read, covered = %d", covered)
	}
	if ob := read("one.txt", 1, 5); ob.Target != "" {
		t.Fatalf("part of one long line was credited: %+v", ob)
	}
}

func TestSatisfiedCriteriaDoNotHideAFailedEnding(t *testing.T) {
	truncated := agent.ExecutionResult{Summary: "half an ans", Errors: []agent.RunError{{Kind: agent.ErrorTruncated, Message: "max_tokens"}}}
	for _, mode := range []string{config.VerifierModeAdaptive, config.VerifierModeDeterministic, config.VerifierModeAlways, config.VerifierModeOff} {
		plan := planAgentVerification(twoCriteriaResolvedRun(1), truncated, mode)
		switch mode {
		case config.VerifierModeAlways:
			if plan.Route != agentVerificationPlanSemantic {
				t.Errorf("%s: %+v", mode, plan)
			}
		case config.VerifierModeOff:
			// Off never judges, and must not claim that it did.
			if plan.Result.Confidence != 0 || !strings.Contains(plan.Result.Summary, "not verified") {
				t.Errorf("%s: %+v", mode, plan.Result)
			}
		default:
			if plan.Result.Verdict != agent.VerificationFailed || !plan.Result.Retryable || plan.GuardEligible {
				t.Errorf("%s: %+v", mode, plan.Result)
			}
		}
		complete := planAgentVerification(twoCriteriaResolvedRun(1), agent.ExecutionResult{Summary: "answer"}, mode)
		if complete.Route != agentVerificationPlanSynthetic || complete.Result.Verdict != agent.VerificationPassed || complete.Result.Confidence != 1 {
			t.Errorf("%s: a complete answer lost its fast pass: %+v", mode, complete)
		}
	}
}

func TestAlwaysTruncatedAnswerStopsAndNeverPasses(t *testing.T) {
	var steps []agentScriptStep
	for range 40 {
		steps = append(steps, agentScriptStep{text: "half an ans", truncated: true})
	}
	m, prov := configureAgentTestModel(t, steps...)
	m.cfg.Agent.Verifier.Mode = config.VerifierModeDeterministic
	driveAgentCommands(t, m, m.startVerifiedRun("explain it", nil))
	if m.agentLoop.run.Status == agent.DecisionDone || m.agentRunActive() || len(prov.requests) > 20 {
		t.Fatalf("status %s after %d requests", m.agentLoop.run.Status, len(prov.requests))
	}
}
