package history

import (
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
