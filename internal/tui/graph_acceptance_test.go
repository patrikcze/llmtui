package tui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

// acceptNode is a plan node for the acceptance tests.
type acceptNode struct {
	id          string
	effect      string
	tools       []string
	criteria    []string
	conditional []int
	reads       []string
	deps        []string
	attempts    int
}

func (n acceptNode) json() string {
	inputs := make([]string, len(n.deps))
	for i, d := range n.deps {
		inputs[i] = d + "/out"
	}
	effect := n.effect
	if effect == "" {
		effect = "read"
	}
	spec := map[string]any{
		"id": n.id, "objective": "objective-" + n.id, "effect": effect, "tools": n.tools,
		"depends_on": n.deps, "inputs": inputs, "outputs": []map[string]string{{"name": "out", "type": "text"}},
		"criteria": n.criteria, "limits": map[string]int{"model_requests": 6, "tokens": 8000, "tool_calls": 6},
	}
	if len(n.conditional) > 0 {
		spec["conditional_criteria"] = n.conditional
	}
	if len(n.reads) > 0 {
		spec["required_reads"] = n.reads
	}
	if n.attempts > 0 {
		spec["max_attempts"] = n.attempts
	}
	data, err := json.Marshal(spec)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// verdict is a "passed" verifier reply that assesses criteria c1, c2, … in
// order with the given statuses.
func verdict(statuses ...string) agentScriptStep {
	updates := make([]string, len(statuses))
	for i, s := range statuses {
		updates[i] = `{"id":"c` + string(rune('1'+i)) + `","status":"` + s + `","note":"` + s + ` by the verifier"}`
	}
	return agentScriptStep{text: strings.Replace(verifierJSON("passed", "criteria assessed", "", false, false),
		`"criteria":[]`, `"criteria":[`+strings.Join(updates, ",")+`]`, 1)}
}

func readStep(path string) agentScriptStep {
	return agentScriptStep{toolCalls: []provider.ToolCall{{ID: "r-" + path, Name: tools.ToolReadFile, Arguments: `{"path":"` + path + `"}`}}}
}

func readRangeStep(path string, offset, limit int) agentScriptStep {
	args, _ := json.Marshal(map[string]any{"path": path, "offset": offset, "limit": limit})
	return agentScriptStep{toolCalls: []provider.ToolCall{{ID: "rr-" + path, Name: tools.ToolReadFile, Arguments: string(args)}}}
}

func writeWorkspaceFile(t *testing.T, m *Model, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.toolRunner.Root(), name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func wantNode(t *testing.T, m *Model, id string, state taskgraph.State, code taskgraph.FailureCode) taskgraph.NodeStatus {
	t.Helper()
	st := m.graph.run.Status(id)
	if st.State != state || st.Code != code {
		t.Fatalf("%s = %s code=%q (%s), want %s code=%q", id, st.State, st.Code, st.Reason, state, code)
	}
	return st
}

// The plan a fixed planner writes for the live negative test: A must read a
// missing servers.csv, B reads policy.txt and may skip a criterion that
// applies only if policy.txt is missing, C combines both.
func sourcesPlan() agentScriptStep {
	read := []string{tools.ToolReadFile}
	return graphPlanStep(
		acceptNode{id: "a", tools: read, reads: []string{"servers.csv"},
			criteria: []string{"servers.csv is read in full", "the server list is returned"}}.json(),
		acceptNode{id: "b", tools: read, reads: []string{"policy.txt"}, conditional: []int{3},
			criteria: []string{"policy.txt is read in full", "the policy is summarised", "if policy.txt is missing, that is reported"}}.json(),
		acceptNode{id: "c", deps: []string{"a", "b"}, criteria: []string{"servers are checked against the policy"}}.json(),
	)
}

func TestGraphMissingMandatorySourceFailsItsNodeOnly(t *testing.T) {
	m, _ := configureGraphTestModel(t, sourcesPlan(),
		readStep("servers.csv"), answerStep("servers.csv does not exist, so there is no server list."),
		verdict("not_applicable", "satisfied"),
		readStep("policy.txt"), answerStep("Policy: patch monthly."),
		verdict("satisfied", "satisfied", "not_applicable"),
	)
	writeWorkspaceFile(t, m, "policy.txt", "patch monthly\n")
	planAndApprove(t, m, "check servers against the policy")

	a := wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeRequiredSourceUnavailable)
	if !strings.Contains(a.Reason, "servers.csv") || len(a.Assessments) != 2 || a.Assessments[0].Status != taskgraph.AssessmentNotApplicable {
		t.Fatalf("a should keep its reason and assessments: %+v", a)
	}
	b := wantNode(t, m, "b", taskgraph.StateSucceeded, "")
	if len(b.Assessments) != 3 || b.Assessments[2].Status != taskgraph.AssessmentNotApplicable {
		t.Fatalf("b assessments = %+v", b.Assessments)
	}
	wantNode(t, m, "c", taskgraph.StateBlocked, "")
	if m.graph.run.Summary().Complete {
		t.Fatal("the graph cannot be complete")
	}
}

func TestGraphBothSourcesAvailableSucceeds(t *testing.T) {
	m, _ := configureGraphTestModel(t, sourcesPlan(),
		readStep("servers.csv"), answerStep("web01, web02"), verdict("satisfied", "satisfied"),
		readStep("policy.txt"), answerStep("Policy: patch monthly."), verdict("satisfied", "satisfied", "not_applicable"),
		answerStep("Both servers follow the policy."), verdict("satisfied"),
	)
	writeWorkspaceFile(t, m, "servers.csv", "web01\nweb02\n")
	writeWorkspaceFile(t, m, "policy.txt", "patch monthly\n")
	planAndApprove(t, m, "check servers against the policy")
	for _, id := range []string{"a", "b", "c"} {
		wantNode(t, m, id, taskgraph.StateSucceeded, "")
	}
	if !m.graph.run.Summary().Complete {
		t.Fatalf("summary = %+v", m.graph.run.Summary())
	}
}

// The verifier calling a mandatory criterion not applicable must not turn a
// node into a success, with or without a required read.
func TestGraphMandatoryCriterionJudgedNotApplicableFails(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(
			acceptNode{id: "a", criteria: []string{"the server inventory is collected", "the count is stated"}}.json(),
			acceptNode{id: "z", deps: []string{"a"}, criteria: []string{"summarised"}}.json()),
		answerStep("There is no inventory to collect."), verdict("not_applicable", "satisfied"),
	)
	planAndApprove(t, m, "inventory")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeMandatoryNotApplicable)
	wantNode(t, m, "z", taskgraph.StateBlocked, "")
}

func TestGraphAllCriteriaNotApplicableIsNotSuccess(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", criteria: []string{"x is found", "if x is large, it is split"}, conditional: []int{2}}.json()),
		answerStep("Nothing to do."), verdict("not_applicable", "not_applicable"),
	)
	planAndApprove(t, m, "find x")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeMandatoryNotApplicable)
}

func TestGraphInapplicableConditionalCriterionDoesNotFailANode(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", tools: []string{tools.ToolReadFile}, reads: []string{"notes.txt"}, conditional: []int{2},
			criteria: []string{"notes.txt is read in full", "if notes.txt is empty, that is said"}}.json()),
		readStep("notes.txt"), answerStep("notes.txt says hello."), verdict("satisfied", "not_applicable"),
	)
	planAndApprove(t, m, "read the notes")
	wantNode(t, m, "a", taskgraph.StateSucceeded, "")
}

// A failed read followed by a plausible, invented answer that a verifier
// accepts must not satisfy a required read.
func TestGraphFabricatedContentAfterAFailedReadIsNotAccepted(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(
			acceptNode{id: "a", tools: []string{tools.ToolReadFile}, reads: []string{"servers.csv"},
				criteria: []string{"servers.csv is read in full", "the server list is returned"}}.json(),
			acceptNode{id: "z", deps: []string{"a"}, criteria: []string{"summarised"}}.json()),
		readStep("servers.csv"), answerStep("servers.csv lists web01, web02 and db01."), verdict("satisfied", "satisfied"),
	)
	planAndApprove(t, m, "list servers")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeRequiredSourceUnavailable)
	wantNode(t, m, "z", taskgraph.StateBlocked, "")
}

// A read of only part of a required file is not the read.
func TestGraphPartialReadDoesNotSatisfyARequiredRead(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", tools: []string{tools.ToolReadFile}, reads: []string{"servers.csv"},
			criteria: []string{"servers.csv is read in full"}}.json()),
		readRangeStep("servers.csv", 1, 1), answerStep("web01"), verdict("satisfied"),
	)
	writeWorkspaceFile(t, m, "servers.csv", "web01\nweb02\nweb03\n")
	planAndApprove(t, m, "list servers")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeRequiredReadMissing)
}

func TestGraphMissingArtifactBlocksConsumers(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(
			acceptNode{id: "a", criteria: []string{"done"}}.json(),
			acceptNode{id: "b", criteria: []string{"done"}}.json(),
			acceptNode{id: "z", deps: []string{"a"}, criteria: []string{"summarised"}}.json()),
		answerStep(" "), verdict("satisfied"),
		answerStep("B"), verdict("satisfied"),
	)
	planAndApprove(t, m, "two parts")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeOutputMissing)
	wantNode(t, m, "b", taskgraph.StateSucceeded, "")
	wantNode(t, m, "z", taskgraph.StateBlocked, "")
}

// A write node's acceptance failure is final: its effect may have happened,
// so it is never run again.
func TestGraphRejectedWriteNodeIsNotReplayed(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "w", effect: "write", tools: []string{tools.ToolWriteFile}, attempts: 3,
			criteria: []string{"out.txt is written", "the content is the summary"}}.json()),
		writeStep("out.txt"), answerStep("wrote it"), verdict("satisfied", "not_applicable"),
	)
	m.toolsAutoApprove = true
	planAndApprove(t, m, "write the summary")
	st := wantNode(t, m, "w", taskgraph.StateFailed, taskgraph.CodeMandatoryNotApplicable)
	if st.Attempts != 1 {
		t.Fatalf("attempts = %d, want the write never repeated", st.Attempts)
	}
	writes := 0
	for _, req := range prov.requests {
		for _, msg := range req.Messages {
			for _, call := range msg.ToolCalls {
				if call.Name == tools.ToolWriteFile {
					writes++
				}
			}
		}
	}
	if writes > 1 {
		t.Fatalf("write_file reached the model %d times", writes)
	}
}

// The agent's run card says the run finished; graph status must say why the
// graph still did not accept it.
func TestGraphStatusExplainsLocalCompletionVersusAcceptance(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", criteria: []string{"the inventory is collected", "if empty, that is said"}, conditional: []int{2}}.json()),
		answerStep("No inventory."), verdict("not_applicable", "not_applicable"),
	)
	planAndApprove(t, m, "inventory")
	if !strings.Contains(m.notice, "agent run finished") || !strings.Contains(m.notice, "not accepted") {
		t.Fatalf("notice = %q, want it to say the run finished but the graph did not accept it", m.notice)
	}
	status := m.graphOverlay()
	for _, want := range []string{"mandatory", "not applicable", "conditional", "mandatory_criterion_not_applicable"} {
		if !strings.Contains(status, want) {
			t.Errorf("graph status lacks %q:\n%s", want, status)
		}
	}
}

func TestGraphNodeWithAnUnavailableRequiredSourceFailsInsteadOfWaiting(t *testing.T) {
	ask := strings.Replace(verifierJSON("blocked", "servers.csv is missing; where is it?", "", false, false),
		`"needs_user_input":false,"user_options":[]`, `"needs_user_input":true,"user_options":["look elsewhere","skip it"]`, 1)
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", tools: []string{tools.ToolReadFile}, reads: []string{"servers.csv"},
			criteria: []string{"servers.csv is read in full"}}.json()),
		readStep("servers.csv"), answerStep("servers.csv is missing."), agentScriptStep{text: ask},
	)
	planAndApprove(t, m, "list servers")
	wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeRequiredSourceUnavailable)
	if m.overlayOpen || m.picker.pickerKind != pickerNone || strings.Contains(m.errText, "agent needs user input") {
		t.Fatalf("a graph node opened an input prompt: overlay=%v picker=%v err=%q", m.overlayOpen, m.picker.pickerKind, m.errText)
	}
}

func TestGraphNodeNeedingInputNeverOpensAPicker(t *testing.T) {
	ask := strings.Replace(verifierJSON("blocked", "which region?", "", false, false),
		`"needs_user_input":false,"user_options":[]`, `"needs_user_input":true,"user_options":["eu","us"]`, 1)
	m, _ := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", criteria: []string{"a region is chosen"}}.json()),
		answerStep("which region?"), agentScriptStep{text: ask},
	)
	planAndApprove(t, m, "choose a region")
	wantNode(t, m, "a", taskgraph.StateWaitingForInput, "")
	if m.overlayOpen || m.picker.pickerKind != pickerNone || strings.Contains(m.errText, "agent needs user input") {
		t.Fatalf("picker opened for a graph node: overlay=%v kind=%v err=%q", m.overlayOpen, m.picker.pickerKind, m.errText)
	}
}

func TestGraphCheckpointKeepsAcceptanceVerdicts(t *testing.T) {
	m, _ := configureGraphTestModel(t, sourcesPlan(),
		readStep("servers.csv"), answerStep("servers.csv does not exist."), verdict("not_applicable", "satisfied"),
		readStep("policy.txt"), answerStep("Policy: patch monthly."), verdict("satisfied", "satisfied", "not_applicable"),
	)
	writeWorkspaceFile(t, m, "policy.txt", "patch monthly\n")
	m.cfg.Graph.Persist = true
	m.cfg.Graph.Path = filepath.Join(t.TempDir(), "graphs")
	m.cfg.Privacy.StorePrompts = true
	m.configureGraph()
	if m.graph.store == nil {
		t.Fatal("no checkpoint store")
	}
	planAndApprove(t, m, "check servers against the policy")
	cp, err := m.graph.store.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cp.Version != taskgraph.CheckpointVersion {
		t.Fatalf("checkpoint version = %d", cp.Version)
	}
	a, b := cp.Nodes["a"], cp.Nodes["b"]
	if a.Code != taskgraph.CodeRequiredSourceUnavailable || len(a.Assessments) != 2 || b.State != taskgraph.StateSucceeded ||
		len(b.Assessments) != 3 || len(b.Reads) != 1 || b.Reads[0] != "policy.txt" {
		t.Fatalf("checkpoint a=%+v b=%+v", a, b)
	}
}

func TestGraphRefusesRequiredReadsWithoutReadFile(t *testing.T) {
	m, _ := configureGraphTestModel(t, graphPlanStep(
		acceptNode{id: "a", reads: []string{"servers.csv"}, criteria: []string{"servers.csv is read in full"}}.json()))
	driveAgentCommands(t, m, cmdGraph(m, "plan list servers"))
	if m.graph.phase == graphReview || !strings.Contains(m.errText, "required reads") {
		t.Fatalf("phase=%s err=%q, want the plan refused", m.graph.phase, m.errText)
	}
}

// Another attempt cannot make a missing required file appear, so a node
// that failed for that reason is not run again even with attempts left.
func TestGraphUnavailableRequiredSourceIsNotRetried(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(acceptNode{id: "a", tools: []string{tools.ToolReadFile}, reads: []string{"servers.csv"}, attempts: 2,
			criteria: []string{"servers.csv is read in full"}}.json()),
		readStep("servers.csv"), answerStep("servers.csv is missing."), verdict("not_applicable"),
		readStep("servers.csv"), answerStep("still missing"), verdict("not_applicable"),
	)
	planAndApprove(t, m, "list servers")
	st := wantNode(t, m, "a", taskgraph.StateFailed, taskgraph.CodeRequiredSourceUnavailable)
	if st.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", st.Attempts)
	}
	briefs := 0
	for _, req := range prov.requests {
		if strings.HasPrefix(lastUserContent(req), "[task graph node a ") && len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == provider.RoleUser {
			briefs++
		}
	}
	if briefs != 1 {
		t.Fatalf("node a was dispatched %d times", briefs)
	}
}

func TestGraphNoticeOmitsANodeAcceptedOnRetry(t *testing.T) {
	m, _ := configureGraphTestModel(t,
		graphPlanStep(
			acceptNode{id: "a", criteria: []string{"the inventory is collected"}, attempts: 2}.json(),
			acceptNode{id: "b", criteria: []string{"done"}}.json()),
		answerStep("none"), verdict("not_applicable"),
		answerStep("web01"), verdict("satisfied"),
		answerStep(" "), verdict("satisfied"),
	)
	planAndApprove(t, m, "inventory")
	wantNode(t, m, "a", taskgraph.StateSucceeded, "")
	wantNode(t, m, "b", taskgraph.StateFailed, taskgraph.CodeOutputMissing)
	if strings.Contains(m.notice, "not accepted: a") || !strings.Contains(m.notice, "not accepted: b") {
		t.Fatalf("notice names a node that was accepted on retry: %q", m.notice)
	}
}
