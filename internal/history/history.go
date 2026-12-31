// Package history persists chat sessions and a cumulative usage log under
// the configured history directory (chat.history_dir).
package history

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/patrikcze/llmtui/internal/atomicfile"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/redact"
	"github.com/patrikcze/llmtui/internal/skill"
)

const (
	episodeVersion          = 1
	maxEpisodeGoalBytes     = 1024
	maxEpisodeOutcomeBytes  = 2048
	maxEpisodeListItems     = 16
	maxEpisodeListItemBytes = 512
)

// Episode is a compact, retrieval-safe record derived from visible session
// content. It never contains message history, images, reasoning, or tool-call
// arguments.
type Episode struct {
	Version    int       `json:"version"`
	Goal       string    `json:"goal,omitempty"`
	Outcome    string    `json:"outcome,omitempty"`
	Status     string    `json:"status"`
	Artifacts  []string  `json:"artifacts,omitempty"`
	Checks     []string  `json:"checks,omitempty"`
	Unresolved []string  `json:"unresolved,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Model      string    `json:"model,omitempty"`
	ProjectID  string    `json:"project_id,omitempty"`
	SavedAt    time.Time `json:"saved_at"`
}

// RetrievalText returns the bounded, redacted summary eligible for memory
// retrieval. It contains no transcript or tool payload fields.
func (e Episode) RetrievalText() string {
	var parts []string
	appendField := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			parts = append(parts, label+": "+value)
		}
	}
	appendList := func(label string, values []string) {
		if len(values) > 0 {
			parts = append(parts, label+": "+strings.Join(values, "; "))
		}
	}
	appendField("Goal", episodeText(e.Goal, maxEpisodeGoalBytes))
	appendField("Outcome", episodeText(e.Outcome, maxEpisodeOutcomeBytes))
	appendField("Status", episodeText(e.Status, 128))
	appendList("Artifacts", episodeList(e.Artifacts))
	appendList("Checks", episodeList(e.Checks))
	appendList("Unresolved", episodeList(e.Unresolved))
	return strings.Join(parts, "\n")
}

// Session is the on-disk representation of one saved conversation.
// Image attachments are intentionally not persisted.
type Session struct {
	Version    int                `json:"version"`
	SavedAt    time.Time          `json:"saved_at"`
	Provider   string             `json:"provider"`
	Model      string             `json:"model"`
	Template   string             `json:"template,omitempty"`
	PromptMode string             `json:"prompt_mode,omitempty"`
	Profile    string             `json:"profile,omitempty"`
	ProjectID  string             `json:"project_id,omitempty"`
	Messages   []provider.Message `json:"messages"`
	Prompt     int                `json:"prompt_tokens"`
	Reply      int                `json:"completion_tokens"`
	Estimated  bool               `json:"estimated"`
	Episode    *Episode           `json:"episode,omitempty"`
	// Skills are the session-scoped skill activations at save time (run-scoped
	// activations are never persisted). On load they are re-resolved against
	// the current registry; a missing or changed skill produces a warning
	// instead of a silent substitution.
	Skills []skill.Ref `json:"skills,omitempty"`
}

// BuildEpisode deterministically summarizes the visible boundary of a saved
// session. It intentionally ignores tool calls, tool results, images, display
// annotations, and reasoning. Empty sessions do not produce an episode.
func BuildEpisode(s Session) *Episode {
	var goal string
	for _, message := range s.Messages {
		if message.Role == provider.RoleUser && strings.TrimSpace(message.Content) != "" {
			goal = episodeText(message.Content, maxEpisodeGoalBytes)
			break
		}
	}

	var outcome string
	for index := len(s.Messages) - 1; index >= 0; index-- {
		message := s.Messages[index]
		if message.Role == provider.RoleAssistant && strings.TrimSpace(message.Content) != "" {
			outcome = episodeText(message.Content, maxEpisodeOutcomeBytes)
			break
		}
	}
	if goal == "" && outcome == "" {
		return nil
	}

	status := "in_progress"
	if outcome != "" {
		status = "response_recorded"
	}
	return &Episode{
		Version:   episodeVersion,
		Goal:      goal,
		Outcome:   outcome,
		Status:    status,
		Provider:  episodeText(s.Provider, 256),
		Model:     episodeText(s.Model, 256),
		ProjectID: s.ProjectID,
	}
}

func episodeText(value string, maxBytes int) string {
	value = strings.Join(strings.Fields(redact.Secrets(value)), " ")
	if len(value) <= maxBytes {
		return value
	}
	value = value[:maxBytes]
	for len(value) > 0 && !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return strings.TrimSpace(value)
}

func episodeList(values []string) []string {
	if len(values) > maxEpisodeListItems {
		values = values[:maxEpisodeListItems]
	}
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if value = episodeText(value, maxEpisodeListItemBytes); value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return cleaned
}

// Meta summarizes a saved session for listings.
type Meta struct {
	Name     string
	SavedAt  time.Time
	Provider string
	Model    string
	Messages int
	Tokens   int
}

// ExpandHome resolves a leading "~/" against the user's home directory.
func ExpandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
	}
	return path, nil
}

// NewSessionName returns a session file name that sorts by time. The random
// part makes chats started in the same second unlikely to share one; SaveNew
// makes sure that they do not share a file.
func NewSessionName(t time.Time) string {
	// 30 random bits in letters that are safe on every file system, few
	// enough for the history list to show the whole name.
	return "session-" + t.Format("20060102-150405") + "-" + strings.ToLower(rand.Text()[:6])
}

// validName rejects session names that could escape the history directory
// (path separators, "..", hidden files) — names come from user input.
func validName(name string) error {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid session name %q", name)
	}
	return nil
}

// SaveNew saves a session that has no file yet. It never replaces a file: when
// the name is taken, also by another process at the same moment, the session
// gets a new name, which is returned, and a copy of its operation journal.
func SaveNew(dir, name string, s Session) (savedName, path string, err error) {
	if err := validName(name); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("create history directory: %w", err)
	}
	savedName = name
	for range 10 {
		path = filepath.Join(dir, savedName+".json")
		// The empty file claims the name; List skips it until it is filled.
		claim, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			savedName = NewSessionName(time.Now())
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("create session: %w", err)
		}
		if err = claim.Close(); err == nil {
			err = copyOperationLog(dir, name, savedName)
		}
		if err == nil {
			path, err = Save(dir, savedName, s)
		}
		if err != nil {
			_ = os.Remove(filepath.Join(dir, savedName+".json"))
			return "", "", err
		}
		return savedName, path, nil
	}
	return "", "", fmt.Errorf("no free session name in %s", dir)
}

// Save writes the session as <name>.json in dir, creating dir as needed.
// Saving the same name again overwrites, so a running chat updates in place.
func Save(dir, name string, s Session) (string, error) {
	if err := validName(name); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create history directory: %w", err)
	}
	s.Version = 1
	s.SavedAt = time.Now().UTC()
	if s.Episode != nil {
		episode := *s.Episode
		episode.Version = episodeVersion
		episode.Goal = episodeText(episode.Goal, maxEpisodeGoalBytes)
		episode.Outcome = episodeText(episode.Outcome, maxEpisodeOutcomeBytes)
		episode.Status = episodeText(episode.Status, 128)
		episode.Artifacts = episodeList(episode.Artifacts)
		episode.Checks = episodeList(episode.Checks)
		episode.Unresolved = episodeList(episode.Unresolved)
		episode.SavedAt = s.SavedAt
		episode.Provider = episodeText(s.Provider, 256)
		episode.Model = episodeText(s.Model, 256)
		episode.ProjectID = s.ProjectID
		s.Episode = &episode
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode session: %w", err)
	}
	path := filepath.Join(dir, name+".json")
	if err := atomicfile.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write session: %w", err)
	}
	return path, nil
}

// Load reads a saved session by name.
func Load(dir, name string) (Session, error) {
	var s Session
	if err := validName(name); err != nil {
		return s, err
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".json"))
	if err != nil {
		return s, fmt.Errorf("read session: %w", err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("parse session: %w", err)
	}
	return s, nil
}

// List returns metadata for all saved sessions, newest first.
func List(dir string) ([]Meta, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read history directory: %w", err)
	}

	var metas []Meta
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		s, err := Load(dir, name)
		if err != nil {
			continue // skip unreadable/foreign files
		}
		metas = append(metas, Meta{
			Name:     name,
			SavedAt:  s.SavedAt,
			Provider: s.Provider,
			Model:    s.Model,
			Messages: len(s.Messages),
			Tokens:   s.Prompt + s.Reply,
		})
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].SavedAt.After(metas[j].SavedAt) })
	return metas, nil
}

// Latest returns the most recently saved session (by SavedAt) and the name
// it was saved under, for --continue. Returns an error if dir has no saved
// sessions.
func Latest(dir string) (name string, s Session, err error) {
	metas, err := List(dir)
	if err != nil {
		return "", Session{}, err
	}
	if len(metas) == 0 {
		return "", Session{}, fmt.Errorf("no saved sessions in %s", dir)
	}
	name = metas[0].Name
	s, err = Load(dir, name)
	return name, s, err
}
