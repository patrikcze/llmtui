package taskgraph

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// legacyPlanJSON is a plan in the shape every release up to v1.0.59 wrote.
// Its digest is what saved checkpoints and approvals carry, so a new
// optional field must leave it byte for byte unchanged.
const legacyPlanJSON = `{"version":1,"id":"g","goal":"review","nodes":[` +
	`{"id":"a","objective":"read a","effect":"read","tools":["read_file"],"outputs":[{"name":"out","type":"text"}],"criteria":["a is read"],"limits":{"model_requests":4,"tokens":1000,"tool_calls":4}},` +
	`{"id":"z","objective":"sum","depends_on":["a"],"effect":"read","inputs":["a/out"],"outputs":[{"name":"out","type":"text"}],"criteria":["summed"],"max_attempts":2,"limits":{"model_requests":4,"tokens":1000,"tool_calls":0},"timeout":"1m"}]}`

func TestLegacyPlanDigestIsUnchanged(t *testing.T) {
	g, err := Decode([]byte(legacyPlanJSON), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "7706ec90c31e59c68133fe5169ccbde821eaab97422dfdd3d19fb8f3a1637585"
	if g.Digest() != want {
		t.Fatalf("digest = %s, want %s", g.Digest(), want)
	}
}

func TestConditionalCriteriaAndRequiredReadsAreValidated(t *testing.T) {
	base := func() Node {
		n := node("a")
		n.Criteria = []string{"servers.csv is read in full", "if a row is malformed, it is named"}
		return n
	}
	ok := base()
	ok.ConditionalCriteria = []int{2}
	ok.RequiredReads = []string{"data/servers.csv", "./policy.txt"}
	if _, err := New(plan(ok), Limits{}); err != nil {
		t.Fatalf("valid node refused: %v", err)
	}
	for name, mutate := range map[string]func(*Node){
		"conditional zero":      func(n *Node) { n.ConditionalCriteria = []int{0} },
		"conditional too high":  func(n *Node) { n.ConditionalCriteria = []int{3} },
		"conditional repeated":  func(n *Node) { n.Criteria = append(n.Criteria, "x"); n.ConditionalCriteria = []int{2, 2} },
		"every one conditional": func(n *Node) { n.ConditionalCriteria = []int{1, 2} },
		"read empty":            func(n *Node) { n.RequiredReads = []string{" "} },
		"read absolute":         func(n *Node) { n.RequiredReads = []string{"/etc/passwd"} },
		"read windows absolute": func(n *Node) { n.RequiredReads = []string{`C:\x.txt`} },
		"read backslash":        func(n *Node) { n.RequiredReads = []string{`data\x.txt`} },
		"read escapes":          func(n *Node) { n.RequiredReads = []string{"../x.txt"} },
		"read escapes inside":   func(n *Node) { n.RequiredReads = []string{"a/../../x.txt"} },
		"read is the root":      func(n *Node) { n.RequiredReads = []string{"./"} },
		"read repeated":         func(n *Node) { n.RequiredReads = []string{"x.txt", "./x.txt"} },
		"read with nul":         func(n *Node) { n.RequiredReads = []string{"x\x00.txt"} },
		"too many reads":        func(n *Node) { n.RequiredReads = []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"} },
	} {
		t.Run(name, func(t *testing.T) {
			n := base()
			mutate(&n)
			if _, err := New(plan(n), Limits{}); err == nil {
				t.Fatal("invalid node accepted")
			}
		})
	}
}

func TestNewPlanFieldsAreCoveredByTheDigest(t *testing.T) {
	n := node("a")
	n.Criteria = []string{"read", "if empty, say so"}
	g1, err := New(plan(n), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	n.ConditionalCriteria = []int{2}
	g2, err := New(plan(n), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	n.RequiredReads = []string{"x.txt"}
	g3, err := New(plan(n), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if g1.Digest() == g2.Digest() || g2.Digest() == g3.Digest() {
		t.Fatal("marking a criterion conditional or a read required must change what is approved")
	}
	got, _ := g3.Node("a")
	got.RequiredReads[0], got.ConditionalCriteria[0] = "changed", 1
	if again, _ := g3.Node("a"); again.RequiredReads[0] != "x.txt" || again.ConditionalCriteria[0] != 2 {
		t.Fatal("a caller changed the approved plan through a returned node")
	}
}

// acceptanceNode has a mandatory criterion 1 and a conditional criterion 2.
func acceptanceNode(reads ...string) Node {
	n := node("a")
	n.Criteria = []string{"servers.csv is read in full", "if a row is malformed, it is named"}
	n.ConditionalCriteria = []int{2}
	n.RequiredReads = reads
	return n
}

func finishOne(t *testing.T, n Node, o Outcome) NodeStatus {
	t.Helper()
	r := mustRun(t, plan(n, node("z", "a")))
	a, err := r.Start("a", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if o.Used == (Usage{}) {
		o.Used = Usage{ModelRequests: 1, Tokens: 10}
	}
	if err := r.Finish(a, o, time.Now()); err != nil {
		t.Fatal(err)
	}
	return r.Status("a")
}

func assessed(statuses ...AssessmentStatus) []Assessment {
	out := make([]Assessment, len(statuses))
	for i, s := range statuses {
		out[i] = Assessment{Criterion: i + 1, Status: s, Note: "note " + string(s)}
	}
	return out
}

func TestGraphAcceptanceSemantics(t *testing.T) {
	sat := func(i ...int) map[int]string {
		m := map[int]string{}
		for _, k := range i {
			m[k] = "satisfied in agent run r"
		}
		return m
	}
	for _, tc := range []struct {
		name  string
		node  Node
		out   Outcome
		state State
		code  FailureCode
	}{
		{"all satisfied", acceptanceNode(), Outcome{Evidence: sat(0, 1), Assessments: assessed(AssessmentSatisfied, AssessmentSatisfied)}, StateSucceeded, ""},
		{"inapplicable conditional criterion", acceptanceNode(), Outcome{Evidence: sat(0), Assessments: assessed(AssessmentSatisfied, AssessmentNotApplicable)}, StateSucceeded, ""},
		{"inapplicable mandatory criterion", acceptanceNode(), Outcome{Evidence: sat(1), Assessments: assessed(AssessmentNotApplicable, AssessmentSatisfied)}, StateFailed, CodeMandatoryNotApplicable},
		{"every criterion inapplicable", acceptanceNode(), Outcome{Assessments: assessed(AssessmentNotApplicable, AssessmentNotApplicable)}, StateFailed, CodeMandatoryNotApplicable},
		{"failed conditional criterion", acceptanceNode(), Outcome{Evidence: sat(0), Assessments: assessed(AssessmentSatisfied, AssessmentFailed)}, StateFailed, CodeCriterionUnmet},
		{"conditional criterion with no assessment", acceptanceNode(), Outcome{Evidence: sat(0)}, StateFailed, CodeCriterionUnmet},
		{"pending mandatory criterion", acceptanceNode(), Outcome{Evidence: sat(1), Assessments: assessed(AssessmentPending, AssessmentSatisfied)}, StateFailed, CodeCriterionUnmet},
		{"required read delivered", acceptanceNode("servers.csv"), Outcome{Evidence: sat(0, 1), Assessments: assessed(AssessmentSatisfied, AssessmentSatisfied), Reads: []string{"servers.csv"}}, StateSucceeded, ""},
		{"required read missing", acceptanceNode("servers.csv"), Outcome{Evidence: sat(0, 1), Assessments: assessed(AssessmentSatisfied, AssessmentSatisfied)}, StateFailed, CodeRequiredReadMissing},
		{"another file is no substitute", acceptanceNode("servers.csv"), Outcome{Evidence: sat(0, 1), Assessments: assessed(AssessmentSatisfied, AssessmentSatisfied), Reads: []string{"servers.bak"}}, StateFailed, CodeRequiredReadMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.out.State = StateSucceeded
			st := finishOne(t, tc.node, tc.out)
			// A read node with attempts left is pending again after a failure.
			got := st.State
			if got == StatePending {
				got = StateFailed
			}
			if got != tc.state || st.Code != tc.code {
				t.Fatalf("state=%s code=%q reason=%q, want %s %q", st.State, st.Code, st.Reason, tc.state, tc.code)
			}
			if len(st.Assessments) != len(tc.out.Assessments) {
				t.Fatalf("assessments = %+v, want them kept for diagnosis", st.Assessments)
			}
		})
	}
}

func TestFailedNodeKeepsItsAssessmentsAndBlocksConsumers(t *testing.T) {
	n := acceptanceNode("servers.csv")
	n.MaxAttempts = 1
	st := finishOne(t, n, Outcome{
		State: StateFailed, Code: CodeRequiredSourceUnavailable,
		Reason:      `required read "servers.csv" is unavailable (not_found)`,
		Assessments: assessed(AssessmentNotApplicable, AssessmentNotApplicable),
	})
	if st.State != StateFailed || st.Code != CodeRequiredSourceUnavailable || len(st.Assessments) != 2 ||
		st.Assessments[0].Status != AssessmentNotApplicable {
		t.Fatalf("status = %+v", st)
	}
}

func TestAssessmentNotesAreBoundedAndRedacted(t *testing.T) {
	long := strings.Repeat("x", 4000)
	st := finishOne(t, acceptanceNode(), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e", 1: "e"},
		Assessments: []Assessment{
			{Criterion: 1, Status: AssessmentSatisfied, Note: "token sk-proj-abcdefghijklmnopqrstuvwxyz0123456789 " + long},
			{Criterion: 2, Status: AssessmentSatisfied},
			{Criterion: 9, Status: AssessmentSatisfied},
			{Criterion: 2, Status: "bogus"},
		}})
	if len(st.Assessments) != 2 {
		t.Fatalf("assessments = %+v, want only the valid ones", st.Assessments)
	}
	if note := st.Assessments[0].Note; len(note) > maxArtifactSummaryBytes || strings.Contains(note, "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Fatalf("note was not bounded and redacted: %d bytes", len(note))
	}
}

// checkpointAfter runs node a of plan(n, z) to o and snapshots the run.
func checkpointAfter(t *testing.T, n Node, o Outcome) *Checkpoint {
	t.Helper()
	g, err := New(plan(n, node("z", "a")), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(g, Options{Budget: Usage{ModelRequests: 20, Tokens: 10000, ToolCalls: 5}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a, err := r.Start("a", now)
	if err != nil {
		t.Fatal(err)
	}
	o.Used = Usage{ModelRequests: 1, Tokens: 10}
	if err := r.Finish(a, o, now); err != nil {
		t.Fatal(err)
	}
	return r.Snapshot("g1", "/w", "off", 1, now, now)
}

func restore(cp *Checkpoint) (*Run, error) {
	return RestoreRun(cp, RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off", Budget: Usage{ModelRequests: 20, Tokens: 10000, ToolCalls: 5}})
}

func roundTrip(t *testing.T, cp *Checkpoint) (*Checkpoint, error) {
	t.Helper()
	data, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	return decodeCheckpoint(data)
}

func TestCheckpointKeepsAcceptanceSemantics(t *testing.T) {
	t.Run("an accepted inapplicable conditional criterion survives a restart", func(t *testing.T) {
		cp := checkpointAfter(t, acceptanceNode("servers.csv"), Outcome{State: StateSucceeded,
			Evidence: map[int]string{0: "e"}, Assessments: assessed(AssessmentSatisfied, AssessmentNotApplicable), Reads: []string{"servers.csv"}})
		if cp.Version != CheckpointVersion || CheckpointVersion < 2 {
			t.Fatalf("saved version = %d, want the current version above 1", cp.Version)
		}
		decoded, err := roundTrip(t, cp)
		if err != nil {
			t.Fatal(err)
		}
		r, err := restore(decoded)
		if err != nil {
			t.Fatal(err)
		}
		if st := r.Status("a"); st.State != StateSucceeded || len(st.Assessments) != 2 || st.Assessments[1].Status != AssessmentNotApplicable {
			t.Fatalf("restored = %+v", st)
		}
	})
	t.Run("a failed node keeps its code and assessments", func(t *testing.T) {
		n := acceptanceNode()
		n.MaxAttempts = 1
		cp := checkpointAfter(t, n, Outcome{State: StateSucceeded, Assessments: assessed(AssessmentNotApplicable, AssessmentNotApplicable)})
		decoded, err := roundTrip(t, cp)
		if err != nil {
			t.Fatal(err)
		}
		r, err := restore(decoded)
		if err != nil {
			t.Fatal(err)
		}
		if st := r.Status("a"); st.State != StateFailed || st.Code != CodeMandatoryNotApplicable || len(st.Assessments) != 2 {
			t.Fatalf("restored = %+v", st)
		}
		if r.Status("z").State != StateBlocked {
			t.Fatalf("consumer = %s, want blocked", r.Status("z").State)
		}
	})
	forge := func(t *testing.T, n Node, st NodeStatus) error {
		cp := checkpointAfter(t, n, Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e", 1: "e"},
			Assessments: assessed(AssessmentSatisfied, AssessmentSatisfied), Reads: n.RequiredReads})
		saved := cp.Nodes["a"]
		saved.Evidence, saved.Assessments, saved.Reads = st.Evidence, st.Assessments, st.Reads
		cp.Nodes["a"] = saved
		_, err := restore(cp)
		return err
	}
	t.Run("a forged success on an inapplicable mandatory criterion is refused", func(t *testing.T) {
		err := forge(t, acceptanceNode(), NodeStatus{Evidence: map[int]string{1: "e"}, Assessments: assessed(AssessmentNotApplicable, AssessmentSatisfied)})
		if !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("err = %v, want a corrupt checkpoint", err)
		}
	})
	t.Run("a forged success without its required read is refused", func(t *testing.T) {
		err := forge(t, acceptanceNode("servers.csv"), NodeStatus{Evidence: map[int]string{0: "e", 1: "e"}})
		if !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("err = %v, want a corrupt checkpoint", err)
		}
	})
	t.Run("a forged inapplicable verdict needs the assessment, not just a missing entry", func(t *testing.T) {
		err := forge(t, acceptanceNode(), NodeStatus{Evidence: map[int]string{0: "e"}})
		if !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("err = %v, want a corrupt checkpoint", err)
		}
	})
}

func TestLegacyCheckpointRestoresUnchanged(t *testing.T) {
	// A version 1 checkpoint has no assessments: its successes were accepted
	// only with evidence for every criterion, which still holds.
	cp := checkpointAfter(t, node("a"), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e"}})
	cp.Version = 1
	decoded, err := roundTrip(t, cp)
	if err != nil {
		t.Fatalf("legacy checkpoint refused: %v", err)
	}
	r, err := restore(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status("a").State != StateSucceeded {
		t.Fatalf("a = %s", r.Status("a").State)
	}

	// Without evidence a legacy success is still corrupt, as before.
	cp = checkpointAfter(t, node("a"), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e"}})
	cp.Version = 1
	saved := cp.Nodes["a"]
	saved.Evidence = nil
	cp.Nodes["a"] = saved
	if _, err := restore(cp); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("err = %v", err)
	}

	// Version 1 never recorded verdicts, so one that claims to is forged.
	cp = checkpointAfter(t, acceptanceNode(), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e"},
		Assessments: assessed(AssessmentSatisfied, AssessmentNotApplicable)})
	cp.Version = 1
	if _, err := roundTrip(t, cp); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("err = %v, want a version 1 checkpoint with version 2 fields refused", err)
	}
	if _, err := restore(cp); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("restore err = %v", err)
	}

	// The same holds for a legacy plan whose node status alone claims them.
	cp = checkpointAfter(t, node("a"), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e"},
		Assessments: assessed(AssessmentSatisfied)})
	cp.Version = 1
	if _, err := restore(cp); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("restore err = %v, want version 2 node fields in a version 1 file refused", err)
	}
}

func TestCheckpointRedactsAssessmentNotes(t *testing.T) {
	cp := checkpointAfter(t, acceptanceNode(), Outcome{State: StateSucceeded, Evidence: map[int]string{0: "e", 1: "e"}})
	// A file on disk is untrusted: the note is planted after Finish.
	saved := cp.Nodes["a"]
	saved.Assessments = []Assessment{{Criterion: 1, Status: AssessmentSatisfied, Note: "key sk-proj-abcdefghijklmnopqrstuvwxyz0123456789"}}
	cp.Nodes["a"] = saved
	data, err := json.Marshal(sanitizeCheckpoint(*cp))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Fatal("a secret in an assessment note reached the checkpoint")
	}
}

func TestPlannerAsksForUnconditionalAcquisitionCriteria(t *testing.T) {
	for _, want := range []string{`"conditional_criteria"`, `"required_reads"`, "mandatory", "diagnostic, not success", "no other source may stand in"} {
		if !strings.Contains(plannerSystemPrompt, want) {
			t.Errorf("planner prompt lacks %q", want)
		}
	}
}
