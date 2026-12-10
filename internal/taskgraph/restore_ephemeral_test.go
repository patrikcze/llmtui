package taskgraph

import (
	"testing"
	"time"
)

// An in-memory artifact is gone after a restart. Its producer must run again
// only while a consumer still needs it.
func TestRestoreInvalidatesEphemeralProducerOnlyWhileNeeded(t *testing.T) {
	limit := Usage{ModelRequests: 1, Tokens: 100}
	spec := Spec{Version: SchemaVersion, ID: "g1", Goal: "goal", Nodes: []Node{
		{ID: "a", Objective: "look", Effect: EffectRead, Criteria: []string{"seen"}, MaxAttempts: 3,
			Outputs: []Output{{Name: "out", Type: "text"}}, Limits: limit},
		{ID: "b", Objective: "sum", Effect: EffectRead, Criteria: []string{"said"}, MaxAttempts: 3,
			DependsOn: []string{"a"}, Inputs: []string{"a/out"}, Limits: limit},
	}}
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Budget: Usage{ModelRequests: 20, Tokens: 10000}}
	now := time.Now()
	succeed := func(r *Run, id string) {
		t.Helper()
		a, err := r.Start(id, now)
		if err != nil {
			t.Fatal(err)
		}
		o := Outcome{State: StateSucceeded, Evidence: map[int]string{0: "ok"}}
		if id == "a" {
			o.Artifacts = []Artifact{{Name: "out", Type: "text", Ref: "mem:a/out", Digest: "d", Ephemeral: true}}
		}
		if err := r.Finish(a, o, now); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		done    []string
		running string
		want    State
	}{
		"consumer still pending": {done: []string{"a"}, want: StatePending},
		"consumer finished":      {done: []string{"a", "b"}, want: StateSucceeded},
		// b was running on its last attempt, so the restart fails it. Nothing
		// that can still run needs a's result, so a must not run again.
		"consumer fails on restore": {done: []string{"a"}, running: "b", want: StateSucceeded},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewRun(g, opts)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.done {
				succeed(r, id)
			}
			if tc.running != "" {
				for i := 0; i < 3; i++ {
					a, err := r.Start(tc.running, now)
					if err != nil {
						t.Fatal(err)
					}
					if i < 2 {
						if err := r.Finish(a, Outcome{State: StateFailed}, now); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			restored, err := RestoreRun(r.Snapshot("g1", "/w", "off", 1, now, now),
				RestoreOptions{Workspace: "/w", PolicyIsolationMode: "off", Budget: opts.Budget})
			if err != nil {
				t.Fatal(err)
			}
			if got := restored.Status("a").State; got != tc.want {
				t.Fatalf("producer = %s, want %s", got, tc.want)
			}
		})
	}
}
