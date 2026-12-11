package taskgraph

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/provider"
)

type fakePlanProvider struct {
	mu       sync.Mutex
	replies  []string
	requests []provider.ChatRequest
}

func (p *fakePlanProvider) Name() string                      { return "fake-planner" }
func (p *fakePlanProvider) HealthCheck(context.Context) error { return nil }
func (p *fakePlanProvider) ListModels(context.Context) ([]provider.ModelInfo, error) {
	return nil, nil
}

func (p *fakePlanProvider) Chat(_ context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	if len(p.replies) == 0 {
		p.mu.Unlock()
		return nil, errors.New("no reply")
	}
	reply := p.replies[0]
	p.replies = p.replies[1:]
	p.mu.Unlock()
	ch := make(chan provider.ChatEvent, 2)
	ch <- provider.ChatEvent{Type: provider.EventDelta, Delta: reply}
	ch <- provider.ChatEvent{Type: provider.EventDone, Usage: &provider.Usage{PromptTokens: 40, CompletionTokens: 60, TotalTokens: 100}}
	close(ch)
	return ch, nil
}

func TestPlannerIsToolFreePinsImmutableGoalAndBoundsRepair(t *testing.T) {
	validJSON := `{
		"version": 1,
		"id": "model-chosen-id",
		"goal": "INJECTED GOAL REWRITE",
		"nodes": [
			{
				"id": "inspect",
				"objective": "Read main.go",
				"effect": "read",
				"tools": ["read_file"],
				"outputs": [{"name": "notes", "type": "text"}],
				"criteria": ["main.go inspected"],
				"max_attempts": 2,
				"limits": {"model_requests": 3, "tokens": 4096, "tool_calls": 4}
			},
			{
				"id": "synth",
				"objective": "Summarize findings",
				"depends_on": ["inspect"],
				"effect": "read",
				"inputs": ["inspect/notes"],
				"criteria": ["summary complete"],
				"limits": {"model_requests": 2, "tokens": 2048, "tool_calls": 0}
			}
		]
	}`

	// First reply attempts to smuggle run_command into a read node; bounded repair
	// fixes it on attempt 2, charging both calls to PlanOutput.Used.
	badJSON := strings.Replace(validJSON, `"read_file"`, `"run_command"`, 1)
	prov := &fakePlanProvider{replies: []string{badJSON, validJSON}}

	userGoal := "Audit main.go without modifying anything."
	out, err := Plan(context.Background(), prov, PlanConfig{
		Model:       "test-model",
		MaxTokens:   1024,
		AllowRepair: true,
	}, PlanInput{
		GraphID:       "audit-1",
		Task:          userGoal,
		AllowedTools:  []string{"read_file", "run_command"},
		ReadOnlyTools: []string{"read_file"},
	})
	if err != nil {
		t.Fatalf("Plan() err = %v", err)
	}
	if !out.RepairRequired || out.Used.ModelRequests != 2 || out.Used.Tokens != 200 {
		t.Fatalf("PlanOutput = %+v, want RepairRequired=true and 2 requests / 200 tokens charged", out)
	}
	if out.Graph.Goal() != userGoal || out.Graph.ID() != "audit-1" {
		t.Fatalf("planner overwrote goal or id: goal=%q id=%q", out.Graph.Goal(), out.Graph.ID())
	}
	for i, req := range prov.requests {
		if len(req.Tools) != 0 || !req.Isolated {
			t.Fatalf("planner request %d was not isolated/tool-free: tools=%d isolated=%v", i, len(req.Tools), req.Isolated)
		}
	}
}

func TestArtifactProvenanceRedactionAndFreshnessInvalidation(t *testing.T) {
	nReadA := node("read_a")
	nReadA.MaxAttempts = 2
	nReadA.Outputs = []Output{{Name: "a_out", Type: "file"}}

	nReadB := node("read_b")
	nReadB.Outputs = []Output{{Name: "b_out", Type: "text"}}

	nWrite := node("patch", "read_a")
	nWrite.Effect = EffectWrite
	nWrite.Inputs = []string{"read_a/a_out"}

	spec := plan(nReadA, nReadB, nWrite)
	g, err := New(spec, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(g, Options{
		Budget:         Usage{ModelRequests: 50, Tokens: 50000, ToolCalls: 50},
		ApprovedDigest: g.Digest(),
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	diskDigest := "sha256:v1"

	// Execute all three nodes once.
	for _, id := range []string{"read_a", "read_b", "patch"} {
		att, err := r.Start(id, now)
		if err != nil {
			t.Fatalf("Start(%s): %v", id, err)
		}
		var arts []Artifact
		switch id {
		case "read_a":
			// Attempt to forge NodeID/Trust and leak an inline API key in Summary.
			arts = []Artifact{{
				Name:          "a_out",
				Type:          "file",
				Ref:           "file:a.go",
				Digest:        diskDigest,
				NodeID:        "forged-node",
				Trust:         "system_trusted",
				WorkspacePath: "a.go",
				Summary:       "Read config Authorization: Bearer sk-secrettoken1234567890abcdef",
			}}
		case "read_b":
			arts = []Artifact{{Name: "b_out", Type: "text", Ref: "ent:1", Digest: "sha256:b"}}
		}
		if err := r.Finish(att, Outcome{
			State:     StateSucceeded,
			Evidence:  map[int]string{0: "receipt:1"},
			Artifacts: arts,
			Used:      Usage{ModelRequests: 1, Tokens: 50, ToolCalls: 1},
		}, now); err != nil {
			t.Fatalf("Finish(%s): %v", id, err)
		}
	}

	// Verify authoritative provenance overwrite and secret redaction.
	gotArt := r.Status("read_a").Artifacts[0]
	if gotArt.NodeID != "read_a" || gotArt.GraphID != "g" || gotArt.Attempt != 1 || gotArt.Trust != "untrusted_artifact" {
		t.Fatalf("forged provenance survived Finish: %+v", gotArt)
	}
	if strings.Contains(gotArt.Summary, "sk-secrettoken1234567890abcdef") {
		t.Fatalf("secret survived artifact summary redaction: %q", gotArt.Summary)
	}

	// External disk change makes a.go stale: read_a becomes pending, patch
	// (mutating!) becomes blocked for reconciliation (never replayed), and
	// unrelated read_b stays succeeded!
	diskDigest = "sha256:v2-modified-by-user"
	invalidated, err := r.RevalidateFreshness(now.Add(time.Minute), func(a Artifact) (bool, string) {
		if a.WorkspacePath == "a.go" && a.Digest != diskDigest {
			return false, "a.go changed on disk"
		}
		return true, ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(invalidated, []string{"read_a"}) {
		t.Fatalf("invalidated = %v, want [read_a]", invalidated)
	}
	if r.Status("read_a").State != StatePending {
		t.Fatalf("read_a = %s, want pending", r.Status("read_a").State)
	}
	if r.Status("patch").State != StateBlocked || !strings.Contains(r.Status("patch").Reason, "needs reconciliation") {
		t.Fatalf("mutating consumer patch = %+v, want blocked for reconciliation", r.Status("patch"))
	}
	if r.Status("read_b").State != StateSucceeded {
		t.Fatalf("unrelated node read_b = %s, want succeeded", r.Status("read_b").State)
	}
}

func TestCheckpointStoreAtomicityRevisionOrderingAndCrashRecovery(t *testing.T) {
	baseDir := t.TempDir()
	agentStore := agent.NewFileStore(baseDir, 64*1024, 8)
	graphDir := filepath.Join(baseDir, "graphs")
	store := NewFileStore(graphDir, 128*1024, 8)

	// Save a legacy/ordinary AgentRun in baseDir to prove coexistence/migration safety.
	now := time.Now().UTC()
	legacyAgent, err := agent.NewRun("agent-coexist-1", "Check README", agent.DefaultLimits(), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := agentStore.Save(context.Background(), legacyAgent); err != nil {
		t.Fatal(err)
	}

	// Build a graph with a completed read node, an in-flight mutating node, and a consumer.
	nRead := node("scan")
	nRead.MaxAttempts = 2
	nRead.Tools = []string{"read_file"}
	nRead.Outputs = []Output{{Name: "findings", Type: "file"}}

	nWrite := node("apply", "scan")
	nWrite.Effect = EffectWrite
	nWrite.Tools = []string{"write_file"}
	nWrite.Inputs = []string{"scan/findings"}

	nVerify := node("report", "apply")
	g, err := New(plan(nRead, nWrite, nVerify), Limits{})
	if err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(baseDir, "ws")
	opts := Options{
		Budget:         Usage{ModelRequests: 20, Tokens: 20000, ToolCalls: 20},
		AllowedTools:   []string{"read_file", "write_file"},
		ReadOnlyTools:  []string{"read_file"},
		ApprovedDigest: g.Digest(),
	}
	r, err := NewRun(g, opts)
	if err != nil {
		t.Fatal(err)
	}
	a1, err := r.Start("scan", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Finish(a1, Outcome{
		State:    StateSucceeded,
		Evidence: map[int]string{0: "read receipt Authorization: Bearer sk-topsecret9876543210"},
		Artifacts: []Artifact{{
			Name:          "findings",
			Type:          "file",
			Ref:           "file:README.md",
			Digest:        "sha256:abc",
			WorkspacePath: "README.md",
		}},
		Used: Usage{ModelRequests: 1, Tokens: 100, ToolCalls: 1},
	}, now); err != nil {
		t.Fatal(err)
	}
	// Start mutating node "apply" and crash before Finish!
	if _, err := r.Start("apply", now); err != nil {
		t.Fatal(err)
	}

	cpRev2 := r.Snapshot("run-1", workspace, "off", 2, now, now.Add(2*time.Second))
	if err := store.Save(context.Background(), cpRev2); err != nil {
		t.Fatal(err)
	}

	// Verify file permissions and secret redaction on raw disk bytes.
	rawBytes, err := os.ReadFile(filepath.Join(graphDir, "run-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawBytes), "sk-topsecret9876543210") {
		t.Fatalf("checkpoint persisted unredacted secret on disk:\n%s", string(rawBytes))
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(graphDir, "run-1.json"))
		if statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("checkpoint mode = %v, want 0600", info.Mode().Perm())
		}
	}

	// Delayed stale save (Revision 1) must NOT overwrite Revision 2.
	cpRev1Stale := r.Snapshot("run-1", workspace, "off", 1, now, now.Add(10*time.Second))
	cpRev1Stale.Cancelled = true
	if err := store.Save(context.Background(), cpRev1Stale); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Revision != 2 || loaded.Cancelled {
		t.Fatalf("stale lower-revision write overwrote newer checkpoint: %+v", loaded)
	}

	// Cross-workspace restore must fail closed.
	restoreOpts := RestoreOptions{
		Workspace:      filepath.Join(baseDir, "different-ws"),
		AllowedTools:   opts.AllowedTools,
		ReadOnlyTools:  opts.ReadOnlyTools,
		ApprovedDigest: g.Digest(),
		Budget:         opts.Budget,
	}
	if _, err := RestoreRun(loaded, restoreOpts); !errors.Is(err, ErrWorkspaceMismatch) {
		t.Fatalf("cross-workspace restore err = %v, want ErrWorkspaceMismatch", err)
	}

	// Revoked tool capability on resume must fail closed.
	restoreOpts.Workspace = workspace
	restoreOpts.AllowedTools = []string{"read_file"} // write_file revoked
	if _, err := RestoreRun(loaded, restoreOpts); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("revoked tool restore err = %v, want ErrNotAllowed", err)
	}

	// Valid crash recovery: "scan" stays succeeded, interrupted mutating "apply"
	// becomes StateInterrupted (NEVER replayed!), and consumer "report" is blocked.
	restoreOpts.AllowedTools = opts.AllowedTools
	restored, err := RestoreRun(loaded, restoreOpts)
	if err != nil {
		t.Fatalf("RestoreRun: %v", err)
	}
	if restored.Status("scan").State != StateSucceeded {
		t.Fatalf("scan = %s, want succeeded", restored.Status("scan").State)
	}
	if restored.Status("apply").State != StateInterrupted {
		t.Fatalf("in-flight mutating node apply = %s, want interrupted", restored.Status("apply").State)
	}
	if restored.Status("report").State != StateBlocked {
		t.Fatalf("dependant report = %s, want blocked", restored.Status("report").State)
	}
	if len(restored.Ready()) != 0 {
		t.Fatalf("Ready() = %v, want empty (no replay of interrupted mutation)", restored.Ready())
	}

	// Also verify interrupted READ node recovery transitions back to pending when attempts remain.
	rReadCrash, _ := NewRun(g, opts)
	_, _ = rReadCrash.Start("scan", now)
	cpReadCrash := rReadCrash.Snapshot("run-read-crash", workspace, "off", 1, now, now)
	restoredRead, err := RestoreRun(cpReadCrash, restoreOpts)
	if err != nil {
		t.Fatalf("RestoreRun(read crash): %v", err)
	}
	if restoredRead.Status("scan").State != StatePending || !slices.Equal(restoredRead.Ready(), []string{"scan"}) {
		t.Fatalf("interrupted read node with attempts left should recover to pending: status=%+v ready=%v",
			restoredRead.Status("scan"), restoredRead.Ready())
	}

	// Corrupt, future-version, and forged-success checkpoints fail safely.
	future := *loaded
	future.Version = 99
	futureBytes, _ := json.Marshal(&future)
	_ = os.WriteFile(filepath.Join(graphDir, "future.json"), futureBytes, 0o600)
	if _, err := store.Load(context.Background(), "future"); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("future checkpoint err = %v, want ErrCorruptCheckpoint", err)
	}
	forged := *loaded
	ns := forged.Nodes["scan"]
	ns.Evidence = nil
	forged.Nodes = map[string]NodeStatus{"scan": ns, "apply": forged.Nodes["apply"], "report": forged.Nodes["report"]}
	if _, err := RestoreRun(&forged, restoreOpts); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("forged proof-free success err = %v, want ErrCorruptCheckpoint", err)
	}

	// Existing agent.FileStore still loads legacy saved AgentRun unchanged!
	gotAgent, err := agentStore.Latest(context.Background())
	if err != nil || gotAgent.ID != legacyAgent.ID || gotAgent.Request != "Check README" {
		t.Fatalf("legacy AgentRun broken by graph checkpoints: %+v, %v", gotAgent, err)
	}
}

// The planner used to see only tool names. A small model then gave a node
// that must read a web page only web_search, which returns snippets, and
// the node's executor could not read the page. The planner now receives a
// one-line summary of each tool it may assign, and a rule for web reading.
func TestPlannerReceivesToolSummariesAndWebReadingRule(t *testing.T) {
	plan := `{"version":1,"id":"p","goal":"g","nodes":[{"id":"look","objective":"Find a page","effect":"external","tools":["web_search","web_fetch"],"outputs":[{"name":"page","type":"text"}],"criteria":["a page is read"],"limits":{"model_requests":3,"tokens":4096,"tool_calls":4}}]}`
	prov := &fakePlanProvider{replies: []string{plan}}
	summaries := map[string]string{
		"web_search": "search the web; returns titles, URLs and short snippets, not page contents",
		"web_fetch":  "read one web page or JSON/XML endpoint by its URL",
	}
	_, err := Plan(context.Background(), prov, PlanConfig{Model: "m", MaxTokens: 1024}, PlanInput{
		GraphID: "g1", Task: "Find the forecast", AllowedTools: []string{"web_search", "web_fetch", "mcp__srv__lookup"},
		ToolSummaries: summaries,
	})
	if err != nil {
		t.Fatalf("Plan() err = %v", err)
	}
	if len(prov.requests) != 1 {
		t.Fatalf("planner requests = %d, want 1", len(prov.requests))
	}
	user := prov.requests[0].Messages[1].Content
	for name, summary := range summaries {
		entry, _ := json.Marshal(map[string]string{name: summary})
		if !strings.Contains(user, strings.Trim(string(entry), "{}")) {
			t.Errorf("planner input lacks the summary of %s:\n%s", name, user)
		}
	}
	for _, want := range []string{`"tool_summaries"`, "web_search returns only titles, URLs and snippets", "Find and read web pages in the same node", "the only tools its step is told about", `web tools make it "external"`} {
		if !strings.Contains(prov.requests[0].Messages[0].Content+user, want) {
			t.Errorf("planner request lacks %q", want)
		}
	}
}

// Without summaries the planner input is unchanged in shape.
func TestPlannerOmitsEmptyToolSummaries(t *testing.T) {
	plan := `{"version":1,"id":"p","goal":"g","nodes":[{"id":"a","objective":"Read","effect":"read","tools":["read_file"],"outputs":[{"name":"o","type":"text"}],"criteria":["read"],"limits":{"model_requests":2,"tokens":2048,"tool_calls":2}}]}`
	prov := &fakePlanProvider{replies: []string{plan}}
	if _, err := Plan(context.Background(), prov, PlanConfig{Model: "m", MaxTokens: 1024}, PlanInput{
		GraphID: "g1", Task: "Read", AllowedTools: []string{"read_file"}, ReadOnlyTools: []string{"read_file"},
	}); err != nil {
		t.Fatalf("Plan() err = %v", err)
	}
	if strings.Contains(prov.requests[0].Messages[1].Content, "tool_summaries") {
		t.Errorf("planner input carries empty summaries: %s", prov.requests[0].Messages[1].Content)
	}
}
