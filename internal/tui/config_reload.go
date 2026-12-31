package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/app"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/redact"
)

// reloadConfig replaces the running configuration with the file's. What can
// fail happens first, so a file that cannot be used changes nothing.
func (m *Model) reloadConfig() tea.Cmd {
	if reason := m.conversationInUse(); reason != "" {
		return m.fail("/config reload: " + reason)
	}
	keep := func(err error) tea.Cmd {
		return m.fail(fmt.Sprintf("reload failed, still using %s with the previous configuration: %s", m.prov.Name(), redact.Secrets(err.Error())))
	}
	v, err := config.NewViper(m.cfgPath)
	if err != nil {
		return keep(err)
	}
	cfg, err := config.Load(v)
	if err != nil {
		return keep(err)
	}
	// Keep runtime overrides: CLI flags and in-session /provider switches
	// are not in the file and must survive a reload.
	cfg.Provider, cfg.Model = m.cfg.Provider, m.cfg.Model
	cfg.BaseURL, cfg.APIKey = m.cfg.BaseURL, m.cfg.APIKey
	cfg.Debug, cfg.NoStream = m.cfg.Debug, m.cfg.NoStream
	// The provider is built anew so that base_url and api_key edits take
	// effect; from demo mode this is the explicit attempt to reconnect.
	name, pc, ok := cfg.ActiveProvider()
	if !ok {
		return keep(fmt.Errorf("provider %q is not configured", name))
	}
	prov, err := app.BuildProvider(name, pc, cfg.Network)
	if err != nil {
		return keep(err)
	}

	oldProvider, oldServers, wasDemo := m.prov, m.mcpRegistry, m.demoMode
	m.cfg = cfg
	m.errText = ""
	m.notice = "configuration reloaded"
	// What was allowed under the old settings may mean something else now.
	m.approvalPolicy.Clear()
	m.rebuildFromConfig()
	m.prov = prov
	m.contextCapacity, m.contextCapacityModel = provider.ContextCapacity{}, ""
	m.demoMode = false
	m.connected = false
	m.resetNativeToolMode()
	if wasDemo {
		m.model = cfg.ActiveModel()
	}
	// Closing may wait for a loaded model or a server process to end.
	retire := func() tea.Msg {
		if oldServers != m.mcpRegistry {
			oldServers.Close()
		}
		return providerClosedMsg{provider: oldProvider.Name(), err: provider.CloseProvider(oldProvider)}
	}
	return tea.Batch(retire, m.checkHealth(wasDemo))
}
