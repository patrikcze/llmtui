package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/rag"
)

// blockedRagModel has an indexer that waits until it is released or cancelled.
func blockedRagModel(t *testing.T) (m *Model, release chan error) {
	t.Helper()
	m = newTestModel(t)
	root := t.TempDir()
	m.cfg.RAG.Workspace.Root = root
	m.ragStore = rag.NewStore(t.TempDir()).ForRoot(root)
	seedRagIndex(m)
	release = make(chan error, 1)
	m.ragBuild = func(ctx context.Context, cfg rag.BuildConfig) (*rag.Index, int, error) {
		select {
		case err := <-release:
			return rag.NewIndex([]rag.DocumentChunk{{ID: "new.go#1-1", Path: "new.go", Text: "fresh"}}), 0, err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	return m, release
}

func start(cmd tea.Cmd) <-chan tea.Msg {
	out := make(chan tea.Msg, 1)
	go func() { out <- cmd() }()
	return out
}

func storedIndex(t *testing.T, m *Model) bool {
	t.Helper()
	idx, _, _, err := m.ragStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	return idx != nil
}

func TestRagIndexRunsBesideTheChat(t *testing.T) {
	m, release := blockedRagModel(t)
	old := m.ragIndex
	built := start(cmdRag(m, "index"))
	if cmdRag(m, "index"); m.errText == "" {
		t.Error("a second build started beside the first")
	}
	m.input.SetValue("hello")
	if m.Update(kEnter()); !m.busy() || m.ragIndex != old || storedIndex(t, m) {
		t.Fatal("the build blocks the chat or shows before it is done")
	}
	release <- nil
	_, save := m.Update(<-built)
	if m.ragIndex == old || m.ragIndex.Sources()[0] != "new.go" {
		t.Fatal("the finished index is not used")
	}
	m.Update(save())
	if !storedIndex(t, m) || m.ragJob != nil {
		t.Fatal("the finished index is not saved")
	}
}

func TestRagIndexKeepsTheOldIndexUnlessItSucceeds(t *testing.T) {
	for name, stop := range map[string]func(*Model, chan error){
		"cancelled": func(m *Model, _ chan error) { cmdRag(m, "cancel") },
		"failed":    func(_ *Model, release chan error) { release <- errors.New("disk gone") },
		"quit":      func(m *Model, _ chan error) { m.quit() },
	} {
		t.Run(name, func(t *testing.T) {
			m, release := blockedRagModel(t)
			old := m.ragIndex
			built := start(cmdRag(m, "index"))
			stop(m, release)
			if _, cmd := m.Update(<-built); m.ragIndex != old || cmd != nil || storedIndex(t, m) || m.ragJob != nil {
				t.Fatal("an unfinished build changed the index")
			}
			if (m.errText != "") != (name == "failed") {
				t.Errorf("error = %q", m.errText)
			}
		})
	}
}

func TestRagIndexOfChangedSettingsIsDropped(t *testing.T) {
	m, release := blockedRagModel(t)
	built := start(cmdRag(m, "index"))
	release <- nil
	late := <-built // finished, but not delivered yet
	m.cfg.RAG.Workspace.Root = t.TempDir()
	m.rebuildFromConfig()
	if _, cmd := m.Update(late); m.ragIndex != nil || cmd != nil {
		t.Fatal("the index of another workspace is in use")
	}
}

func TestRagClearWinsOverARunningIndex(t *testing.T) {
	m, release := blockedRagModel(t)
	built := start(cmdRag(m, "index"))
	cmdRag(m, "clear")
	if m.Update(<-built); m.ragIndex != nil {
		t.Fatal("a cleared build came back")
	}

	built = start(cmdRag(m, "index"))
	release <- nil
	_, save := m.Update(<-built)
	saved := save()
	cmdRag(m, "clear")
	m.Update(saved)
	if m.ragIndex != nil || storedIndex(t, m) {
		t.Fatal("saving brought a cleared index back")
	}
}

func TestRagBuildStopsWhenCancelled(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if idx, _, err := rag.Build(ctx, rag.BuildConfig{Root: root}); idx != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("index %v, err %v", idx, err)
	}
}
