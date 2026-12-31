package history

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestSessionsOfTheSameSecondAreSeparate(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := Save(dir, NewSessionName(at), Session{Prompt: i}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := Save(dir, "session-20260101-000000", Session{Prompt: 100}); err != nil {
		t.Fatal(err)
	}
	metas, err := List(dir)
	if err != nil || len(metas) != 21 {
		t.Fatalf("%d sessions, err %v", len(metas), err)
	}
	seen := map[int]bool{}
	for _, meta := range metas {
		seen[meta.Tokens] = true
	}
	if len(seen) != 21 {
		t.Errorf("contents %v", seen)
	}
	if s, err := Load(dir, "session-20260101-000000"); err != nil || s.Prompt != 100 {
		t.Errorf("a name without a random part: %+v, err %v", s, err)
	}
	names := []string{NewSessionName(at.Add(time.Second)), NewSessionName(at), "session-20260101-000000"}
	sort.Strings(names)
	if names[0] != "session-20260101-000000" || names[2][:23] != "session-20270101-000000" {
		t.Errorf("names do not sort by time: %v", names)
	}
}

// Several processes can pick the same name. Each must end with its own file,
// and the journal goes along with a chat that has to change its name.
func TestFirstSaveNeverReplacesAnotherSession(t *testing.T) {
	dir := t.TempDir()
	const name = "session-20261231-235959-aaaaaa"
	journal := filepath.Join(dir, ".operations", name+".jsonl")
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("journal\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	names := map[string]int{}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			saved, path, err := SaveNew(dir, name, Session{Prompt: i})
			if err != nil || path != filepath.Join(dir, saved+".json") {
				t.Errorf("path %q, err %v", path, err)
			}
			mu.Lock()
			names[saved] = i
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(names) != 20 {
		t.Fatalf("%d names for 20 sessions", len(names))
	}
	if _, ok := names[name]; !ok {
		t.Error("nobody got the name they all asked for")
	}
	for saved, i := range names {
		if s, err := Load(dir, saved); err != nil || s.Prompt != i {
			t.Errorf("%s holds session %d, want %d (%v)", saved, s.Prompt, i, err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, ".operations", saved+".jsonl")); err != nil || string(data) != "journal\n" {
			t.Errorf("journal of %s: %q, %v", saved, data, err)
		}
	}
}
