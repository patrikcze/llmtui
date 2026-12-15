package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
	"github.com/patrikcze/llmtui/internal/tools"
)

type mlxAgentStep struct {
	text      string
	toolCalls []provider.ToolCall
	err       error
}

// scriptedMLXRuntime implements embedded.Runtime plus the optional MLX
// capability and fingerprint interfaces so /agent tests exercise the real
// embedded.Provider MLX path end to end.
type scriptedMLXRuntime struct {
	mu          sync.Mutex
	nativeTools bool
	steps       []mlxAgentStep
	requests    []embedded.GenRequest
}

func (r *scriptedMLXRuntime) Probe(embedded.Options) error { return nil }

func (r *scriptedMLXRuntime) Load(_ context.Context, opts embedded.Options, _ func(string)) (embedded.ModelMeta, error) {
	return embedded.ModelMeta{
		Name:         filepath.Base(opts.ModelPath),
		Architecture: "Qwen3ForCausalLM",
		Quantization: "mlx",
		NCtxTrain:    32768,
		ContextSize:  8192,
		HasTemplate:  true,
	}, nil
}

func (r *scriptedMLXRuntime) Generate(_ context.Context, req embedded.GenRequest, emit func(embedded.GenDelta)) (embedded.GenResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	// Handle the agent's isolated task-contract request separately from the
	// executor/verifier script, matching scriptedAgentProvider.
	if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "You establish a task contract") {
		r.mu.Unlock()
		emit(embedded.GenDelta{
			Kind: embedded.DeltaText,
			Text: `{"criteria":["complete the requested task"],"needs_user_input":false,"question":"","user_options":[]}`,
		})
		return embedded.GenResult{PromptTokens: 16, CompletionTokens: 12, CachedPromptKnown: true}, nil
	}
	if len(r.steps) == 0 {
		r.mu.Unlock()
		return embedded.GenResult{}, errors.New("scripted MLX runtime exhausted")
	}
	step := r.steps[0]
	r.steps = r.steps[1:]
	r.mu.Unlock()

	if step.err != nil {
		return embedded.GenResult{PromptTokens: 20}, step.err
	}
	if step.text != "" {
		emit(embedded.GenDelta{Kind: embedded.DeltaText, Text: step.text})
	}
	return embedded.GenResult{
		PromptTokens:       32,
		CachedPromptTokens: 16,
		CachedPromptKnown:  true,
		CompletionTokens:   10,
		ToolCalls:          step.toolCalls,
	}, nil
}

func (r *scriptedMLXRuntime) Close() error { return nil }

func (r *scriptedMLXRuntime) ModelCapabilities(embedded.Options) embedded.RuntimeCapabilities {
	return embedded.RuntimeCapabilities{
		NativeTools:   r.nativeTools,
		Architecture:  "Qwen3ForCausalLM",
		ContextWindow: 32768,
	}
}

func (r *scriptedMLXRuntime) FingerprintFields(embedded.Options) []string {
	return []string{"mlx", "sha256:test", "qwen3-vl-instruct", "qwen3", "sums"}
}

func newMLXAgentModel(t *testing.T, nativeTools bool, steps ...mlxAgentStep) (*Model, *scriptedMLXRuntime, string) {
	t.Helper()
	workspace := t.TempDir()
	modelDir := filepath.Join(t.TempDir(), "Qwen3-4B-Instruct-2507-4bit")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rt := &scriptedMLXRuntime{nativeTools: nativeTools, steps: append([]mlxAgentStep(nil), steps...)}
	prov := embedded.New("local-mlx", embedded.Options{
		Engine:      embedded.EngineMLX,
		ModelPath:   modelDir,
		ContextSize: 8192,
	}, func() embedded.Runtime { return rt })
	t.Cleanup(func() { _ = prov.Close() })

	m := newTestModel(t)
	m.prov = prov
	m.model = modelDir
	m.cfg.DefaultProvider = "local-mlx"
	if m.cfg.Providers == nil {
		m.cfg.Providers = map[string]config.ProviderConfig{}
	}
	m.cfg.Providers["local-mlx"] = config.ProviderConfig{
		Type:        "embedded",
		Engine:      "mlx",
		ModelPath:   modelDir,
		ContextSize: 8192,
	}
	m.toolsOn = true
	m.toolsNative = nativeTools
	m.toolsAutoApprove = false
	m.toolRunner = tools.NewRunner(workspace, 64)
	m.agentOn = true
	m.cfg.Agent.Verifier.Enabled = true
	m.cfg.Agent.Verifier.Mode = "always"
	m.cfg.Agent.Verifier.Timeout = "1s"
	m.cfg.Agent.Verifier.MaxTokens = 256
	m.cfg.Agent.Verifier.MaxAttempts = 2
	m.cfg.Agent.Persist = false
	m.agentLoop.store = nil
	return m, rt, workspace
}

func TestMLXAgentToolApprovalAndExecution(t *testing.T) {
	m, rt, workspace := newMLXAgentModel(t, true,
		// Worker returns no tool-call ID (matching Ollama's qwen3 parser);
		// the TUI assigns a session-unique ID before requesting approval.
		mlxAgentStep{toolCalls: []provider.ToolCall{{
			Name:      tools.ToolWriteFile,
			Arguments: `{"path":"note.txt","content":"written via mlx"}`,
		}}},
		mlxAgentStep{text: "Created note.txt with the requested content."},
		mlxAgentStep{text: verifierJSON("passed", "note.txt created and verified", "", false, false)},
	)

	driveAgentCommands(t, m, m.startVerifiedRun("create note.txt with a greeting", nil))

	if len(m.pendingCalls) != 1 || m.pendingCalls[0].Tool != tools.ToolWriteFile {
		t.Fatalf("expected pending write_file approval, got %+v", m.pendingCalls)
	}
	if m.pendingCalls[0].ID == "" {
		t.Fatal("TUI did not assign a tool-call ID for MLX call with empty worker ID")
	}
	assignedID := m.pendingCalls[0].ID
	if _, err := os.Stat(filepath.Join(workspace, "note.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("note.txt existed before user approval: err=%v", err)
	}

	driveAgentCommands(t, m, m.resolveApproval(approvalYes))

	data, err := os.ReadFile(filepath.Join(workspace, "note.txt"))
	if err != nil || string(data) != "written via mlx" {
		t.Fatalf("note.txt = %q, err=%v", string(data), err)
	}
	if m.agentLoop.run == nil || m.agentLoop.run.Status != agent.DecisionDone {
		t.Fatalf("agent run status = %+v, want done", m.agentLoop.run)
	}
	// Verify the tool result sent back to MLX carried the TUI-assigned ID.
	rt.mu.Lock()
	defer rt.mu.Unlock()
	foundToolResult := false
	for _, req := range rt.requests {
		for _, msg := range req.Messages {
			if msg.Role == provider.RoleTool && msg.ToolCallID == assignedID {
				foundToolResult = true
			}
		}
	}
	if !foundToolResult {
		t.Fatalf("no follow-up MLX request carried tool result for assigned ID %q", assignedID)
	}
}

func TestMLXAgentMalformedToolCallRecovery(t *testing.T) {
	m, _, workspace := newMLXAgentModel(t, true,
		mlxAgentStep{err: &embedded.MalformedToolCallError{Format: embedded.ToolFormat("mlx/qwen3")}},
		mlxAgentStep{text: "```tool write_file recovered.txt\nrecovered content\n```"},
		mlxAgentStep{text: "Wrote recovered.txt after recovery."},
		mlxAgentStep{text: verifierJSON("passed", "recovered.txt written", "", false, false)},
	)

	driveAgentCommands(t, m, m.startVerifiedRun("write recovered.txt", nil))

	if len(m.pendingCalls) != 1 || m.pendingCalls[0].Tool != tools.ToolWriteFile {
		t.Fatalf("malformed MLX call did not recover to pending write_file: pending=%+v err=%q", m.pendingCalls, m.errText)
	}
	driveAgentCommands(t, m, m.resolveApproval(approvalYes))

	data, err := os.ReadFile(filepath.Join(workspace, "recovered.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "recovered content" {
		t.Fatalf("recovered.txt = %q, err=%v", string(data), err)
	}
	if m.agentLoop.run == nil || m.agentLoop.run.Status != agent.DecisionDone {
		t.Fatalf("agent run = %+v, want done", m.agentLoop.run)
	}
}

func TestMLXAgentDuplicateCallPrevention(t *testing.T) {
	m, _, workspace := newMLXAgentModel(t, true,
		// Five identical read_file calls with empty worker IDs; read_file is
		// auto-executed so the progress ledger observes identical results and
		// blocks the repeat, then terminates the run as no_progress on the
		// second consecutive block.
		mlxAgentStep{toolCalls: []provider.ToolCall{{Name: tools.ToolReadFile, Arguments: `{"path":"README.md"}`}}},
		mlxAgentStep{toolCalls: []provider.ToolCall{{Name: tools.ToolReadFile, Arguments: `{"path":"README.md"}`}}},
		mlxAgentStep{toolCalls: []provider.ToolCall{{Name: tools.ToolReadFile, Arguments: `{"path":"README.md"}`}}},
		mlxAgentStep{toolCalls: []provider.ToolCall{{Name: tools.ToolReadFile, Arguments: `{"path":"README.md"}`}}},
		mlxAgentStep{toolCalls: []provider.ToolCall{{Name: tools.ToolReadFile, Arguments: `{"path":"README.md"}`}}},
	)
	m.toolsAutoApprove = true
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("unchanged content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	driveAgentCommands(t, m, m.startVerifiedRun("inspect README.md and summarize", nil))

	if m.agentLoop.run == nil || m.agentLoop.run.Status != agent.DecisionNoProgress {
		t.Fatalf("agent run status = %+v, want no_progress on repeated identical MLX tool calls", m.agentLoop.run)
	}
	if !strings.Contains(m.notice, "no_progress") && !strings.Contains(m.notice, "Repeated tool call blocked") {
		t.Fatalf("notice = %q, want repeat-block/no_progress explanation", m.notice)
	}
}

func TestMLXAgentUnverifiedPairUsesFencedProtocol(t *testing.T) {
	m, rt, workspace := newMLXAgentModel(t, false,
		mlxAgentStep{text: "```tool write_file fenced.txt\nfenced body\n```"},
		mlxAgentStep{text: "Created fenced.txt."},
		mlxAgentStep{text: verifierJSON("passed", "fenced.txt created", "", false, false)},
	)
	// Even if toolsNative starts true, refreshToolsMode/capabilities for an
	// unverified MLX pair must not send native tool definitions.
	m.toolsNative = true

	driveAgentCommands(t, m, m.startVerifiedRun("create fenced.txt", nil))

	if len(m.pendingCalls) != 1 || m.pendingCalls[0].Tool != tools.ToolWriteFile {
		t.Fatalf("fenced call did not reach approval: %+v err=%q", m.pendingCalls, m.errText)
	}
	driveAgentCommands(t, m, m.resolveApproval(approvalYes))

	data, err := os.ReadFile(filepath.Join(workspace, "fenced.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "fenced body" {
		t.Fatalf("fenced.txt = %q, err=%v", string(data), err)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for i, req := range rt.requests {
		if len(req.Tools) != 0 {
			t.Fatalf("request %d sent %d native tools to an unverified MLX model", i, len(req.Tools))
		}
	}
}
