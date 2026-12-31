package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/history"
)

// This file ends one conversation, whether it is cleared or replaced by a
// saved one. Nothing that was written for it or derived from it may reach the
// next. What the user keeps on purpose, such as long-term memory, active
// skills and settings, stays.

// conversationInUse says why the conversation cannot be ended now. A request
// or tool batch still running would deliver its result into the next one.
func (m *Model) conversationInUse() string {
	switch {
	case len(m.pendingCalls) > 0 || m.pendingBudget:
		return "an approval is pending — answer it first"
	case m.busy():
		return "work is in progress — esc to stop it first"
	}
	return ""
}

// endConversation drops the state that belongs to the current conversation.
// The returned command saves an agent run that ended with it.
func (m *Model) endConversation() tea.Cmd {
	m.completePendingAsk("the conversation was closed before the user answered")
	save, _ := m.finalizeCancelledToolBatch()
	if m.agentLoop != nil {
		if m.agentRunActive() {
			m.cancelVerifiedRun("the conversation was closed")
			m.endAgentRun()
			save = m.persistAgentRun()
		} else if m.agentNeedsUserInput() {
			// The question was asked in this conversation, so the next message
			// must not answer it. /agent resume still finds a saved run.
			m.endAgentRun()
			m.agentLoop.run = nil
		}
		m.agentLoop.criteriaReview = nil
		m.agentLoop.lastCancelled, m.agentLoop.carriedExchange = nil, nil
		m.agentLoop.initialImages, m.agentLoop.userAnswers = nil, nil
	}
	// Results of a batch the user cancelled may still be on their way.
	m.resetTurn(m.cfg.Tools.NoProgress.Threshold, m.progressRoot())
	m.resetQueue()
	m.resetToolOutput()
	m.resetAgentRunCards()
	m.resetEntities()
	m.summary = ""
	m.agentContextSummary = agentScopedSummary{}
	m.episode = nil
	m.lastUserMsg, m.lastUserImages, m.lastImages = "", nil, nil
	m.toolRecoveryFeedback = ""
	return save
}

// clearConversation is /clear, /history clear and ctrl+l.
func (m *Model) clearConversation() tea.Cmd {
	if reason := m.conversationInUse(); reason != "" {
		return m.fail("cannot clear the conversation: " + reason)
	}
	save := m.endConversation()
	m.session.Clear()
	m.errText = ""
	m.notice = "conversation cleared"
	m.refreshViewport()
	return save
}

// loadHistorySession replaces the conversation with a saved one. If that one
// cannot be read, nothing changes.
func (m *Model) loadHistorySession(name string) tea.Cmd {
	if reason := m.conversationInUse(); reason != "" {
		return m.fail("cannot load a conversation: " + reason)
	}
	s, err := history.Load(m.historyDir, name)
	if err != nil {
		return m.fail(err.Error())
	}
	var dropped []string
	if n := len(m.queue.items); n > 0 {
		dropped = append(dropped, fmt.Sprintf("%d queued message(s)", n))
	}
	if n := len(m.attachments); n > 0 {
		dropped = append(dropped, fmt.Sprintf("%d attached image(s)", n))
		m.attachments = nil
	}
	save := m.endConversation()
	m.errText = ""
	m.adoptSession(name, s) // may report a skill it could not restore
	m.relayout()
	m.refreshViewport()
	m.notice = fmt.Sprintf("loaded %s (%d messages, %s/%s)", name, len(s.Messages), s.Provider, s.Model)
	if len(dropped) > 0 {
		m.notice += " · dropped " + strings.Join(dropped, " and ") + " written for the previous chat"
	}
	return save
}
