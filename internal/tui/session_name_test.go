package tui

import (
	"testing"

	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/provider"
)

func TestFirstSaveKeepsAnotherChatOfTheSameName(t *testing.T) {
	m := newTestModel(t)
	m.historyDir = t.TempDir()
	name := m.sessionName
	if _, err := history.Save(m.historyDir, name, history.Session{Prompt: 41}); err != nil {
		t.Fatal(err)
	}
	m.session.AddMessage(provider.Message{Role: provider.RoleUser, Content: "mine"})
	if _, err := m.saveSession(false); err != nil {
		t.Fatal(err)
	}
	if m.sessionName == name {
		t.Error("the chat took over a name that was in use")
	}
	if other, err := history.Load(m.historyDir, name); err != nil || other.Prompt != 41 {
		t.Errorf("the other chat: %+v, %v", other, err)
	}
	// Later saves, and those of a loaded chat, update their own file.
	own := m.sessionName
	if _, err := m.saveSession(false); err != nil || m.sessionName != own {
		t.Errorf("name %q, want %q (%v)", m.sessionName, own, err)
	}
	m.adoptSession(name, history.Session{Prompt: 41})
	if _, err := m.saveSession(false); err != nil || m.sessionName != name {
		t.Errorf("name %q, want %q (%v)", m.sessionName, name, err)
	}
}
