package tui

import "strings"

// The initial prompt is the text passed as `llmtui chat "<prompt>"`. It is an
// ordinary user message: it is held until the startup health check settles
// and then joins the message queue, so it goes out through the same submit
// path as a typed message (guardrails, approvals, history and all). It is
// never parsed as a slash command.
//
// It is only sent automatically when the configured provider answered the
// startup health check. If the check fails (the session falls back to the
// demo provider) or its result is stale, the text is left in the composer
// unsent so the person decides where it goes.

// setInitialPrompt records the prompt to release once the startup health
// check returns. Blank text is ignored.
func (m *Model) setInitialPrompt(text string) {
	m.initialPrompt = strings.TrimSpace(text)
}

// releaseInitialPrompt hands the pending initial prompt to the queue when
// send is true, or to the composer otherwise. It runs at most once.
func (m *Model) releaseInitialPrompt(send bool) {
	text := m.initialPrompt
	if text == "" {
		return
	}
	m.initialPrompt = ""
	m.composerHistory.record(text)
	if send {
		m.queue.items = append(m.queue.items, queuedMessage{text: text})
		return
	}
	if strings.TrimSpace(m.input.Value()) != "" {
		m.notice = "provider unavailable — your startup prompt was not sent (↑ recalls it)"
		return
	}
	m.input.SetValue(text)
	m.input.CursorEnd()
	m.syncInputHeight()
	m.notice = "provider unavailable — your startup prompt was not sent; it is in the composer"
}
