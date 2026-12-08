package tui

import (
	"errors"
	"strings"
	"testing"
)

func TestInitialPromptSendsAfterHealthyStartupAsPlainText(t *testing.T) {
	m := newTestModel(t)
	// A leading slash must reach the model verbatim, never run as a command.
	m.setInitialPrompt("  /clear how do I count to 3?  ")

	m.Update(queueDrainMsg{})
	if got := userTexts(m); len(got) != 0 {
		t.Fatalf("user messages = %v, want nothing sent before the health check", got)
	}

	m.Update(healthMsg{provider: m.prov.Name(), initial: true})
	if !m.queue.drainScheduled {
		t.Fatal("a healthy startup should schedule the initial prompt")
	}
	m.Update(queueDrainMsg{})
	if got := userTexts(m); strings.Join(got, "|") != "/clear how do I count to 3?" {
		t.Fatalf("user messages = %v, want the trimmed prompt sent once", got)
	}

	finishReply(m)
	m.Update(healthMsg{provider: m.prov.Name(), initial: false})
	m.Update(queueDrainMsg{})
	if got := userTexts(m); len(got) != 1 {
		t.Fatalf("user messages = %v, want the initial prompt sent only once", got)
	}
}

func TestInitialPromptIsNotSentWhenStartupFallsBackToDemo(t *testing.T) {
	m := newTestModel(t)
	m.setInitialPrompt("count to 3")

	m.Update(healthMsg{err: errors.New("down"), provider: m.prov.Name(), initial: true})
	m.Update(queueDrainMsg{})
	if !m.demoMode {
		t.Fatal("startup failure should fall back to demo mode")
	}
	if got := userTexts(m); len(got) != 0 {
		t.Fatalf("user messages = %v, want the prompt kept from the demo provider", got)
	}
	if got := m.input.Value(); got != "count to 3" {
		t.Fatalf("composer = %q, want the unsent prompt", got)
	}
	if len(m.queue.items) != 0 {
		t.Fatalf("queue = %v, want empty", queueTexts(m))
	}
}

func TestInitialPromptStaleHealthResultKeepsDraft(t *testing.T) {
	m := newTestModel(t)
	m.setInitialPrompt("count to 3")
	m.input.SetValue("my own draft")

	m.Update(healthMsg{provider: "someone-else", initial: true})
	m.Update(queueDrainMsg{})
	if got := userTexts(m); len(got) != 0 {
		t.Fatalf("user messages = %v, want nothing sent on a stale result", got)
	}
	if got := m.input.Value(); got != "my own draft" {
		t.Fatalf("composer = %q, want the typed draft untouched", got)
	}
	if m.notice == "" {
		t.Fatal("the person should be told the prompt was not sent")
	}
}
