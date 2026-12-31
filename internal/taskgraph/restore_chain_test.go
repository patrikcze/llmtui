package taskgraph

import (
	"slices"
	"testing"
	"time"
)

// chainNode is a node that takes the in-memory output of each dependency.
func chainNode(id string, attempts int, deps ...string) Node {
	n := Node{ID: id, Objective: "do " + id, Effect: EffectRead, Criteria: []string{"done"}, MaxAttempts: attempts,
		Outputs: []Output{{Name: "out", Type: "text"}}, DependsOn: deps, Limits: Usage{ModelRequests: 1, Tokens: 100}}
	for _, dep := range deps {
		n.Inputs = append(n.Inputs, dep+"/out")
	}
	return n
}

// A producer that has to run again needs the lost outputs of its own
// producers, however far back.
func TestRestoreRecomputesLostOutputsTransitively(t *testing.T) {
	now := time.Now()
	write := chainNode("w", 3, "a")
	write.Effect = EffectWrite
	for name, tc := range map[string]struct {
		nodes   []Node
		running string   // started when the process stopped, "" for none
		durable []string // outputs that are workspace files
		cancel  bool
		want    map[string]State
	}{
		"chain": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 3, "a"), chainNode("c", 3, "b")}, running: "c",
			want: map[string]State{"a": StatePending, "b": StatePending, "c": StatePending},
		},
		"diamond": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 3, "a"), chainNode("c", 3, "a"), chainNode("d", 3, "b", "c")}, running: "d",
			want: map[string]State{"a": StatePending, "b": StatePending, "c": StatePending, "d": StatePending},
		},
		"unrelated branch keeps its result": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 3, "a"), chainNode("x", 3), chainNode("c", 3, "b")}, running: "c",
			want: map[string]State{"a": StatePending, "b": StatePending, "x": StateSucceeded, "c": StatePending},
		},
		"durable output ends the search": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 3, "a"), chainNode("c", 3, "b")}, running: "c", durable: []string{"b"},
			want: map[string]State{"a": StateSucceeded, "b": StateSucceeded, "c": StatePending},
		},
		"no attempts left for the middle": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 1, "a"), chainNode("c", 3, "b")}, running: "c",
			want: map[string]State{"a": StateSucceeded, "b": StateFailed, "c": StateBlocked},
		},
		"no attempts left for the first": {
			nodes: []Node{chainNode("a", 1), chainNode("b", 3, "a"), chainNode("c", 3, "b")}, running: "c",
			want: map[string]State{"a": StateFailed, "b": StateBlocked, "c": StateBlocked},
		},
		"a finished write is not repeated": {
			nodes: []Node{chainNode("a", 3), write, chainNode("b", 3, "a"), chainNode("c", 3, "b")}, running: "c",
			want: map[string]State{"a": StatePending, "w": StateBlocked, "b": StatePending, "c": StatePending},
		},
		"cancelled": {
			nodes: []Node{chainNode("a", 3), chainNode("b", 3, "a"), chainNode("c", 3, "b")}, cancel: true,
			want: map[string]State{"a": StateSucceeded, "b": StateSucceeded, "c": StateCancelled},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := New(Spec{Version: SchemaVersion, ID: "g1", Goal: "goal", Nodes: tc.nodes}, Limits{})
			if err != nil {
				t.Fatal(err)
			}
			opts := Options{Budget: Usage{ModelRequests: 20, Tokens: 10000}, ApprovedDigest: g.Digest()}
			r, err := NewRun(g, opts)
			if err != nil {
				t.Fatal(err)
			}
			last := tc.nodes[len(tc.nodes)-1].ID
			for _, id := range g.Order() {
				if id == last {
					continue
				}
				a, err := r.Start(id, now)
				if err != nil {
					t.Fatal(err)
				}
				art := Artifact{Name: "out", Type: "text", Ref: "mem:" + id, Digest: "d", Ephemeral: true}
				if slices.Contains(tc.durable, id) {
					art = Artifact{Name: "out", Type: "text", Ref: id + ".txt", WorkspacePath: id + ".txt", Digest: "d"}
				}
				if err := r.Finish(a, Outcome{State: StateSucceeded, Evidence: map[int]string{0: "ok"}, Artifacts: []Artifact{art}}, now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.running != "" {
				if _, err := r.Start(tc.running, now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cancel {
				r.Cancel("stopped")
			}
			used := map[string]int{}
			for id := range tc.want {
				used[id] = r.Status(id).Attempts
			}
			restored, err := RestoreRun(r.Snapshot("g1", "/w", "off", 1, now, now),
				RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off", Budget: opts.Budget, ApprovedDigest: g.Digest()})
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range tc.want {
				if got := restored.Status(id); got.State != want || got.Attempts != used[id] {
					t.Errorf("%s = %s with %d attempts, want %s with %d", id, got.State, got.Attempts, want, used[id])
				}
			}
		})
	}
}
