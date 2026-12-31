// Package memory stores small, user-curated preference snippets locally.
// It is disabled by default, never auto-stores anything, and must never
// hold secrets.
//
// Several llmtui processes and the macOS app share the file. A change reads
// and replaces it under one internal/filelock lock, so none is lost.
package memory

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/patrikcze/llmtui/internal/atomicfile"
	"github.com/patrikcze/llmtui/internal/filelock"
)

// Snippet is one remembered preference.
type Snippet struct {
	ID        string    `yaml:"id"`
	Text      string    `yaml:"text"`
	CreatedAt time.Time `yaml:"created_at"`
	UpdatedAt time.Time `yaml:"updated_at"`
	Tags      []string  `yaml:"tags,omitempty"`
}

// Store persists snippets to one YAML file.
type Store struct {
	path string
	max  int
}

// NewStore creates a store writing to path, keeping at most max snippets.
func NewStore(path string, max int) *Store {
	if max <= 0 {
		max = 100
	}
	return &Store{path: path, max: max}
}

// Load reads all snippets; a missing file is an empty store.
func (s *Store) Load() ([]Snippet, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read memory file: %w", err)
	}
	var snippets []Snippet
	if err := yaml.Unmarshal(data, &snippets); err != nil {
		return nil, fmt.Errorf("parse memory file: %w", err)
	}
	return snippets, nil
}

// update replaces the snippets with what change makes of them. No other
// process can change the file in between.
func (s *Store) update(change func([]Snippet) ([]Snippet, error)) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create memory directory: %w", err)
	}
	release, err := filelock.Acquire(s.path, filelock.DefaultTimeout)
	if err != nil {
		return fmt.Errorf("lock memory file: %w", err)
	}
	defer release()
	snippets, err := s.Load()
	if err != nil {
		return err
	}
	if snippets, err = change(snippets); err != nil {
		return err
	}
	data, err := yaml.Marshal(snippets)
	if err != nil {
		return fmt.Errorf("encode memory: %w", err)
	}
	if err := atomicfile.WriteFile(s.path, data, 0o600); err != nil {
		return fmt.Errorf("write memory file: %w", err)
	}
	return nil
}

// Add stores a new snippet, evicting the oldest when over the limit.
func (s *Store) Add(text string, tags ...string) (Snippet, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Snippet{}, fmt.Errorf("memory text is empty")
	}
	now := time.Now()
	sn := Snippet{ID: newID(), Text: text, CreatedAt: now, UpdatedAt: now, Tags: tags}
	return sn, s.update(func(snippets []Snippet) ([]Snippet, error) {
		snippets = append(snippets, sn)
		if len(snippets) > s.max {
			sort.Slice(snippets, func(i, j int) bool { return snippets[i].CreatedAt.Before(snippets[j].CreatedAt) })
			snippets = snippets[len(snippets)-s.max:]
		}
		return snippets, nil
	})
}

// Remove deletes a snippet by ID (or unambiguous ID prefix).
func (s *Store) Remove(id string) error {
	return s.update(func(snippets []Snippet) ([]Snippet, error) {
		var out []Snippet
		for _, sn := range snippets {
			if sn.ID != id && (len(id) < 4 || !strings.HasPrefix(sn.ID, id)) {
				out = append(out, sn)
			}
		}
		if len(out) == len(snippets) {
			return nil, fmt.Errorf("no memory snippet with id %q", id)
		}
		return out, nil
	})
}

// Clear removes all snippets.
func (s *Store) Clear() error {
	if _, err := os.Stat(s.path); os.IsNotExist(err) {
		return nil
	}
	release, err := filelock.Acquire(s.path, filelock.DefaultTimeout)
	if err != nil {
		return fmt.Errorf("lock memory file: %w", err)
	}
	defer release()
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear memory: %w", err)
	}
	return nil
}

// Relevant returns up to limit snippets whose words overlap the query,
// best matches first. Simple keyword matching keeps this fully local.
func Relevant(snippets []Snippet, query string, limit int) []Snippet {
	if limit <= 0 || len(snippets) == 0 {
		return nil
	}
	queryWords := keywordSet(query)
	type scored struct {
		s     Snippet
		score int
	}
	var matches []scored
	for _, sn := range snippets {
		score := 0
		for w := range keywordSet(sn.Text) {
			if queryWords[w] {
				score++
			}
		}
		if score > 0 {
			matches = append(matches, scored{sn, score})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]Snippet, len(matches))
	for i, m := range matches {
		out[i] = m.s
	}
	return out
}

var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "to": true,
	"of": true, "in": true, "for": true, "is": true, "are": true, "i": true,
	"me": true, "my": true, "you": true, "it": true, "with": true, "use": true,
	"using": true, "please": true, "prefer": true, "when": true, "how": true,
	"what": true, "can": true, "do": true, "does": true,
}

func keywordSet(text string) map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '.' && r != '-'
	}) {
		// Dots and hyphens belong to "go1.27" but not to the end of a sentence.
		w = strings.Trim(w, ".-")
		if utf8.RuneCountInString(w) >= 2 && !stopwords[w] {
			words[w] = true
		}
		addPairs(words, w)
	}
	return words
}

// addPairs adds every two neighbouring characters of the scripts that write
// without spaces, where a whole sentence would otherwise be one word.
func addPairs(words map[string]bool, w string) {
	var previous rune
	for _, r := range w {
		if !unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai) {
			previous = 0
			continue
		}
		if previous != 0 {
			words[string([]rune{previous, r})] = true
		}
		previous = r
	}
}

func newID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
