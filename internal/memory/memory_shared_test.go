package memory

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

const addingProcess = "LLMTUI_TEST_MEMORY_ADDS"

// TestMain lets the test binary act as another llmtui process adding notes.
func TestMain(m *testing.M) {
	if name := os.Getenv(addingProcess); name != "" {
		store := NewStore(os.Getenv(addingProcess+"_FILE"), 1000)
		for i := range 20 {
			if _, err := store.Add(fmt.Sprintf("%s note %d", name, i)); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProcessesDoNotLoseEachOthersNotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.yaml")
	var running []*exec.Cmd
	for i := range 4 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=p%d", addingProcess, i), addingProcess+"_FILE="+path)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		running = append(running, cmd)
	}
	for _, cmd := range running {
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}
	snippets, err := NewStore(path, 1000).Load()
	if err != nil || len(snippets) != 80 {
		t.Fatalf("%d notes left of 80, err %v", len(snippets), err)
	}
}

func TestFailedWriteKeepsTheNotes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this process cannot write to")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.yaml")
	store := NewStore(path, 10)
	if _, err := store.Add("kept"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := store.Add("not written")
	if chmodErr := os.Chmod(dir, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil {
		t.Error("the failed write was not reported")
	}
	if got, err := store.Load(); err != nil || len(got) != 1 || got[0].Text != "kept" {
		t.Fatalf("notes %v, err %v", got, err)
	}
	if _, err := store.Add("the lock was released"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, err %v", info.Mode(), err)
	}
}

func TestRelevantInOtherLanguages(t *testing.T) {
	notes := []Snippet{
		{ID: "cs", Text: "Příliš žluťoučký kůň."},
		{ID: "ru", Text: "Отчёты пиши кратко"},
		{ID: "ja", Text: "回答は日本語で書く"},
		{ID: "en", Text: "Indent with tabs, never spaces."},
		{ID: "num", Text: "Port ٣٤٥ and go1.27"},
	}
	for query, want := range map[string]string{
		"kde je KŮŇ?":          "cs",
		"напиши кратко, ok":    "ru",
		"日本語":                  "ja",
		"tabs or spaces":       "en",
		"what about go1.27...": "num",
		"port ٣٤٥":             "num",
		"kun":                  "",
		"... - !":              "",
		"":                     "",
	} {
		got := Relevant(notes, query, 5)
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0].ID != want) {
			t.Errorf("%q found %v, want %q", query, got, want)
		}
	}
	ranked := Relevant([]Snippet{{ID: "one", Text: "žlutý dům"}, {ID: "two", Text: "žlutý kůň"}}, "žlutý kůň", 5)
	if len(ranked) != 2 || ranked[0].ID != "two" {
		t.Errorf("ranking %v", ranked)
	}
}
