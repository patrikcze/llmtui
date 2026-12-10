// Package taskgraph validates a bounded, fixed DAG of verifiable tasks,
// plans tool-free proposals, checkpoints durable run state, and schedules
// nodes one at a time above the single orchestration kernel.
//
// It executes no tools or subprocesses directly; see
// docs/architecture/decisions/0018-bounded-task-graph.md.
//
// Contracts:
//   - A plan is untrusted input. It may name tools and dependencies; it
//     cannot grant a tool the caller did not allow, add budget, approve
//     itself or mark anything done.
//   - Only an Outcome returned by the caller's Executor changes a node's
//     state, and success needs a verdict, satisfied evidence for every
//     mandatory criterion (a conditional one may instead be judged not
//     applicable), every required read delivered in full and every declared
//     output. Objective and artifact text are never read as state.
//   - The graph is fixed after validation: no back-edges, no expansion.
//     A retry is a state transition, not an edge.
//   - Only nodes without side effects are ever retried.
//
// A Run is not safe for concurrent use.
package taskgraph

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

// SchemaVersion is the only plan version this package accepts.
const SchemaVersion = 1

// Effect classifies what a node may change.
type Effect string

// Effects. An empty or unknown effect is rejected, never assumed to be read.
const (
	EffectRead     Effect = "read"
	EffectWrite    Effect = "write"
	EffectExternal Effect = "external"
)

// Spec is the proposed plan.
type Spec struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Goal    string `json:"goal"`
	Nodes   []Node `json:"nodes"`
}

// Node is one task. DependsOn names the nodes whose results it consumes.
type Node struct {
	ID        string   `json:"id"`
	Objective string   `json:"objective"`
	DependsOn []string `json:"depends_on,omitempty"`
	// Optional nodes may fail without failing the graph. Their dependants
	// are still blocked.
	Optional bool     `json:"optional,omitempty"`
	Effect   Effect   `json:"effect"`
	Tools    []string `json:"tools,omitempty"`
	// Inputs name outputs of direct dependencies as "node/artifact".
	Inputs   []string `json:"inputs,omitempty"`
	Outputs  []Output `json:"outputs,omitempty"`
	Criteria []string `json:"criteria"`
	// ConditionalCriteria numbers, from 1, the criteria that apply only
	// when the condition they state holds. Such a criterion may be judged
	// not applicable; every other criterion is mandatory and must be met.
	ConditionalCriteria []int `json:"conditional_criteria,omitempty"`
	// RequiredReads are workspace files the node must deliver in full with
	// read_file. Nothing else stands in for them: a report that one is
	// missing is a diagnostic, not the read.
	RequiredReads []string `json:"required_reads,omitempty"`
	MaxAttempts   int      `json:"max_attempts,omitempty"`
	Limits        Usage    `json:"limits"`
	Timeout       string   `json:"timeout,omitempty"`
}

// Output declares one artifact a node must produce.
type Output struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Usage counts what an attempt may spend, or has spent.
type Usage struct {
	ModelRequests int `json:"model_requests"`
	Tokens        int `json:"tokens"`
	ToolCalls     int `json:"tool_calls"`
}

// Limits bound a plan. Zero fields take DefaultLimits.
type Limits struct {
	Bytes, Nodes, Edges, Depth, Criteria, TextBytes, Attempts int
}

// DefaultLimits are deliberately small: a local model's plan beyond them is
// more likely wrong than useful.
func DefaultLimits() Limits {
	return Limits{Bytes: 64 << 10, Nodes: 16, Edges: 48, Depth: 8, Criteria: 8, TextBytes: 2048, Attempts: 3}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	for _, f := range []struct{ got, def *int }{
		{&l.Bytes, &d.Bytes}, {&l.Nodes, &d.Nodes}, {&l.Edges, &d.Edges}, {&l.Depth, &d.Depth},
		{&l.Criteria, &d.Criteria}, {&l.TextBytes, &d.TextBytes}, {&l.Attempts, &d.Attempts},
	} {
		if *f.got <= 0 {
			*f.got = *f.def
		}
	}
	return l
}

// ErrInvalidPlan wraps every validation failure.
var ErrInvalidPlan = errors.New("invalid task graph")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidPlan}, args...)...)
}

// Graph is a validated plan. It is immutable.
type Graph struct {
	spec   Spec
	index  map[string]int
	order  []string
	digest string
}

// Decode parses and validates one JSON plan. Unknown fields and trailing
// data are rejected.
func Decode(data []byte, limits Limits) (*Graph, error) {
	limits = limits.withDefaults()
	if len(data) > limits.Bytes {
		return nil, invalid("plan is %d bytes, over the %d byte limit", len(data), limits.Bytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var spec Spec
	if err := dec.Decode(&spec); err != nil {
		return nil, invalid("%v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("data after the plan")
	}
	return New(spec, limits)
}

// New validates spec and fixes its execution order.
func New(spec Spec, limits Limits) (*Graph, error) {
	limits = limits.withDefaults()
	// Own a deep copy so the caller cannot change an approved plan.
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if len(raw) > limits.Bytes {
		return nil, invalid("plan is over the %d byte limit", limits.Bytes)
	}
	var own Spec
	if err := json.Unmarshal(raw, &own); err != nil {
		return nil, invalid("%v", err)
	}
	if own.Version != SchemaVersion {
		return nil, invalid("version %d, want %d", own.Version, SchemaVersion)
	}
	if !validID(own.ID) || !validText(own.Goal, limits) {
		return nil, invalid("graph needs a short id and a bounded goal")
	}
	if len(own.Nodes) == 0 || len(own.Nodes) > limits.Nodes {
		return nil, invalid("%d nodes, want 1 to %d", len(own.Nodes), limits.Nodes)
	}
	sum := sha256.Sum256(raw)
	g := &Graph{spec: own, index: map[string]int{}, digest: hex.EncodeToString(sum[:])}
	for i, n := range own.Nodes {
		if _, dup := g.index[n.ID]; dup {
			return nil, invalid("duplicate node %q", n.ID)
		}
		if err := checkNode(n, limits); err != nil {
			return nil, err
		}
		g.index[n.ID] = i
	}
	edges := 0
	for _, n := range own.Nodes {
		seen := map[string]bool{}
		for _, dep := range n.DependsOn {
			if _, ok := g.index[dep]; !ok || dep == n.ID || seen[dep] {
				return nil, invalid("node %q: missing, repeated or self dependency %q", n.ID, dep)
			}
			seen[dep] = true
		}
		edges += len(n.DependsOn)
		for _, input := range n.Inputs {
			from, name, ok := strings.Cut(input, "/")
			if !ok || !seen[from] || !declares(own.Nodes[g.index[from]], name) {
				return nil, invalid("node %q: input %q is not a declared output of a dependency", n.ID, input)
			}
		}
	}
	if edges > limits.Edges {
		return nil, invalid("%d edges, over %d", edges, limits.Edges)
	}
	if err := g.sort(limits.Depth); err != nil {
		return nil, err
	}
	return g, nil
}

func checkNode(n Node, limits Limits) error {
	if !validID(n.ID) {
		return invalid("node id %q: want 1 to 64 letters, digits, - or _", n.ID)
	}
	if !validText(n.Objective, limits) {
		return invalid("node %q needs a bounded objective", n.ID)
	}
	if n.Effect != EffectRead && n.Effect != EffectWrite && n.Effect != EffectExternal {
		return invalid("node %q: effect must be read, write or external", n.ID)
	}
	if len(n.Criteria) == 0 || len(n.Criteria) > limits.Criteria {
		return invalid("node %q: %d criteria, want 1 to %d", n.ID, len(n.Criteria), limits.Criteria)
	}
	for _, c := range n.Criteria {
		if !validText(c, limits) {
			return invalid("node %q has an empty or oversize criterion", n.ID)
		}
	}
	conditional := map[int]bool{}
	for _, c := range n.ConditionalCriteria {
		if c < 1 || c > len(n.Criteria) || conditional[c] {
			return invalid("node %q: conditional criterion %d is not a distinct criterion number from 1 to %d", n.ID, c, len(n.Criteria))
		}
		conditional[c] = true
	}
	if len(conditional) == len(n.Criteria) {
		return invalid("node %q: at least one criterion must be mandatory", n.ID)
	}
	if len(n.RequiredReads) > limits.Criteria {
		return invalid("node %q: %d required reads, over %d", n.ID, len(n.RequiredReads), limits.Criteria)
	}
	reads := map[string]bool{}
	for _, r := range n.RequiredReads {
		clean, ok := CleanReadPath(r)
		if !ok || reads[clean] {
			return invalid("node %q: required read %q must be a distinct relative path inside the workspace", n.ID, r)
		}
		reads[clean] = true
	}
	if n.MaxAttempts < 0 || n.MaxAttempts > limits.Attempts {
		return invalid("node %q: max_attempts must be 0 to %d", n.ID, limits.Attempts)
	}
	if n.Limits.ModelRequests <= 0 || n.Limits.Tokens <= 0 || n.Limits.ToolCalls < 0 {
		return invalid("node %q needs positive request and token limits", n.ID)
	}
	if n.Timeout != "" {
		if d, err := time.ParseDuration(n.Timeout); err != nil || d <= 0 {
			return invalid("node %q: timeout %q", n.ID, n.Timeout)
		}
	}
	names := map[string]bool{}
	for _, o := range n.Outputs {
		if !validID(o.Name) || !validID(o.Type) || names[o.Name] {
			return invalid("node %q: bad or repeated output %q", n.ID, o.Name)
		}
		names[o.Name] = true
	}
	return nil
}

// sort orders nodes topologically, taking the smallest ready id first so the
// order depends only on the graph, and rejects cycles and over-deep plans.
func (g *Graph) sort(maxDepth int) error {
	depth := map[string]int{}
	var ids []string
	for _, n := range g.spec.Nodes {
		ids = append(ids, n.ID)
	}
	slices.Sort(ids)
	for len(g.order) < len(ids) {
		progressed := false
		for _, id := range ids {
			if depth[id] != 0 {
				continue
			}
			d, ready := 1, true
			for _, dep := range g.spec.Nodes[g.index[id]].DependsOn {
				if depth[dep] == 0 {
					ready = false
					break
				}
				d = max(d, depth[dep]+1)
			}
			if !ready {
				continue
			}
			if d > maxDepth {
				return invalid("dependency chain deeper than %d", maxDepth)
			}
			depth[id] = d
			g.order = append(g.order, id)
			progressed = true
			break
		}
		if !progressed {
			return invalid("dependency cycle")
		}
	}
	return nil
}

// Order is the stable topological execution order.
func (g *Graph) Order() []string { return slices.Clone(g.order) }

// Digest identifies the exact plan. Approval is bound to it, so any change
// needs a new approval.
func (g *Graph) Digest() string { return g.digest }

// Goal is the user's goal, unchanged.
func (g *Graph) Goal() string { return g.spec.Goal }

// ID is the graph identifier.
func (g *Graph) ID() string { return g.spec.ID }

// Spec returns a deep copy of the validated specification.
func (g *Graph) Spec() Spec {
	out := Spec{
		Version: g.spec.Version,
		ID:      g.spec.ID,
		Goal:    g.spec.Goal,
		Nodes:   make([]Node, len(g.spec.Nodes)),
	}
	for i := range g.spec.Nodes {
		n, _ := g.Node(g.spec.Nodes[i].ID)
		out.Nodes[i] = n
	}
	return out
}

// Node returns a copy of one node.
func (g *Graph) Node(id string) (Node, bool) {
	i, ok := g.index[id]
	if !ok {
		return Node{}, false
	}
	n := g.spec.Nodes[i]
	n.DependsOn = slices.Clone(n.DependsOn)
	n.Tools = slices.Clone(n.Tools)
	n.Inputs = slices.Clone(n.Inputs)
	n.Outputs = slices.Clone(n.Outputs)
	n.Criteria = slices.Clone(n.Criteria)
	n.ConditionalCriteria = slices.Clone(n.ConditionalCriteria)
	n.RequiredReads = slices.Clone(n.RequiredReads)
	return n, true
}

// Mutates reports whether any node may change state outside the run.
func (g *Graph) Mutates() bool {
	return slices.ContainsFunc(g.spec.Nodes, func(n Node) bool { return n.Effect != EffectRead })
}

func declares(n Node, name string) bool {
	return slices.ContainsFunc(n.Outputs, func(o Output) bool { return o.Name == name })
}

func validID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// CleanReadPath returns the one spelling a required read is compared in: a
// slash-separated, cleaned, workspace-relative path. ok is false for an
// empty, absolute, upward-escaping or backslashed path, or one holding a
// control character. It is lexical; confinement stays with the tool runner.
func CleanReadPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || len(p) > 256 || strings.ContainsAny(p, "\\") || strings.HasPrefix(p, "/") ||
		(len(p) >= 2 && p[1] == ':') {
		return "", false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

func validText(s string, limits Limits) bool {
	return strings.TrimSpace(s) != "" && len(s) <= limits.TextBytes
}
