package taskgraph

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
)

func oneNodeSpec(goal string) Spec {
	return Spec{Version: SchemaVersion, ID: "g1", Goal: goal, Nodes: []Node{{
		ID: "a", Objective: "look", Effect: EffectRead, Criteria: []string{"seen"},
		Limits: Usage{ModelRequests: 1, Tokens: 100},
	}}}
}

func snapshotOf(t *testing.T, spec Spec, isolation string) *Checkpoint {
	t.Helper()
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(g, Options{Budget: Usage{ModelRequests: 5, Tokens: 1000, ToolCalls: 5}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	return r.Snapshot("g1", "/w", isolation, 1, now, now)
}

func TestRestoreTakesBudgetFromLivePolicyNotTheFile(t *testing.T) {
	cp := snapshotOf(t, oneNodeSpec("plain"), "off")
	cp.Budget = Usage{ModelRequests: 1 << 30, Tokens: 1 << 30, ToolCalls: 1 << 30}
	live := Usage{ModelRequests: 3, Tokens: 300, ToolCalls: 2}
	r, err := RestoreRun(cp, RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off", Budget: live})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Options().Budget; got != live {
		t.Fatalf("budget = %+v, want the live %+v", got, live)
	}
	if _, err := RestoreRun(cp, RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off"}); err == nil {
		t.Fatal("restore without a live budget must fail")
	}
}

func TestRestoreRefusesWeakerIsolation(t *testing.T) {
	budget := Usage{ModelRequests: 3, Tokens: 300}
	cp := snapshotOf(t, oneNodeSpec("plain"), "strict")
	if _, err := RestoreRun(cp, RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off", Budget: budget}); !errors.Is(err, ErrPolicyChanged) {
		t.Fatalf("err = %v, want ErrPolicyChanged", err)
	}
	cp = snapshotOf(t, oneNodeSpec("plain"), "off")
	if _, err := RestoreRun(cp, RestoreOptions{Workspace: "/w", PolicyIsolationMode: "strict", Budget: budget}); err != nil {
		t.Fatalf("a stricter live policy must restore: %v", err)
	}
}

func TestSaveRefusesPlanTextThatLooksSecret(t *testing.T) {
	const secret = "api_key=sk-abcdefghijklmnopqrstuvwxyz123456"
	for name, edit := range map[string]func(*Spec){
		"goal":      func(s *Spec) { s.Goal = "rotate " + secret },
		"objective": func(s *Spec) { s.Nodes[0].Objective = "use " + secret },
		"criterion": func(s *Spec) { s.Nodes[0].Criteria = []string{"has " + secret} },
	} {
		t.Run(name, func(t *testing.T) {
			spec := oneNodeSpec("plain")
			edit(&spec)
			st := NewFileStore(t.TempDir(), 0, 0)
			err := st.Save(context.Background(), snapshotOf(t, spec, "off"))
			if !errors.Is(err, ErrSecretInPlan) {
				t.Fatalf("Save err = %v, want ErrSecretInPlan", err)
			}
			if _, err := st.Load(context.Background(), "g1"); !errors.Is(err, ErrCheckpointNotFound) {
				t.Fatalf("a refused plan left a file: %v", err)
			}
		})
	}
}

type streamFake struct {
	text            string
	done, truncated bool
	calls           int
}

func (f *streamFake) Name() string                                             { return "fake" }
func (f *streamFake) HealthCheck(context.Context) error                        { return nil }
func (f *streamFake) ListModels(context.Context) ([]provider.ModelInfo, error) { return nil, nil }
func (f *streamFake) Chat(context.Context, provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	f.calls++
	ch := make(chan provider.ChatEvent, 2)
	ch <- provider.ChatEvent{Type: provider.EventDelta, Delta: f.text}
	if f.done {
		ch <- provider.ChatEvent{Type: provider.EventDone, Truncated: f.truncated}
	}
	close(ch)
	return ch, nil
}

const validPlanJSON = `{"version":1,"id":"g1","goal":"x","nodes":[{"id":"a","objective":"look","effect":"read","criteria":["seen"],"limits":{"model_requests":1,"tokens":100}}]}`

func TestPlanRefusesTaskOverTheTextLimit(t *testing.T) {
	fake := &streamFake{text: validPlanJSON, done: true}
	task := strings.Repeat("x", DefaultLimits().TextBytes) + " DO NOT DELETE ANYTHING"
	_, err := Plan(context.Background(), fake, PlanConfig{}, PlanInput{GraphID: "g1", Task: task})
	if !errors.Is(err, ErrInvalidPlan) || fake.calls != 0 {
		t.Fatalf("err = %v after %d provider calls, want ErrInvalidPlan before any call", err, fake.calls)
	}
}

func TestPlanRequiresACompleteStream(t *testing.T) {
	for name, fake := range map[string]*streamFake{
		"no terminal event": {text: validPlanJSON},
		"truncated":         {text: validPlanJSON, done: true, truncated: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Plan(context.Background(), fake, PlanConfig{}, PlanInput{GraphID: "g1", Task: "t"}); err == nil {
				t.Fatal("an incomplete planner stream was accepted")
			}
		})
	}
}
