package taskgraph

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var limits = Usage{ModelRequests: 4, Tokens: 1000, ToolCalls: 4}

func node(id string, deps ...string) Node {
	return Node{ID: id, Objective: "do " + id, DependsOn: deps, Effect: EffectRead, Criteria: []string{"done"}, Limits: limits}
}

func plan(nodes ...Node) Spec {
	return Spec{Version: SchemaVersion, ID: "g", Goal: "review the code", Nodes: nodes}
}

func diamond() Spec {
	return plan(node("sum", "b", "a"), node("b", "root"), node("a", "root"), node("root"))
}

func mustRun(t *testing.T, spec Spec) *Run {
	t.Helper()
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(g, Options{Budget: Usage{ModelRequests: 100, Tokens: 100000, ToolCalls: 100}, ApprovedDigest: g.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func passed() Outcome {
	return Outcome{State: StateSucceeded, Evidence: map[int]string{0: "ev-1"}, Used: Usage{ModelRequests: 1, Tokens: 10}}
}

type scripted struct {
	calls []string
	reply func(Node, int) Outcome
}

func (s *scripted) Execute(_ context.Context, n Node, a Attempt, _ []Artifact) Outcome {
	s.calls = append(s.calls, n.ID)
	return s.reply(n, a.Number)
}

func TestOrderIsStable(t *testing.T) {
	g, err := New(diamond(), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"root", "a", "b", "sum"}; !slices.Equal(g.Order(), want) {
		t.Fatalf("order = %v, want %v", g.Order(), want)
	}
}

func TestNewRejects(t *testing.T) {
	mutate := func(f func(*Spec)) Spec {
		s := diamond()
		f(&s)
		return s
	}
	var chain []Node
	for i := range 9 {
		id := string(rune('a' + i))
		if i == 0 {
			chain = append(chain, node(id))
		} else {
			chain = append(chain, node(id, string(rune('a'+i-1))))
		}
	}
	for name, spec := range map[string]Spec{
		"future version":     mutate(func(s *Spec) { s.Version = 2 }),
		"no nodes":           plan(),
		"duplicate id":       plan(node("a"), node("a")),
		"missing dependency": plan(node("a", "ghost")),
		"self dependency":    plan(node("a", "a")),
		"repeated edge":      plan(node("a"), node("b", "a", "a")),
		"cycle":              plan(node("a", "b"), node("b", "a")),
		"too deep":           plan(chain...),
		"bad id":             plan(node("../a")),
		"unknown effect":     mutate(func(s *Spec) { s.Nodes[0].Effect = "" }),
		"no criteria":        mutate(func(s *Spec) { s.Nodes[0].Criteria = nil }),
		"no limits":          mutate(func(s *Spec) { s.Nodes[0].Limits = Usage{} }),
		"unbounded retries":  mutate(func(s *Spec) { s.Nodes[0].MaxAttempts = 100 }),
		"oversize objective": mutate(func(s *Spec) { s.Nodes[0].Objective = strings.Repeat("x", 4096) }),
		"undeclared input":   mutate(func(s *Spec) { s.Nodes[0].Inputs = []string{"a/report"} }),
		"input from non-dependency": mutate(func(s *Spec) {
			s.Nodes[3].Outputs = []Output{{Name: "map", Type: "text"}}
			s.Nodes[0].Inputs = []string{"root/map"}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := New(spec, Limits{}); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("err = %v, want ErrInvalidPlan", err)
			}
		})
	}
}

func TestDecodeRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	raw, err := json.Marshal(diamond())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(raw, Limits{}); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"approval field": strings.Replace(string(raw), `"version":1`, `"version":1,"approved":true`, 1),
		"state field":    strings.Replace(string(raw), `"effect":"read"`, `"effect":"read","state":"succeeded"`, 1),
		"trailing":       string(raw) + `{}`,
		"oversize":       strings.Repeat(" ", DefaultLimits().Bytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode([]byte(data), Limits{}); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("err = %v, want ErrInvalidPlan", err)
			}
		})
	}
}

func TestPlanCannotWidenCapabilitiesOrApproveItself(t *testing.T) {
	spec := plan(node("a"))
	spec.Nodes[0].Tools = []string{"run_command"}
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRun(g, Options{AllowedTools: []string{"read_file"}}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v, want ErrNotAllowed", err)
	}

	spec.Nodes[0].Effect = EffectWrite
	writing, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRun(writing, Options{AllowedTools: []string{"run_command"}, ApprovedDigest: g.Digest()}); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("an approval for a different plan was accepted: %v", err)
	}
}

// The effect label is the plan's own claim. A node calling itself "read"
// while naming a tool the caller does not know to be read-only must not skip
// approval or become retryable.
func TestReadLabelCannotHideAMutatingTool(t *testing.T) {
	spec := plan(node("a"))
	spec.Nodes[0].Tools = []string{"run_command"}
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewRun(g, Options{AllowedTools: []string{"read_file", "run_command"}, ApprovedDigest: g.Digest()})
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v, want ErrNotAllowed", err)
	}
}

func TestSerialDiamondCompletes(t *testing.T) {
	r := mustRun(t, diamond())
	ex := &scripted{reply: func(Node, int) Outcome { return passed() }}
	s := r.Execute(context.Background(), ex)
	if !s.Complete || !slices.Equal(ex.calls, []string{"root", "a", "b", "sum"}) {
		t.Fatalf("summary = %+v, calls = %v", s, ex.calls)
	}
}

func TestSuccessNeedsProof(t *testing.T) {
	spec := plan(node("a"))
	spec.Nodes[0].Criteria = []string{"one", "two"}
	spec.Nodes[0].Outputs = []Output{{Name: "report", Type: "text"}}
	report := Artifact{Name: "report", Type: "text", Ref: "res_1", Digest: "d"}
	full := map[int]string{0: "e1", 1: "e2"}
	for name, o := range map[string]Outcome{
		"claim only":          {State: StateSucceeded, Reason: "status: succeeded"},
		"one criterion":       {State: StateSucceeded, Evidence: map[int]string{0: "e1"}, Artifacts: []Artifact{report}},
		"no artifact":         {State: StateSucceeded, Evidence: full},
		"wrong artifact type": {State: StateSucceeded, Evidence: full, Artifacts: []Artifact{{Name: "report", Type: "json", Ref: "r", Digest: "d"}}},
		"over node limits":    {State: StateSucceeded, Evidence: full, Artifacts: []Artifact{report}, Used: Usage{Tokens: 5000}},
		"unknown state":       {State: "done", Evidence: full, Artifacts: []Artifact{report}},
	} {
		t.Run(name, func(t *testing.T) {
			r := mustRun(t, spec)
			if s := r.Execute(context.Background(), &scripted{reply: func(Node, int) Outcome { return o }}); s.Complete {
				t.Fatalf("completed without proof: %+v", r.Status("a"))
			}
		})
	}
}

func TestRetryOnlyReadNodes(t *testing.T) {
	for effect, want := range map[Effect]int{EffectRead: 3, EffectWrite: 1, EffectExternal: 1} {
		spec := plan(node("a"))
		spec.Nodes[0].Effect, spec.Nodes[0].MaxAttempts = effect, 3
		ex := &scripted{reply: func(Node, int) Outcome { return Outcome{State: StateFailed} }}
		mustRun(t, spec).Execute(context.Background(), ex)
		if len(ex.calls) != want {
			t.Errorf("%s: %d attempts, want %d", effect, len(ex.calls), want)
		}
	}
}

func TestUnavailableVerificationDoesNotRerunTheNode(t *testing.T) {
	spec := plan(node("a"))
	spec.Nodes[0].MaxAttempts = 3
	r := mustRun(t, spec)
	ex := &scripted{reply: func(Node, int) Outcome { return Outcome{State: StateVerificationUnavailable} }}
	if s := r.Execute(context.Background(), ex); s.Complete || len(ex.calls) != 1 || r.Status("a").State != StateVerificationUnavailable {
		t.Fatalf("summary = %+v, calls = %v", s, ex.calls)
	}
}

func TestFailureBlocksConsumersOnly(t *testing.T) {
	optional := node("lint", "root")
	optional.Optional = true
	r := mustRun(t, plan(node("root"), optional, node("a", "root"), node("b", "root"), node("sum", "a", "b")))
	s := r.Execute(context.Background(), &scripted{reply: func(n Node, _ int) Outcome {
		if n.ID == "a" || n.ID == "lint" {
			return Outcome{State: StateFailed}
		}
		return passed()
	}})
	if s.Complete || !slices.Equal(s.Unfinished, []string{"a", "sum"}) || !slices.Equal(s.OptionalUnfinished, []string{"lint"}) {
		t.Fatalf("summary = %+v", s)
	}
	if got := r.Status("sum").State; got != StateBlocked {
		t.Fatalf("sum = %s, want blocked", got)
	}
	if got := r.Status("b").State; got != StateSucceeded {
		t.Fatalf("independent node = %s, want succeeded", got)
	}
}

func TestBudgetIsReservedBeforeDispatch(t *testing.T) {
	g, err := New(plan(node("a"), node("b")), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(g, Options{Budget: Usage{ModelRequests: 4, Tokens: 1000, ToolCalls: 4}})
	if err != nil {
		t.Fatal(err)
	}
	ex := &scripted{reply: func(Node, int) Outcome { return passed() }}
	s := r.Execute(context.Background(), ex)
	if s.Complete || !slices.Equal(ex.calls, []string{"a"}) || r.Status("b").State != StateBudgetExhausted {
		t.Fatalf("summary = %+v, calls = %v, b = %+v", s, ex.calls, r.Status("b"))
	}
}

func TestStaleAndLateAttempts(t *testing.T) {
	spec := plan(node("a"))
	spec.Nodes[0].Timeout = "1s"
	r := mustRun(t, spec)
	now := time.Unix(1000, 0)
	a, err := r.Start("a", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start("a", now); !errors.Is(err, ErrNotReady) {
		t.Fatalf("second concurrent start: %v", err)
	}
	stale := a
	stale.Generation--
	if err := r.Finish(stale, passed(), now); !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("stale finish: %v", err)
	}
	if err := r.Finish(a, passed(), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := r.Status("a").State; got != StateBudgetExhausted {
		t.Fatalf("late success = %s", got)
	}
	if err := r.Finish(a, passed(), now); !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("replayed finish: %v", err)
	}
}

func TestCancel(t *testing.T) {
	writing := node("w")
	writing.Effect = EffectWrite
	r := mustRun(t, plan(writing, node("z", "w")))
	a, err := r.Start("w", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	r.Cancel("stop")
	if err := r.Finish(a, passed(), time.Unix(0, 0)); !errors.Is(err, ErrStaleAttempt) {
		t.Fatalf("finish after cancel: %v", err)
	}
	if got := r.Status("w").State; got != StateInterrupted {
		t.Fatalf("running write = %s, want interrupted", got)
	}
	if s := r.Summary(); s.Complete || !s.Cancelled || r.Status("z").State != StateCancelled || len(r.Ready()) != 0 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestInvalidate(t *testing.T) {
	read := node("read")
	read.MaxAttempts = 2
	write := node("write", "read")
	write.Effect = EffectWrite
	sum := node("sum", "write")
	sum.MaxAttempts = 2
	r := mustRun(t, plan(read, write, sum, node("other")))
	ex := &scripted{reply: func(Node, int) Outcome { return passed() }}
	if !r.Execute(context.Background(), ex).Complete {
		t.Fatal("setup did not complete")
	}
	if err := r.Invalidate("read", "file changed"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]State{"read": StatePending, "write": StateBlocked, "sum": StateBlocked, "other": StateSucceeded} {
		if got := r.Status(id).State; got != want {
			t.Errorf("%s = %s, want %s", id, got, want)
		}
	}
	ex.calls = nil
	if s := r.Execute(context.Background(), ex); s.Complete || !slices.Equal(ex.calls, []string{"read"}) {
		t.Fatalf("a mutating node was replayed or completion claimed: %+v %v", s, ex.calls)
	}
}

func TestInputsAreOnlyDeclaredArtifacts(t *testing.T) {
	src := node("src")
	src.Outputs = []Output{{Name: "report", Type: "text"}}
	dst := node("dst", "src")
	dst.Inputs = []string{"src/report"}
	r := mustRun(t, plan(src, dst))
	got := map[string][]Artifact{}
	r.Execute(context.Background(), executorFunc(func(n Node, inputs []Artifact) Outcome {
		got[n.ID] = inputs
		o := passed()
		o.Artifacts = []Artifact{
			{Name: "report", Type: "text", Ref: "res_1", Digest: "d"},
			{Name: "scratch", Type: "text", Ref: "res_2", Digest: "d"},
		}
		return o
	}))
	if len(got["dst"]) != 1 || got["dst"][0].Name != "report" {
		t.Fatalf("inputs = %+v", got["dst"])
	}
}

type executorFunc func(Node, []Artifact) Outcome

func (f executorFunc) Execute(_ context.Context, n Node, _ Attempt, in []Artifact) Outcome {
	return f(n, in)
}

func FuzzDecode(f *testing.F) {
	raw, err := json.Marshal(diamond())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(raw)
	f.Add([]byte(`{"version":1,"id":"g","goal":"x","nodes":[{"id":"a","depends_on":["a"]}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		g, err := Decode(data, Limits{})
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, id := range g.Order() {
			n, _ := g.Node(id)
			for _, dep := range n.DependsOn {
				if !seen[dep] {
					t.Fatalf("%s ordered before its dependency %s", id, dep)
				}
			}
			seen[id] = true
		}
	})
}
