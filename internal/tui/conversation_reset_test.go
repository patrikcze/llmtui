package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tools"
)

const oldChat = "SENTINEL-OLD-CHAT"

func askingContract(question string) string {
	return fmt.Sprintf(`{"criteria":[],"needs_user_input":true,"question":%q,"user_options":[]}`, question)
}

// chatWithLeftovers has something of the old conversation in every place that
// feeds a later request.
func chatWithLeftovers(t *testing.T) *Model {
	t.Helper()
	m := newTestModel(t)
	m.historyDir = t.TempDir()
	m.session.AddUser(oldChat)
	m.session.AddAssistant(oldChat)
	m.summary = oldChat
	m.lastUserMsg = oldChat
	m.queue.items = append(m.queue.items, queuedMessage{text: oldChat})
	m.queue.paused = true
	return m
}

// conversationSize counts the messages apart from the system prompt.
func conversationSize(m *Model) int {
	n := 0
	for _, msg := range m.session.Messages {
		if msg.Role != provider.RoleSystem {
			n++
		}
	}
	return n
}

func nextRequest(t *testing.T, m *Model) string {
	t.Helper()
	m.input.SetValue("hello")
	m.Update(kEnter())
	prepared, err := m.prepareRequest("", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(prepared.composed.Messages)
}

func TestClearingLeavesNothingOfTheConversation(t *testing.T) {
	for name, clear := range map[string]func(*Model){
		"ctrl+l":         func(m *Model) { m.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl}) },
		"/clear":         func(m *Model) { runCommand(m, "/clear") },
		"/history clear": func(m *Model) { runCommand(m, "/history clear") },
	} {
		t.Run(name, func(t *testing.T) {
			m := chatWithLeftovers(t)
			clear(m)
			if len(m.queue.items) != 0 || conversationSize(m) != 0 {
				t.Fatalf("left %d messages and %d queued", conversationSize(m), len(m.queue.items))
			}
			m.retryLast()
			if m.busy() {
				t.Fatal("/retry sent a message of the cleared conversation")
			}
			if strings.Contains(nextRequest(t, m), oldChat) {
				t.Fatal("the next request carries the cleared conversation")
			}
		})
		t.Run(name+" while a reply streams", func(t *testing.T) {
			m := queueBusyModel(t)
			clear(m)
			if conversationSize(m) == 0 || !m.busy() {
				t.Fatal("cleared under a running request")
			}
			gen := m.streamGen
			m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
			clear(m)
			m.Update(firstStreamMsg{gen: gen, ok: true, event: provider.ChatEvent{Type: provider.EventDelta, Delta: oldChat}})
			m.Update(streamEventMsg{gen: gen, ok: true, event: provider.ChatEvent{Type: provider.EventDelta, Delta: oldChat}})
			if m.busy() {
				t.Fatal("a late reply made the cleared conversation busy")
			}
			m.Update(streamEventMsg{gen: gen, ok: true, event: provider.ChatEvent{Type: provider.EventDone}})
			if conversationSize(m) != 0 || strings.Contains(nextRequest(t, m), oldChat) {
				t.Fatal("a late reply reached the cleared conversation")
			}
		})
	}
}

func TestClearingEndsAWaitingAgentRun(t *testing.T) {
	m, prov := configureAgentTestModel(t)
	prov.contractReplies = []string{askingContract("Which language?")}
	driveAgentCommands(t, m, m.startVerifiedRun(oldChat, nil))
	if !m.agentNeedsUserInput() {
		t.Fatal("the run does not wait for an answer")
	}
	m.clearConversation()
	driveAgentCommands(t, m, m.submit("hello", nil))
	if got := fmt.Sprint(prov.requests[1:]); strings.Contains(got, oldChat) || !strings.Contains(got, "hello") {
		t.Fatal("the next message answered the question of the cleared conversation")
	}
}

func TestLoadingAConversationDropsWhatWasWrittenForTheOldOne(t *testing.T) {
	loaders := map[string]func(*Model, string){
		"command": func(m *Model, name string) { runCommand(m, "/history load "+name) },
		"picker":  func(m *Model, name string) { m.loadHistorySession(name) },
	}
	for name, load := range loaders {
		t.Run(name, func(t *testing.T) {
			m := chatWithLeftovers(t)
			m.attachments = []provider.Image{{MIME: "image/png", Data: []byte("x")}}
			saved := "saved"
			_, err := history.Save(m.historyDir, saved, history.Session{Messages: []provider.Message{{Role: provider.RoleUser, Content: "from the saved chat"}}})
			if err != nil {
				t.Fatal(err)
			}

			load(m, "missing")
			if conversationSize(m) != 2 || m.summary != oldChat || len(m.queue.items) != 1 || len(m.attachments) != 1 || m.errText == "" {
				t.Fatal("a failed load changed the conversation")
			}

			load(m, saved)
			if len(m.queue.items) != 0 || len(m.attachments) != 0 {
				t.Fatalf("%d queued messages and %d images moved to the loaded chat", len(m.queue.items), len(m.attachments))
			}
			if !strings.Contains(m.notice, "dropped 1 queued message(s) and 1 attached image(s)") {
				t.Errorf("notice = %q", m.notice)
			}
			request := nextRequest(t, m)
			if strings.Contains(request, oldChat) || !strings.Contains(request, "from the saved chat") {
				t.Errorf("the next request is %s", request)
			}
		})
	}
}

func TestRetryResendsWhatThePersonSent(t *testing.T) {
	image := provider.Image{MIME: "image/png", Data: []byte("x")}
	for name, native := range map[string]bool{"fenced": false, "native": true} {
		t.Run(name, func(t *testing.T) {
			call := tools.Call{Tool: tools.ToolListDir}
			if native {
				call.ID = "c1"
			}
			m := newTestModel(t)
			m.toolsOn, m.toolsNative, m.toolRunner = true, native, tools.NewRunner(t.TempDir(), 64)
			m.submit("what is in the directory?", []provider.Image{image})
			m.finishStream(&provider.Usage{}, false)
			m.sendToolResults([]tools.Result{{Call: call, Output: "a.txt"}})
			m.finishStream(&provider.Usage{}, false)
			m.complete(turnOutcomeFinalAnswer)
			m.session.AddAssistant("There is a.txt.")
			m.retryLast()
			if !m.busy() {
				t.Fatalf("nothing was retried: %s", m.errText)
			}
			last := m.session.Messages[len(m.session.Messages)-1]
			if last.Content != "what is in the directory?" || len(last.Images) != 1 {
				t.Fatalf("retried %q with %d images", last.Content, len(last.Images))
			}
		})
	}
	t.Run("a message that looks like results", func(t *testing.T) {
		m := newTestModel(t)
		pasted := tools.ResultsPrefix + "\nwhy did this fail?"
		m.submit(pasted, nil)
		if m.lastUserMsg != pasted || m.lastDebug.CacheStatus == "bypass" {
			t.Fatalf("kept %q, cache %q", m.lastUserMsg, m.lastDebug.CacheStatus)
		}
	})
}

func TestLateResultsOfACancelledBatchStayOutOfTheNextConversation(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *Model){
		"clear": func(_ *testing.T, m *Model) { m.clearConversation() },
		"load": func(t *testing.T, m *Model) {
			if _, err := history.Save(m.historyDir, "saved", history.Session{Messages: []provider.Message{{Role: provider.RoleUser, Content: "saved"}}}); err != nil {
				t.Fatal(err)
			}
			m.loadHistorySession("saved")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newTestModel(t)
			m.historyDir = t.TempDir()
			m.toolsOn, m.toolRunner = true, tools.NewRunner(t.TempDir(), 64)
			m.session.AddUser(oldChat)
			run := m.startToolBatch([]tools.Call{{Tool: tools.ToolListDir}})
			if run == nil || !m.busy() {
				t.Fatal("no batch is running")
			}
			m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
			end(t, m)
			if m.errText != "" {
				t.Fatal(m.errText)
			}
			before := len(m.session.Messages)
			driveAgentCommands(t, m, run)
			if len(m.session.Messages) != before {
				t.Fatalf("the next conversation got %+v", m.session.Messages[before:])
			}
		})
	}
}
