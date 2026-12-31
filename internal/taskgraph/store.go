package taskgraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/patrikcze/llmtui/internal/atomicfile"
	"github.com/patrikcze/llmtui/internal/redact"
)

// CheckpointVersion is the durable schema version for persisted graph runs.
// Version 2 added per-criterion assessments, delivered required reads and
// failure codes. A version 1 file still restores: its successes were
// accepted only with evidence for every criterion, which version 2 also
// requires, and its plans cannot use the version 2 plan fields.
const CheckpointVersion = 2

// legacyCheckpointVersion is the oldest version that still restores.
const legacyCheckpointVersion = 1

// checkCheckpointVersion refuses an unknown version, and a version 1 file
// that claims a field version 1 never wrote.
func checkCheckpointVersion(cp *Checkpoint) error {
	switch cp.Version {
	case CheckpointVersion:
		return nil
	case legacyCheckpointVersion:
		for id, st := range cp.Nodes {
			if st.Code != "" || len(st.Assessments) > 0 || len(st.Reads) > 0 {
				return fmt.Errorf("%w: version 1 node %q carries version 2 fields", ErrCorruptCheckpoint, id)
			}
		}
		for _, n := range cp.Spec.Nodes {
			if len(n.ConditionalCriteria) > 0 || len(n.RequiredReads) > 0 {
				return fmt.Errorf("%w: version 1 plan node %q carries version 2 fields", ErrCorruptCheckpoint, n.ID)
			}
		}
		return nil
	}
	return fmt.Errorf("%w: unsupported version %d", ErrCorruptCheckpoint, cp.Version)
}

const (
	defaultMaxCheckpointBytes = 128 * 1024
	defaultMaxCheckpoints     = 32
)

// Persistence errors.
var (
	ErrCheckpointNotFound = errors.New("task graph checkpoint not found")
	ErrCorruptCheckpoint  = errors.New("corrupt task graph checkpoint")
	ErrWorkspaceMismatch  = errors.New("task graph checkpoint belongs to a different workspace")
	ErrPolicyChanged      = errors.New("task graph checkpoint was saved under stricter command isolation")
	ErrSecretInPlan       = errors.New("task graph plan text looks like it contains a secret; it is not saved")
)

// Checkpoint is the versioned, bounded, redacted on-disk representation of a
// graph run. It never stores contexts, goroutines, live tool approvals, raw
// transcripts, hidden reasoning, or unredacted secrets.
type Checkpoint struct {
	Version             int                   `json:"version"`
	Revision            int64                 `json:"revision"`
	ID                  string                `json:"id"`
	Workspace           string                `json:"workspace"`
	PolicyIsolationMode string                `json:"policy_isolation_mode,omitempty"`
	PlanDigest          string                `json:"plan_digest"`
	ApprovedDigest      string                `json:"approved_digest,omitempty"`
	CreatedAt           time.Time             `json:"created_at"`
	UpdatedAt           time.Time             `json:"updated_at"`
	Spec                Spec                  `json:"spec"`
	Budget              Usage                 `json:"budget"`
	Used                Usage                 `json:"used"`
	Generation          int                   `json:"generation"`
	Cancelled           bool                  `json:"cancelled,omitempty"`
	ActiveNode          string                `json:"active_node,omitempty"`
	ActiveReserved      Usage                 `json:"active_reserved,omitempty"`
	Nodes               map[string]NodeStatus `json:"nodes"`
}

// RestoreOptions supplies current live policy when resuming a persisted graph.
type RestoreOptions struct {
	Workspace           string
	PolicyIsolationMode string
	// Budget is the current run budget. The saved one is never trusted.
	Budget        Usage
	Limits        Limits
	AllowedTools  []string
	ReadOnlyTools []string
	// ApprovedDigest must match PlanDigest for mutating graphs. By default the
	// caller may pass Checkpoint.ApprovedDigest after verifying workspace and
	// policy compatibility, or require fresh confirmation if policy changed.
	ApprovedDigest string
	Deadline       time.Time
}

// Store persists bounded task-graph checkpoints safely across async callers.
type Store interface {
	Save(ctx context.Context, cp *Checkpoint) error
	Load(ctx context.Context, id string) (*Checkpoint, error)
	Latest(ctx context.Context) (*Checkpoint, error)
}

// FileStore atomically persists versioned graph checkpoints in a private
// owner-only directory (`0o700` dir, `0o600` files).
type FileStore struct {
	dir      string
	maxBytes int
	maxRuns  int
	mu       sync.Mutex
}

// NewFileStore returns a bounded filesystem checkpoint store.
func NewFileStore(dir string, maxBytes, maxRuns int) *FileStore {
	if maxBytes <= 0 {
		maxBytes = defaultMaxCheckpointBytes
	}
	if maxRuns <= 0 {
		maxRuns = defaultMaxCheckpoints
	}
	return &FileStore{dir: dir, maxBytes: maxBytes, maxRuns: maxRuns}
}

// Snapshot builds an immutable, redacted Checkpoint from r.
func (r *Run) Snapshot(id, workspace, isolationMode string, revision int64, createdAt, now time.Time) *Checkpoint {
	if !validID(id) {
		id = r.graph.ID()
	}
	if createdAt.IsZero() {
		createdAt = now
	}
	nodes := make(map[string]NodeStatus, len(r.nodes))
	for nodeID := range r.nodes {
		s := r.Status(nodeID)
		s.Reason = redactBound(s.Reason, maxArtifactSummaryBytes)
		s.Evidence = sanitizeEvidence(s.Evidence)
		for i := range s.Artifacts {
			s.Artifacts[i].Ref = redactBound(s.Artifacts[i].Ref, 256)
			s.Artifacts[i].Provenance = redactBound(s.Artifacts[i].Provenance, 256)
			s.Artifacts[i].WorkspaceScope = redactBound(s.Artifacts[i].WorkspaceScope, 256)
			s.Artifacts[i].WorkspacePath = redactBound(s.Artifacts[i].WorkspacePath, 256)
			s.Artifacts[i].Version = redactBound(s.Artifacts[i].Version, 128)
			s.Artifacts[i].Summary = redactBound(s.Artifacts[i].Summary, maxArtifactSummaryBytes)
		}
		nodes[nodeID] = s
	}
	cp := &Checkpoint{
		Version:             CheckpointVersion,
		Revision:            revision,
		ID:                  id,
		Workspace:           strings.TrimSpace(workspace),
		PolicyIsolationMode: strings.TrimSpace(isolationMode),
		PlanDigest:          r.graph.Digest(),
		ApprovedDigest:      r.options.ApprovedDigest,
		CreatedAt:           createdAt.UTC(),
		UpdatedAt:           now.UTC(),
		Spec:                r.graph.Spec(),
		Budget:              r.options.Budget,
		Used:                r.used,
		Generation:          r.generation,
		Cancelled:           r.cancelled,
		Nodes:               nodes,
	}
	if r.active != nil {
		cp.ActiveNode = r.active.Node
		cp.ActiveReserved = r.active.Reserved
	}
	return cp
}

// Save atomically writes cp to disk, refusing to overwrite a newer revision.
func (s *FileStore) Save(ctx context.Context, cp *Checkpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cp == nil || !validID(cp.ID) {
		return fmt.Errorf("%w: invalid checkpoint ID", ErrCorruptCheckpoint)
	}
	if holdsSecret(cp.Spec) {
		return ErrSecretInPlan
	}
	sanitized := sanitizeCheckpoint(*cp)
	data, err := json.Marshal(&sanitized)
	if err != nil {
		return fmt.Errorf("encode checkpoint: %w", err)
	}
	if len(data) > s.maxBytes {
		return fmt.Errorf("%w: checkpoint is %d bytes, over %d limit", ErrCorruptCheckpoint, len(data), s.maxBytes)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(s.dir, sanitized.ID+".json")
	if existingData, readErr := readLimitedFile(path, s.maxBytes); readErr == nil {
		if existing, decErr := decodeCheckpoint(existingData); decErr == nil {
			if checkpointIsNewer(existing, &sanitized) {
				return nil
			}
		}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create graph checkpoint dir: %w", err)
	}
	if err := atomicfile.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write graph checkpoint: %w", err)
	}
	return s.pruneLocked()
}

// Load reads and structurally validates one checkpoint record.
func (s *FileStore) Load(ctx context.Context, id string) (*Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validID(id) {
		return nil, fmt.Errorf("%w: invalid checkpoint ID %q", ErrCorruptCheckpoint, id)
	}
	data, err := readLimitedFile(filepath.Join(s.dir, id+".json"), s.maxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrCheckpointNotFound
	}
	if err != nil {
		return nil, err
	}
	return decodeCheckpoint(data)
}

// Latest returns the most recently updated valid checkpoint, skipping corrupt
// files so one damaged file cannot block recovery of an earlier valid run.
func (s *FileStore) Latest(ctx context.Context) (*Checkpoint, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrCheckpointNotFound
	}
	if err != nil {
		return nil, err
	}
	type item struct {
		id  string
		mod int64
	}
	var items []item
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !validID(id) {
			continue
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			items = append(items, item{id: id, mod: info.ModTime().UnixNano()})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod > items[j].mod })
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cp, loadErr := s.Load(ctx, it.id)
		if loadErr == nil {
			return cp, nil
		}
	}
	return nil, ErrCheckpointNotFound
}

func (s *FileStore) pruneLocked() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	type item struct {
		path string
		mod  int64
	}
	var items []item
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			items = append(items, item{path: filepath.Join(s.dir, entry.Name()), mod: info.ModTime().UnixNano()})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod > items[j].mod })
	if len(items) <= s.maxRuns {
		return nil
	}
	for _, it := range items[s.maxRuns:] {
		if err := os.Remove(it.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func readLimitedFile(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrCorruptCheckpoint, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrCorruptCheckpoint, maxBytes)
	}
	return data, nil
}

func decodeCheckpoint(data []byte) (*Checkpoint, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cp Checkpoint
	if err := dec.Decode(&cp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptCheckpoint, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data", ErrCorruptCheckpoint)
	}
	if err := checkCheckpointVersion(&cp); err != nil {
		return nil, err
	}
	if !validID(cp.ID) || cp.PlanDigest == "" || len(cp.Nodes) == 0 {
		return nil, fmt.Errorf("%w: incomplete checkpoint", ErrCorruptCheckpoint)
	}
	if cp.Used.ModelRequests < 0 || cp.Used.Tokens < 0 || cp.Used.ToolCalls < 0 ||
		cp.Budget.ModelRequests <= 0 || cp.Budget.Tokens <= 0 || cp.Budget.ToolCalls < 0 {
		return nil, fmt.Errorf("%w: invalid budget or usage counters", ErrCorruptCheckpoint)
	}
	return &cp, nil
}

func checkpointIsNewer(saved, candidate *Checkpoint) bool {
	if saved.Revision > 0 || candidate.Revision > 0 {
		return saved.Revision > candidate.Revision
	}
	return saved.UpdatedAt.After(candidate.UpdatedAt)
}

func sanitizeCheckpoint(cp Checkpoint) Checkpoint {
	nodes := make(map[string]NodeStatus, len(cp.Nodes))
	for id, st := range cp.Nodes {
		st.Reason = redactBound(st.Reason, maxArtifactSummaryBytes)
		st.Evidence = sanitizeEvidence(st.Evidence)
		st.Assessments = slices.Clone(st.Assessments)
		for i := range st.Assessments {
			st.Assessments[i].Note = redactBound(st.Assessments[i].Note, maxArtifactSummaryBytes)
		}
		if len(st.Artifacts) > 0 {
			arts := slices.Clone(st.Artifacts)
			for i := range arts {
				arts[i].Ref = redactBound(arts[i].Ref, 256)
				arts[i].Provenance = redactBound(arts[i].Provenance, 256)
				arts[i].WorkspaceScope = redactBound(arts[i].WorkspaceScope, 256)
				arts[i].WorkspacePath = redactBound(arts[i].WorkspacePath, 256)
				arts[i].Version = redactBound(arts[i].Version, 128)
				arts[i].Summary = redactBound(arts[i].Summary, maxArtifactSummaryBytes)
			}
			st.Artifacts = arts
		}
		nodes[id] = st
	}
	cp.Nodes = nodes
	return cp
}

// holdsSecret reports whether redaction would change any plan text. The plan
// digest covers that text, so a redacted copy could never be restored.
func holdsSecret(spec Spec) bool {
	texts := []string{spec.Goal}
	for _, n := range spec.Nodes {
		texts = append(texts, n.Objective)
		texts = append(texts, n.Criteria...)
		texts = append(texts, n.RequiredReads...)
	}
	return slices.ContainsFunc(texts, func(s string) bool { return redact.Secrets(s) != s })
}

// RestoreRun validates an untrusted Checkpoint against the current workspace,
// tool capabilities, isolation policy, and plan digest, then reconciles any
// interrupted in-flight work conservatively:
//   - A succeeded node without complete proof, or whose dependencies did not
//     succeed, is rejected as corrupt.
//   - A succeeded node whose artifact was process-ephemeral without a durable
//     workspace path is invalidated so stale handles cannot satisfy consumers.
//   - An in-flight read-only node (`running` or `verifying`) charges its
//     reserved budget conservatively and becomes `pending` (if attempts remain)
//     or `failed`.
//   - An in-flight mutating node (`write` or `external`) becomes `interrupted`
//     and blocks its dependants — it is never marked succeeded or replayed.
func RestoreRun(cp *Checkpoint, opts RestoreOptions) (*Run, error) {
	if cp == nil {
		return nil, fmt.Errorf("%w: nil checkpoint", ErrCorruptCheckpoint)
	}
	if err := checkCheckpointVersion(cp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cp.Workspace) != strings.TrimSpace(opts.Workspace) {
		return nil, fmt.Errorf("%w: saved %q != current %q", ErrWorkspaceMismatch, cp.Workspace, opts.Workspace)
	}
	if opts.Budget.ModelRequests <= 0 || opts.Budget.Tokens <= 0 || opts.Budget.ToolCalls < 0 {
		return nil, errors.New("restore task graph: a current run budget is required")
	}
	if cp.PolicyIsolationMode == "strict" && opts.PolicyIsolationMode != "strict" {
		return nil, ErrPolicyChanged
	}
	g, err := New(cp.Spec, opts.Limits)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptCheckpoint, err)
	}
	if g.Digest() != cp.PlanDigest {
		return nil, fmt.Errorf("%w: plan digest mismatch", ErrCorruptCheckpoint)
	}
	if len(cp.Nodes) != len(g.Order()) {
		return nil, fmt.Errorf("%w: node count mismatch", ErrCorruptCheckpoint)
	}

	run, err := NewRun(g, Options{
		Budget:         opts.Budget,
		AllowedTools:   opts.AllowedTools,
		ReadOnlyTools:  opts.ReadOnlyTools,
		ApprovedDigest: opts.ApprovedDigest,
		Deadline:       opts.Deadline,
	})
	if err != nil {
		return nil, err
	}
	run.used = cp.Used
	run.generation = max(0, cp.Generation)
	run.cancelled = cp.Cancelled

	for _, id := range g.Order() {
		saved, ok := cp.Nodes[id]
		if !ok {
			return nil, fmt.Errorf("%w: missing status for node %q", ErrCorruptCheckpoint, id)
		}
		node, _ := g.Node(id)
		if saved.Attempts < 0 || saved.Attempts > max(1, node.MaxAttempts)+1 {
			return nil, fmt.Errorf("%w: node %q invalid attempts %d", ErrCorruptCheckpoint, id, saved.Attempts)
		}
		st := &NodeStatus{
			State:       saved.State,
			Reason:      redactBound(saved.Reason, maxArtifactSummaryBytes),
			Attempts:    saved.Attempts,
			Evidence:    sanitizeEvidence(saved.Evidence),
			Artifacts:   slices.Clone(saved.Artifacts),
			Code:        saved.Code,
			Assessments: sanitizeAssessments(saved.Assessments, len(node.Criteria)),
			Reads:       sanitizeReads(saved.Reads),
		}
		switch st.State {
		case StatePending:
		case StateRunning, StateVerifying:
			if saved.Attempts == 0 {
				return nil, fmt.Errorf("%w: active node %q has 0 attempts", ErrCorruptCheckpoint, id)
			}
			// Account interrupted reservation conservatively if this was the active node.
			if cp.ActiveNode == id {
				run.used = add(run.used, cp.ActiveReserved)
			}
			if node.Effect != EffectRead {
				st.State = StateInterrupted
				st.Reason = "interrupted during mutating execution; reconcile workspace and operation journal"
			} else if st.Attempts < max(1, node.MaxAttempts) {
				st.State = StatePending
				st.Reason = "interrupted before completion; scheduled for clean read retry"
			} else {
				st.State = StateFailed
				st.Reason = "interrupted with no attempts remaining"
			}
		case StateSucceeded:
			if st.Attempts <= 0 {
				return nil, fmt.Errorf("%w: succeeded node %q has 0 attempts", ErrCorruptCheckpoint, id)
			}
			if _, problem := missingProof(node, Outcome{State: StateSucceeded, Evidence: st.Evidence, Assessments: st.Assessments, Reads: st.Reads, Artifacts: st.Artifacts}); problem != "" {
				return nil, fmt.Errorf("%w: succeeded node %q missing proof: %s", ErrCorruptCheckpoint, id, problem)
			}
			for _, dep := range node.DependsOn {
				if run.nodes[dep].State != StateSucceeded {
					return nil, fmt.Errorf("%w: succeeded node %q depends on non-succeeded %q", ErrCorruptCheckpoint, id, dep)
				}
			}
		case StateFailed, StateBlocked, StateWaitingForInput, StateCancelled, StateInterrupted, StateBudgetExhausted, StateVerificationUnavailable:
		default:
			return nil, fmt.Errorf("%w: unknown node state %q", ErrCorruptCheckpoint, st.State)
		}
		run.nodes[id] = st
	}
	run.blockDependants()
	if !run.cancelled {
		// Decided on the restored states: a consumer that the restart failed
		// or blocked will not run, so it needs nothing. A producer that has to
		// run again needs its own inputs in turn, so consumers are settled
		// before producers: in reverse of the dependency order.
		for _, id := range slices.Backward(g.Order()) {
			st := run.nodes[id]
			if st.State == StateSucceeded && slices.ContainsFunc(st.Artifacts, func(art Artifact) bool {
				return art.Ephemeral && strings.TrimSpace(art.WorkspacePath) == "" && run.StillNeeded(id+"/"+art.Name)
			}) {
				_ = run.Invalidate(id, "ephemeral artifact unavailable after restart")
			}
		}
	}
	return run, nil
}
