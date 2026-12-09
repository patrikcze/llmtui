package tui

import (
	"testing"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider"
)

func TestSwitchProviderForgetsThePreviousContextCapacity(t *testing.T) {
	m := newTestModel(t)
	if m.cfg.Providers == nil {
		m.cfg.Providers = map[string]config.ProviderConfig{}
	}
	m.cfg.Providers["other"] = config.ProviderConfig{Type: "mock", DefaultModel: m.model}
	m.contextCapacity = provider.ContextCapacity{Backend: "old", AdmittedSequenceTokens: 4096, Authoritative: true}
	m.contextCapacityModel = m.model

	m.switchProvider("other")

	if m.cfg.Provider != "other" {
		t.Fatalf("switch failed: %s", m.errText)
	}
	if got := m.contextSnapshot().ProviderCapacity; got != "" {
		t.Fatalf("the previous provider's capacity is still shown: %q", got)
	}
}
