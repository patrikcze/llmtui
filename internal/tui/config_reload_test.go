package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/cache"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/mcp"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/mock"
	"github.com/patrikcze/llmtui/internal/tools"
)

// closingProvider counts how often it is closed.
type closingProvider struct {
	provider.Provider
	closed atomic.Int32
}

func (p *closingProvider) Close() error { p.closed.Add(1); return nil }

// closingClient is a connected MCP server that counts how often it is closed.
type closingClient struct {
	mcp.Client
	closed atomic.Int32
}

func (c *closingClient) Connect(context.Context) error                 { return nil }
func (c *closingClient) ListTools(context.Context) ([]mcp.Tool, error) { return nil, nil }
func (c *closingClient) Close() error                                  { c.closed.Add(1); return nil }

const (
	goodConfig = "default_provider: local\nproviders:\n  local: {type: mock, default_model: m}\n" +
		"mcp:\n  enabled: true\n  servers:\n    files: {enabled: true, transport: stdio, command: must-not-start}\n"
	badConfig = "default_provider: local\nproviders:\n  local: {type: embedded, engine: warp, default_model: m}\n"
)

func reloadModel(t *testing.T) (*Model, *closingProvider, *closingClient) {
	t.Helper()
	m := newTestModel(t)
	m.cfgPath = filepath.Join(t.TempDir(), "config.yaml")
	m.cfg.Providers = map[string]config.ProviderConfig{"local": {Type: "mock", DefaultModel: "m"}}
	m.cfg.DefaultProvider = "local"
	prov, client := &closingProvider{Provider: mock.New()}, &closingClient{}
	m.prov, m.model = prov, "m"
	m.mcpRegistry = mcp.NewRegistry([]mcp.ServerConfig{{Name: "files", Enabled: true, Transport: mcp.TransportStdio, Command: "x"}},
		func(mcp.ServerConfig) (mcp.Client, error) { return client, nil })
	if err := m.mcpRegistry.Connect(t.Context(), "files"); err != nil {
		t.Fatal(err)
	}
	return m, prov, client
}

func reload(t *testing.T, m *Model, text string) {
	t.Helper()
	// The storage paths stay inside the test.
	dir := t.TempDir()
	text += "chat: {history_dir: " + dir + "/history}\ncache: {path: " + dir + "/cache}\nmemory: {path: " + dir + "/memory.yaml}\nrag: {index_path: " + dir + "/rag}\n"
	if err := os.WriteFile(m.cfgPath, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	driveAgentCommands(t, m, cmdConfig(m, "reload"))
}

func TestReloadRetiresWhatItReplaces(t *testing.T) {
	m, prov, client := reloadModel(t)
	call := tools.Call{Tool: "mcp__files__read", MCPServer: "files", MCPTool: "read", MCPArgs: "{}"}
	m.approvalPolicy.GrantCall(call, time.Now(), time.Hour)
	for range 3 {
		if reload(t, m, goodConfig); m.errText != "" {
			t.Fatal(m.errText)
		}
	}
	if prov.closed.Load() != 1 || client.closed.Load() != 1 {
		t.Errorf("provider closed %d times, MCP server %d times", prov.closed.Load(), client.closed.Load())
	}
	if m.approvalPolicy.Allows(call, time.Now()) {
		t.Error("a permission outlived the server it was given for")
	}
	if s, ok := m.mcpRegistry.Get("files"); !ok || s.Status != mcp.StatusConfigured {
		t.Errorf("the reloaded MCP server is %+v", s)
	}
}

func TestFailedReloadKeepsEverything(t *testing.T) {
	for name, demo := range map[string]bool{"connected": false, "demo mode": true} {
		t.Run(name, func(t *testing.T) {
			m, prov, client := reloadModel(t)
			m.demoMode, m.connected = demo, !demo
			cfg, servers := m.cfg, m.mcpRegistry
			for _, text := range []string{badConfig, "default_provider: gone\nproviders: {}\n", "providers: [\n"} {
				reload(t, m, text)
				if m.cfg != cfg || m.prov != provider.Provider(prov) || m.mcpRegistry != servers || m.demoMode != demo || m.connected == demo {
					t.Fatalf("%q changed the running configuration", text)
				}
				if !strings.Contains(m.errText, "still using "+prov.Name()) || strings.Contains(m.notice, "reloaded") {
					t.Fatalf("error %q, notice %q", m.errText, m.notice)
				}
			}
			if prov.closed.Load() != 0 || client.closed.Load() != 0 {
				t.Error("something in use was closed")
			}
			if reload(t, m, goodConfig); m.errText != "" || m.demoMode || !m.connected || prov.closed.Load() != 1 {
				t.Fatalf("a good file after bad ones: error %q, demo %v, connected %v", m.errText, m.demoMode, m.connected)
			}
		})
	}
}

func TestLateMessagesOfReplacedPartsAreIgnored(t *testing.T) {
	m, prov, _ := reloadModel(t)
	oldServers := m.mcpRegistry
	reload(t, m, goodConfig)
	m.Update(healthMsg{err: errors.New("old server down"), provider: m.prov.Name(), source: prov, initial: true})
	m.Update(contextCapacityMsg{provider: m.prov.Name(), source: prov, model: m.model, capacity: provider.ContextCapacity{TotalSlots: 7}})
	m.Update(mcpConnectMsg{registry: oldServers, server: "files", tools: 3})
	if m.demoMode || !m.connected || m.contextCapacity.TotalSlots == 7 || strings.Contains(m.notice, "connected") {
		t.Fatalf("demo %v, connected %v, capacity %+v, notice %q", m.demoMode, m.connected, m.contextCapacity, m.notice)
	}
}

func TestReloadWaitsForRunningWork(t *testing.T) {
	m, prov, _ := reloadModel(t)
	m.input.SetValue("hello")
	m.Update(kEnter())
	if reload(t, m, goodConfig); prov.closed.Load() != 0 || !strings.Contains(m.errText, "in progress") {
		t.Fatalf("closed %d times, error %q", prov.closed.Load(), m.errText)
	}
}

func TestCachedAnswersStayWithTheirAccount(t *testing.T) {
	m := newTestModel(t)
	dir := t.TempDir()
	m.responseCache = cache.New(dir, time.Hour, 16, true)
	m.cfg.Cache.CacheStreamedResponses = true
	name := m.cfg.ActiveProviderName()
	if name == "" {
		name = "local"
		m.cfg.DefaultProvider = name
	}
	ask := func(key string) string {
		t.Helper()
		m.clearConversation()
		m.cfg.Providers = map[string]config.ProviderConfig{name: {Type: "openai_compatible", BaseURL: "http://127.0.0.1:1", APIKey: key}}
		m.submit("who am I?", nil)
		status := m.lastDebug.CacheStatus
		if m.busy() {
			m.Update(streamEventMsg{gen: m.streamGen, ok: true, event: provider.ChatEvent{Type: provider.EventDelta, Delta: "answer"}})
			m.Update(streamEventMsg{gen: m.streamGen, ok: true, event: provider.ChatEvent{Type: provider.EventDone, Usage: &provider.Usage{TotalTokens: 1}}})
		}
		return status
	}
	for _, step := range []struct{ key, want string }{
		{"synthetic-a", "miss"}, {"synthetic-a", "hit"}, // the same account
		{"synthetic-b", "miss"}, {"synthetic-b", "hit"}, // another, or a rotated key
		{"", "miss"}, {"", "hit"}, // no account
		{"synthetic-a", "hit"},
	} {
		if got := ask(step.key); got != step.want {
			t.Errorf("key %q: %s, want %s", step.key, got, step.want)
		}
	}
	m.personalAppsPrivate.Store(true)
	if got := ask("synthetic-a"); got != "bypass" {
		t.Errorf("a private session: %s", got)
	}
	m.personalAppsPrivate.Store(false)

	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.responseCache = cache.New(filepath.Join(blocked, "cache"), time.Hour, 16, true)
	if got := ask("synthetic-a"); got != "bypass" {
		t.Errorf("accounts that cannot be told apart: %s", got)
	}
}
