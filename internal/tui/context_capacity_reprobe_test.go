package tui

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
)

// loadOnUseProvider is a server like LM Studio that loads a model on its first
// request: until then it cannot say how much context the loaded model admits.
type loadOnUseProvider struct {
	*scriptedAgentProvider
	loaded atomic.Bool
	probes atomic.Int32
}

func (p *loadOnUseProvider) Chat(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	p.loaded.Store(true)
	return p.scriptedAgentProvider.Chat(ctx, req)
}

func (p *loadOnUseProvider) ProbeContextCapacity(context.Context, string) (provider.ContextCapacity, error) {
	p.probes.Add(1)
	if !p.loaded.Load() {
		return provider.ContextCapacity{Backend: "lmstudio", ModelMaxTokens: 131072, Note: `model state is "not-loaded"`}, nil
	}
	return provider.ContextCapacity{Backend: "lmstudio", AdmittedSequenceTokens: 131072, ModelMaxTokens: 131072, Authoritative: true}, nil
}

func (p *loadOnUseProvider) CapabilitiesFor(string) provider.Capabilities {
	caps := provider.DefaultCapabilities()
	if p.loaded.Load() {
		caps.ContextWindowTokens = 131072
	}
	return caps
}

func TestContextCapacityIsProbedAgainOnceTheModelHasLoaded(t *testing.T) {
	m := newTestModel(t)
	prov := &loadOnUseProvider{scriptedAgentProvider: &scriptedAgentProvider{steps: []agentScriptStep{answerStep("one"), answerStep("two")}}}
	m.prov, m.model, m.connected, m.demoMode = prov, "test-model", true, false
	m.cfg.Context.MaxContextTokens = 0
	m.Update(contextCapacityMsg{provider: prov.Name(), model: m.model, capacity: mustProbe(t, prov)})

	m.input.SetValue("hello")
	driveAgentCommands(t, m, m.send())
	if !m.contextCapacity.Authoritative || m.contextCapacity.AdmittedSequenceTokens != 131072 {
		t.Fatalf("capacity after the first reply = %+v", m.contextCapacity)
	}
	probes := prov.probes.Load()

	m.input.SetValue("again")
	driveAgentCommands(t, m, m.send())
	if got := prov.probes.Load(); got != probes {
		t.Fatalf("probed %d more time(s) although the capacity was already known", got-probes)
	}
}

func mustProbe(t *testing.T, p provider.Provider) provider.ContextCapacity {
	t.Helper()
	c, err := provider.ProbeContextCapacity(context.Background(), p, "test-model")
	if err != nil {
		t.Fatal(err)
	}
	return c
}
