package memory

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The macOS app reads and writes the same file. testdata holds one version
// written by each side; its tests read the first and must produce the second.
func TestMemoryFileIsSharedWithTheMacApp(t *testing.T) {
	zone := time.FixedZone("CET", 3600)
	snippet := func(id, text string, tags ...string) Snippet {
		at := time.Date(2026, 3, 4, 5, 6, 7, 123456789, zone)
		return Snippet{ID: id, Text: text, CreatedAt: at, UpdatedAt: at, Tags: tags}
	}
	want := []Snippet{
		snippet("a1b2c3d4", "ship 😀 👩‍👩‍👧 dnes"),
		snippet("b1b2c3d4", `Příliš žluťoučký kůň: "ano"`),
		snippet("c1b2c3d4", `a\u0041 \n is not an escape`),
		snippet("d1b2c3d4", "line one\nline two\ttab\r\a\u2028end", "štítek", "😀"),
	}
	written, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "shared_go.yaml")
	if os.Getenv("LLMTUI_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(golden, written, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(golden); err != nil || string(data) != string(written) {
		t.Fatalf("%s is not what Go writes now (%v):\n%s", golden, err, written)
	}

	got, err := NewStore(filepath.Join("testdata", "shared_swift.yaml"), 10).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d notes, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Text != want[i].Text || !reflect.DeepEqual(got[i].Tags, want[i].Tags) {
			t.Errorf("note %d: got %q %q, want %q %q", i, got[i].Text, got[i].Tags, want[i].Text, want[i].Tags)
		}
		if drift := got[i].CreatedAt.Sub(want[i].CreatedAt).Abs(); drift > time.Millisecond {
			t.Errorf("note %d: time moved by %s", i, drift)
		}
	}
}
