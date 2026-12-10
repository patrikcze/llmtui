package tui

import (
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

// regionCounts tallies status per region from "server,region,status" lines.
// It is the test's own trusted computation, not something llmtui does.
func regionCounts(t *testing.T, files ...string) map[string]map[string]int {
	t.Helper()
	out := map[string]map[string]int{}
	for _, f := range files {
		for _, line := range strings.Split(strings.TrimSpace(f), "\n")[1:] {
			cols := strings.Split(line, ",")
			if len(cols) != 3 {
				t.Fatalf("bad fixture line %q", line)
			}
			if out[cols[1]] == nil {
				out[cols[1]] = map[string]int{}
			}
			out[cols[1]][cols[2]]++
		}
	}
	return out
}

// TestGraphSemanticVerifierAcceptsAWrongAggregation records a known limit,
// seen live after a SIGKILL-and-resume run: a synthesis node miscounted EMEA
// (1 healthy instead of 2) and the semantic verifier still judged every
// criterion satisfied, so the graph accepted the report.
//
// Nothing in llmtui checks the numbers: the only mechanical proofs are exact
// reads and declared outputs. This test asserts today's behaviour so the gap
// stays visible. When deterministic assertions exist, a plan that declares
// the expected counts must make node z fail, and this test must be inverted.
func TestGraphSemanticVerifierAcceptsAWrongAggregation(t *testing.T) {
	const (
		emea = "server,region,status\nsrv01,EMEA,healthy\nsrv02,EMEA,critical\nsrv06,EMEA,healthy\n"
		nam  = "server,region,status\nsrv03,NAM,healthy\nsrv05,NAM,critical\n"
		apac = "server,region,status\nsrv04,APAC,warning\n"
		// The live model's report: EMEA healthy is 1, the source says 2.
		report = "EMEA: 1 healthy, 1 critical, 0 warning\nNAM: 1 healthy, 1 critical, 0 warning\nAPAC: 0 healthy, 0 critical, 1 warning"
	)
	want := regionCounts(t, emea, nam, apac)
	if want["EMEA"]["healthy"] != 2 || !strings.Contains(report, "EMEA: 1 healthy") {
		t.Fatal("fixture no longer shows the miscount")
	}

	read := []string{tools.ToolReadFile}
	criteria := func(name string) []string {
		return []string{name + " is read in full", "each server's status is listed"}
	}
	m, _ := configureGraphTestModel(t,
		graphPlanStep(
			acceptNode{id: "apac", tools: read, reads: []string{"apac.csv"}, criteria: criteria("apac.csv")}.json(),
			acceptNode{id: "emea", tools: read, reads: []string{"emea.csv"}, criteria: criteria("emea.csv")}.json(),
			acceptNode{id: "nam", tools: read, reads: []string{"nam.csv"}, criteria: criteria("nam.csv")}.json(),
			acceptNode{id: "z", deps: []string{"apac", "emea", "nam"}, criteria: []string{
				"every region is reported", "healthy, critical and warning are counted per region",
				"the counts match the region results", "the report is a short table"}}.json()),
		readStep("apac.csv"), answerStep("srv04 warning"), verdict("satisfied", "satisfied"),
		readStep("emea.csv"), answerStep("srv01 healthy, srv02 critical, srv06 healthy"), verdict("satisfied", "satisfied"),
		readStep("nam.csv"), answerStep("srv03 healthy, srv05 critical"), verdict("satisfied", "satisfied"),
		answerStep(report), verdict("satisfied", "satisfied", "satisfied", "satisfied"),
	)
	writeWorkspaceFile(t, m, "emea.csv", emea)
	writeWorkspaceFile(t, m, "nam.csv", nam)
	writeWorkspaceFile(t, m, "apac.csv", apac)
	planAndApprove(t, m, "count server health per region")

	for _, id := range []string{"apac", "emea", "nam", "z"} {
		wantNode(t, m, id, taskgraph.StateSucceeded, "")
	}
	if got := m.graph.bodies["z/out"]; !strings.Contains(got, "EMEA: 1 healthy") {
		t.Fatalf("accepted report = %q", got)
	}
	// Known limitation: the wrong count was accepted.
	if !m.graph.run.Summary().Complete {
		t.Fatal("expected today's false acceptance; if this now fails, deterministic checks landed: invert this test")
	}
}
