package taskgraph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/patrikcze/llmtui/internal/redact"
)

// maxArtifactSummaryBytes bounds descriptive artifact summaries so durable
// graph state never carries full tool outputs or transcripts.
const maxArtifactSummaryBytes = 512

// State of a node.
type State string

// Node states. A pending node whose required dependencies have succeeded is
// listed by Run.Ready.
const (
	StatePending                 State = "pending"
	StateRunning                 State = "running"
	StateVerifying               State = "verifying"
	StateSucceeded               State = "succeeded"
	StateFailed                  State = "failed"
	StateBlocked                 State = "blocked"
	StateWaitingForInput         State = "waiting_for_input"
	StateCancelled               State = "cancelled"
	StateInterrupted             State = "interrupted"
	StateBudgetExhausted         State = "budget_exhausted"
	StateVerificationUnavailable State = "verification_unavailable"
)

// Artifact is a bounded reference to what a node produced. It carries no raw
// body: Digest identifies the content (which proves identity, never
// correctness or authorization), and Summary is redacted and capped.
type Artifact struct {
	Name           string    `json:"name"`
	Type           string    `json:"type"`
	Ref            string    `json:"ref"`
	Digest         string    `json:"digest"`
	GraphID        string    `json:"graph_id,omitempty"`
	NodeID         string    `json:"node_id,omitempty"`
	Attempt        int       `json:"attempt,omitempty"`
	Provenance     string    `json:"provenance,omitempty"`
	WorkspaceScope string    `json:"workspace_scope,omitempty"`
	WorkspacePath  string    `json:"workspace_path,omitempty"`
	Version        string    `json:"version,omitempty"`
	SizeBytes      int64     `json:"size_bytes,omitempty"`
	Trust          string    `json:"trust,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	RecordedAt     time.Time `json:"recorded_at,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	// Ephemeral marks an in-memory handle (such as a session entity ID) that
	// does not survive a process restart without reloading from durable files.
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// FreshnessChecker inspects an artifact before a dependent consumer runs.
// Returning fresh=false triggers deterministic invalidation of the producer
// and its descendants.
type FreshnessChecker func(a Artifact) (fresh bool, reason string)

// Outcome is what the caller's executor observed for one attempt. The
// executor, not the model, fills it.
type Outcome struct {
	// State must be succeeded, failed, blocked, waiting_for_input,
	// cancelled, interrupted, budget_exhausted or verification_unavailable.
	State  State
	Reason string
	// Evidence maps each criterion index to the evidence reference that
	// satisfied it.
	Evidence  map[int]string
	Artifacts []Artifact
	Used      Usage
}

// Attempt identifies one dispatch. Events carrying a superseded attempt are
// rejected.
type Attempt struct {
	Node       string
	Number     int
	Generation int
	Deadline   time.Time // zero when neither node nor run has one
	Reserved   Usage
}

// NodeStatus is the current view of a node.
type NodeStatus struct {
	State     State
	Reason    string
	Attempts  int
	Evidence  map[int]string
	Artifacts []Artifact
}

// Options fix what a run may do. The plan cannot change them.
type Options struct {
	Budget Usage
	// AllowedTools is the parent run's capability set. A node naming any
	// other tool makes NewRun fail.
	AllowedTools []string
	// ReadOnlyTools are the tools the caller knows change nothing. A node
	// declaring EffectRead may name only these, so the plan's own label never
	// waives approval or makes a node retryable.
	ReadOnlyTools []string
	// ApprovedDigest must equal Graph.Digest when any node can mutate.
	// Plan approval is not tool approval.
	ApprovedDigest string
	Deadline       time.Time
}

// Errors from a run.
var (
	ErrNotApproved   = errors.New("task graph with side effects is not approved")
	ErrNotAllowed    = errors.New("task graph asks for a tool the run does not allow")
	ErrNotReady      = errors.New("node is not ready")
	ErrStaleAttempt  = errors.New("stale attempt")
	ErrOutOfBudget   = errors.New("task graph budget exhausted")
	ErrRunTerminated = errors.New("task graph run has ended")
	ErrBusy          = errors.New("a node is active")
)

// Run is the mutable state of one execution of a Graph.
type Run struct {
	graph      *Graph
	options    Options
	nodes      map[string]*NodeStatus
	used       Usage
	active     *Attempt
	generation int
	cancelled  bool
}

// NewRun admits a graph under the caller's capabilities and approval.
func NewRun(g *Graph, o Options) (*Run, error) {
	if g.Mutates() && o.ApprovedDigest != g.Digest() {
		return nil, ErrNotApproved
	}
	r := &Run{graph: g, options: o, nodes: map[string]*NodeStatus{}}
	for _, id := range g.order {
		node, _ := g.Node(id)
		for _, tool := range node.Tools {
			if !slices.Contains(o.AllowedTools, tool) {
				return nil, fmt.Errorf("%w: node %q: %q", ErrNotAllowed, id, tool)
			}
			if node.Effect == EffectRead && !slices.Contains(o.ReadOnlyTools, tool) {
				return nil, fmt.Errorf("%w: node %q is declared read but %q is not read-only", ErrNotAllowed, id, tool)
			}
		}
		r.nodes[id] = &NodeStatus{State: StatePending}
	}
	return r, nil
}

// Graph returns the immutable validated graph for this run.
func (r *Run) Graph() *Graph { return r.graph }

// Options returns a copy of the run options.
func (r *Run) Options() Options {
	out := r.options
	out.AllowedTools = slices.Clone(r.options.AllowedTools)
	out.ReadOnlyTools = slices.Clone(r.options.ReadOnlyTools)
	return out
}

// Active returns a copy of the active attempt, if one is currently running.
func (r *Run) Active() (Attempt, bool) {
	if r.active == nil {
		return Attempt{}, false
	}
	return *r.active, true
}

// Charge accounts planning or repair usage against the shared run budget
// before node execution begins. It fails with ErrOutOfBudget if the cumulative
// spend exceeds Options.Budget.
func (r *Run) Charge(u Usage) error {
	next := add(r.used, u)
	r.used = next
	if over(r.Used(), r.options.Budget) {
		return ErrOutOfBudget
	}
	return nil
}

// Status returns a copy of one node's state.
func (r *Run) Status(id string) NodeStatus {
	n, ok := r.nodes[id]
	if !ok {
		return NodeStatus{}
	}
	s := *n
	s.Artifacts = slices.Clone(n.Artifacts)
	s.Evidence = cloneEvidence(n.Evidence)
	return s
}

// Used is what the run has spent, including the active reservation.
func (r *Run) Used() Usage {
	if r.active == nil {
		return r.used
	}
	return add(r.used, r.active.Reserved)
}

// Ready lists, in graph order, the nodes that may start now. It is empty
// while a node is active: nodes run one at a time.
func (r *Run) Ready() []string {
	if r.cancelled || r.active != nil {
		return nil
	}
	var ready []string
	for _, id := range r.graph.order {
		if r.nodes[id].State != StatePending {
			continue
		}
		node, _ := r.graph.Node(id)
		if !slices.ContainsFunc(node.DependsOn, func(dep string) bool { return r.nodes[dep].State != StateSucceeded }) {
			ready = append(ready, id)
		}
	}
	return ready
}

// Start reserves the node's whole limit before anything is dispatched. A node
// that no longer fits is marked budget_exhausted.
func (r *Run) Start(id string, now time.Time) (Attempt, error) {
	if r.cancelled {
		return Attempt{}, ErrRunTerminated
	}
	if !slices.Contains(r.Ready(), id) {
		return Attempt{}, fmt.Errorf("%w: %q", ErrNotReady, id)
	}
	node, _ := r.graph.Node(id)
	status := r.nodes[id]
	expired := !r.options.Deadline.IsZero() && !now.Before(r.options.Deadline)
	if total := add(r.used, node.Limits); expired || over(total, r.options.Budget) {
		status.State, status.Reason = StateBudgetExhausted, "the node's limits do not fit the remaining run budget"
		r.blockDependants()
		return Attempt{}, fmt.Errorf("%w: node %q", ErrOutOfBudget, id)
	}
	r.generation++
	status.Attempts++
	status.State, status.Reason = StateRunning, ""
	attempt := Attempt{Node: id, Number: status.Attempts, Generation: r.generation, Reserved: node.Limits, Deadline: r.options.Deadline}
	if d, err := time.ParseDuration(node.Timeout); err == nil && d > 0 {
		if end := now.Add(d); attempt.Deadline.IsZero() || end.Before(attempt.Deadline) {
			attempt.Deadline = end
		}
	}
	r.active = &attempt
	return attempt, nil
}

// Verifying records that the attempt's work is being checked.
func (r *Run) Verifying(a Attempt) error {
	if !r.current(a) || r.nodes[a.Node].State != StateRunning {
		return ErrStaleAttempt
	}
	r.nodes[a.Node].State = StateVerifying
	return nil
}

// Finish settles the active attempt. A claimed success without evidence for
// every criterion and every declared output becomes a failure, and an attempt
// that finished past its deadline cannot succeed.
func (r *Run) Finish(a Attempt, o Outcome, now time.Time) error {
	if !r.current(a) {
		return ErrStaleAttempt
	}
	node, _ := r.graph.Node(a.Node)
	status := r.nodes[a.Node]
	r.active = nil
	r.used = add(r.used, o.Used)
	if o.State == StateSucceeded {
		if problem := missingProof(node, o); problem != "" {
			o.State, o.Reason = StateFailed, problem
		}
		if !a.Deadline.IsZero() && now.After(a.Deadline) {
			o.State, o.Reason = StateBudgetExhausted, "finished after the deadline"
		}
		if over(o.Used, a.Reserved) {
			o.State, o.Reason = StateBudgetExhausted, "spent more than the node's limits"
		}
	}
	switch o.State {
	case StateSucceeded:
		status.State, status.Reason = StateSucceeded, ""
		status.Evidence = sanitizeEvidence(o.Evidence)
		status.Artifacts = stampArtifacts(r.graph.ID(), a, o.Artifacts, now)
		return nil
	case StateFailed:
		// An effect that may have happened is never repeated.
		if node.Effect == EffectRead && status.Attempts < max(1, node.MaxAttempts) {
			status.State, status.Reason = StatePending, redactBound(o.Reason, maxArtifactSummaryBytes)
			return nil
		}
	// A verifier that could not run says nothing about the work, so the node
	// is not executed again; retrying the check belongs to the executor.
	case StateBlocked, StateWaitingForInput, StateCancelled, StateInterrupted, StateBudgetExhausted, StateVerificationUnavailable:
	default:
		o.State, o.Reason = StateFailed, fmt.Sprintf("executor reported %q", o.State)
	}
	status.State, status.Reason = o.State, redactBound(o.Reason, maxArtifactSummaryBytes)
	r.blockDependants()
	return nil
}

// Cancel stops scheduling and invalidates the active attempt. A mutating node
// that was running is interrupted, because its effect is unknown.
func (r *Run) Cancel(reason string) {
	if r.cancelled {
		return
	}
	r.cancelled = true
	if r.active != nil {
		node, _ := r.graph.Node(r.active.Node)
		status := r.nodes[r.active.Node]
		status.State, status.Reason = StateCancelled, reason
		if node.Effect != EffectRead {
			status.State = StateInterrupted
		}
		r.used = add(r.used, r.active.Reserved)
		r.active = nil
	}
	for _, id := range r.graph.order {
		if s := r.nodes[id]; s.State == StatePending {
			s.State, s.Reason = StateCancelled, reason
		}
	}
}

// Invalidate discards a node's proof, and that of everything that consumed it,
// when the evidence behind it went stale. Read-only nodes become pending
// again. Mutating nodes are blocked for reconciliation and never replayed.
// It is refused while a node is active.
func (r *Run) Invalidate(id, reason string) error {
	if r.cancelled {
		return ErrRunTerminated
	}
	if r.active != nil {
		return ErrBusy
	}
	if _, ok := r.nodes[id]; !ok {
		return fmt.Errorf("%w: %q", ErrNotReady, id)
	}
	stale := map[string]bool{id: true}
	for _, other := range r.graph.order {
		node, _ := r.graph.Node(other)
		if slices.ContainsFunc(node.DependsOn, func(dep string) bool { return stale[dep] }) {
			stale[other] = true
		}
		status := r.nodes[other]
		if !stale[other] || status.Attempts == 0 && status.State == StatePending {
			continue
		}
		status.Evidence, status.Artifacts = nil, nil
		limit := max(1, node.MaxAttempts)
		switch {
		case node.Effect != EffectRead && status.Attempts > 0:
			status.State, status.Reason = StateBlocked, "needs reconciliation: "+reason
		case status.Attempts >= limit:
			status.State, status.Reason = StateFailed, "stale with no attempts left: "+reason
		default:
			status.State, status.Reason = StatePending, reason
		}
	}
	r.blockDependants()
	return nil
}

// blockDependants marks pending nodes whose dependencies can no longer
// succeed, and releases blocks that an invalidation has lifted.
func (r *Run) blockDependants() {
	const waiting = "a dependency did not succeed"
	for _, id := range r.graph.order {
		status := r.nodes[id]
		if status.State != StatePending && (status.State != StateBlocked || status.Reason != waiting) {
			continue
		}
		node, _ := r.graph.Node(id)
		dead := slices.ContainsFunc(node.DependsOn, func(dep string) bool {
			switch r.nodes[dep].State {
			case StatePending, StateRunning, StateVerifying, StateSucceeded:
				return false
			}
			return true
		})
		if dead {
			status.State, status.Reason = StateBlocked, waiting
		} else if status.State == StateBlocked {
			status.State, status.Reason = StatePending, ""
		}
	}
}

// Summary reports the run honestly: Complete only when every required node
// succeeded.
type Summary struct {
	Complete           bool
	Cancelled          bool
	Succeeded          []string
	Unfinished         []string
	OptionalUnfinished []string
}

// Summary of the run so far.
func (r *Run) Summary() Summary {
	s := Summary{Cancelled: r.cancelled}
	for _, id := range r.graph.order {
		node, _ := r.graph.Node(id)
		switch {
		case r.nodes[id].State == StateSucceeded:
			s.Succeeded = append(s.Succeeded, id)
		case node.Optional:
			s.OptionalUnfinished = append(s.OptionalUnfinished, id)
		default:
			s.Unfinished = append(s.Unfinished, id)
		}
	}
	s.Complete = !r.cancelled && len(s.Unfinished) == 0
	return s
}

// Executor performs one attempt. It owns every model call, tool call and
// approval; this package only orders them.
type Executor interface {
	Execute(ctx context.Context, node Node, attempt Attempt, inputs []Artifact) Outcome
}

// Execute runs ready nodes one at a time until none is left or ctx ends.
func (r *Run) Execute(ctx context.Context, executor Executor) Summary {
	for {
		if err := ctx.Err(); err != nil {
			r.Cancel(err.Error())
		}
		ready := r.Ready()
		if len(ready) == 0 {
			return r.Summary()
		}
		attempt, err := r.Start(ready[0], time.Now())
		if err != nil {
			continue // the node is now budget_exhausted
		}
		node, _ := r.graph.Node(attempt.Node)
		attemptCtx, cancel := ctx, context.CancelFunc(func() {})
		if !attempt.Deadline.IsZero() {
			attemptCtx, cancel = context.WithDeadline(ctx, attempt.Deadline)
		}
		outcome := executor.Execute(attemptCtx, node, attempt, r.inputs(node))
		cancel()
		if err := ctx.Err(); err != nil {
			r.Cancel(err.Error())
			continue
		}
		_ = r.Finish(attempt, outcome, time.Now())
	}
}

// inputs returns only the artifacts the node declared, never a predecessor's
// whole output.
func (r *Run) inputs(node Node) []Artifact {
	var out []Artifact
	for _, dep := range node.DependsOn {
		for _, artifact := range r.nodes[dep].Artifacts {
			if slices.Contains(node.Inputs, dep+"/"+artifact.Name) {
				out = append(out, artifact)
			}
		}
	}
	return out
}

func (r *Run) current(a Attempt) bool {
	return r.active != nil && r.active.Node == a.Node && r.active.Generation == a.Generation
}

// RevalidateFreshness checks every succeeded node's artifacts for TTL expiry
// and external staleness (such as a changed workspace file). Any stale node is
// deterministically invalidated along with its descendants while keeping
// unrelated completed branches intact.
func (r *Run) RevalidateFreshness(now time.Time, checker FreshnessChecker) ([]string, error) {
	if r.cancelled {
		return nil, ErrRunTerminated
	}
	if r.active != nil {
		return nil, ErrBusy
	}
	var invalidated []string
	for _, id := range r.graph.order {
		status := r.nodes[id]
		if status.State != StateSucceeded {
			continue
		}
		staleReason := ""
		for _, a := range status.Artifacts {
			if !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt) {
				staleReason = fmt.Sprintf("artifact %q expired", a.Name)
				break
			}
			if checker != nil {
				if fresh, reason := checker(a); !fresh {
					if strings.TrimSpace(reason) == "" {
						reason = fmt.Sprintf("artifact %q is stale", a.Name)
					}
					staleReason = reason
					break
				}
			}
		}
		if staleReason != "" {
			if err := r.Invalidate(id, staleReason); err != nil {
				return invalidated, err
			}
			invalidated = append(invalidated, id)
		}
	}
	return invalidated, nil
}

// InputsFor returns only the artifacts the named node declared in its Inputs
// list from succeeded direct dependencies, never a predecessor's whole output.
func (r *Run) InputsFor(nodeID string) []Artifact {
	node, ok := r.graph.Node(nodeID)
	if !ok {
		return nil
	}
	return r.inputs(node)
}

func missingProof(node Node, o Outcome) string {
	for i := range node.Criteria {
		if strings.TrimSpace(o.Evidence[i]) == "" {
			return fmt.Sprintf("criterion %d has no evidence", i+1)
		}
	}
	for _, want := range node.Outputs {
		if !slices.ContainsFunc(o.Artifacts, func(a Artifact) bool {
			return a.Name == want.Name && a.Type == want.Type &&
				strings.TrimSpace(a.Ref) != "" && strings.TrimSpace(a.Digest) != ""
		}) {
			return fmt.Sprintf("output %q of type %q is missing", want.Name, want.Type)
		}
	}
	return ""
}

func stampArtifacts(graphID string, a Attempt, in []Artifact, now time.Time) []Artifact {
	if len(in) == 0 {
		return nil
	}
	out := make([]Artifact, len(in))
	for i, art := range in {
		art.GraphID = graphID
		art.NodeID = a.Node
		art.Attempt = a.Number
		// Artifact text and provenance are never trusted as controller state.
		art.Trust = "untrusted_artifact"
		art.Ref = redactBound(strings.TrimSpace(art.Ref), 256)
		art.Provenance = redactBound(strings.TrimSpace(art.Provenance), 256)
		art.WorkspaceScope = redactBound(strings.TrimSpace(art.WorkspaceScope), 256)
		art.WorkspacePath = redactBound(strings.TrimSpace(art.WorkspacePath), 256)
		art.Version = redactBound(strings.TrimSpace(art.Version), 128)
		art.Summary = redactBound(strings.TrimSpace(art.Summary), maxArtifactSummaryBytes)
		if art.RecordedAt.IsZero() {
			art.RecordedAt = now.UTC()
		} else {
			art.RecordedAt = art.RecordedAt.UTC()
		}
		if !art.ExpiresAt.IsZero() {
			art.ExpiresAt = art.ExpiresAt.UTC()
		}
		out[i] = art
	}
	return out
}

func sanitizeEvidence(in map[int]string) map[int]string {
	if in == nil {
		return nil
	}
	out := make(map[int]string, len(in))
	for k, v := range in {
		out[k] = redactBound(strings.TrimSpace(v), maxArtifactSummaryBytes)
	}
	return out
}

func redactBound(s string, maxBytes int) string {
	s = redact.Secrets(s)
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}

func add(a, b Usage) Usage {
	return Usage{ModelRequests: a.ModelRequests + max(0, b.ModelRequests), Tokens: a.Tokens + max(0, b.Tokens), ToolCalls: a.ToolCalls + max(0, b.ToolCalls)}
}

func over(spent, limit Usage) bool {
	return spent.ModelRequests > limit.ModelRequests || spent.Tokens > limit.Tokens || spent.ToolCalls > limit.ToolCalls
}

func cloneEvidence(m map[int]string) map[int]string {
	if m == nil {
		return nil
	}
	out := make(map[int]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// StillNeeded reports whether a pending node, one that can still run, takes
// ref ("node/output") as an input.
func (r *Run) StillNeeded(ref string) bool {
	return slices.ContainsFunc(r.graph.order, func(id string) bool {
		node, _ := r.graph.Node(id)
		return r.nodes[id].State == StatePending && slices.Contains(node.Inputs, ref)
	})
}
