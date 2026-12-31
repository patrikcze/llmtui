// Package modelprofile tunes defaults per local model family: context
// window, temperature, prompt style, and capability hints. Profiles live in
// config; built-ins cover common families.
package modelprofile

import (
	"strings"

	"github.com/patrikcze/llmtui/internal/provider"
)

// Profile describes how to treat one family of models.
type Profile struct {
	Name                 string
	Match                []string // lowercase substrings of model IDs
	ContextWindow        int
	PreferredTemperature float64
	SupportsJSONMode     bool
	PromptStyle          string // direct | plain | coding_assistant
	ReasoningHint        bool
	Configured           bool // from the config file, not built in
}

// Default is the fallback profile when nothing matches.
func Default() Profile {
	return Profile{
		Name:                 "default",
		ContextWindow:        8192,
		PreferredTemperature: 0.7,
		PromptStyle:          "plain",
	}
}

// BuiltIn returns the built-in profiles, checked in order. Config-defined
// profiles are matched before these.
func BuiltIn() []Profile {
	return []Profile{
		{
			// Qwen3.8's recommended inference defaults differ materially from
			// older Qwen generations, so it must precede the generic Qwen match.
			Name:                 "qwen3.8",
			Match:                []string{"qwen3.8"},
			ContextWindow:        262144,
			PreferredTemperature: 1.0,
			SupportsJSONMode:     true,
			PromptStyle:          "direct",
			ReasoningHint:        true,
		},
		{
			Name:                 "coder",
			Match:                []string{"coder", "codellama", "deepseek", "starcoder", "codegemma", "codestral"},
			ContextWindow:        32768,
			PreferredTemperature: 0.25,
			SupportsJSONMode:     true,
			PromptStyle:          "coding_assistant",
			ReasoningHint:        true,
		},
		{
			Name:                 "qwen",
			Match:                []string{"qwen", "qwythos"},
			ContextWindow:        32768,
			PreferredTemperature: 0.6,
			SupportsJSONMode:     true,
			PromptStyle:          "direct",
			ReasoningHint:        true,
		},
		{
			// gpt-oss-20b/120b: OpenAI's open-weight reasoning+tool-calling
			// models, 131072-token native context.
			Name:                 "gpt-oss",
			Match:                []string{"gpt-oss"},
			ContextWindow:        131072,
			PreferredTemperature: 0.6,
			SupportsJSONMode:     true,
			PromptStyle:          "coding_assistant",
			ReasoningHint:        true,
		},
		{
			Name:                 "llama",
			Match:                []string{"llama", "mistral", "mixtral"},
			ContextWindow:        8192,
			PreferredTemperature: 0.7,
			PromptStyle:          "plain",
		},
		{
			Name:                 "gemma",
			Match:                []string{"gemma"},
			ContextWindow:        8192,
			PreferredTemperature: 0.7,
			PromptStyle:          "plain",
		},
	}
}

// Match finds the first profile whose patterns match the model ID as a
// whole segment, not an arbitrary substring. Configured profiles go before
// built-in ones. They come from a map without an order, so among several that
// match, the one with the longest matching pattern wins, then the first by
// name. Built-in profiles are checked in slice order.
func Match(profiles []Profile, modelID string) (Profile, bool) {
	id := strings.ToLower(modelID)
	best, longest, builtIn := Default(), 0, -1
	for i, p := range profiles {
		length := 0
		for _, pat := range p.Match {
			if len(pat) > length && matchesSegment(id, strings.ToLower(pat)) {
				length = len(pat)
			}
		}
		switch {
		case length == 0:
		case !p.Configured:
			if builtIn < 0 {
				builtIn = i
			}
		case length > longest || length == longest && p.Name < best.Name:
			best, longest = p, length
		}
	}
	if longest == 0 && builtIn >= 0 {
		return profiles[builtIn], true
	}
	return best, longest > 0
}

// matchesSegment reports whether pat occurs in id with a letter not
// directly attached on either side. Plain strings.Contains would let
// "coder" match "encoder" or "decoder" (both literally contain "coder" as a
// substring of a longer word), silently assigning the coding-assistant
// profile — 32768-token window, low temperature, coding prompt style — to
// unrelated models. Digits are deliberately allowed to sit directly against
// the pattern: model IDs routinely attach a version number with no
// separator ("qwen3", "llama3.1", "gemma3"), and that must keep matching.
// Delegates to provider.MatchesWordBoundary — see that doc comment for why
// this stays a separate, broader matcher from provider's narrow GPT-OSS
// family check rather than one merged package.
func matchesSegment(id, pat string) bool {
	return provider.MatchesWordBoundary(id, pat)
}

// ByName finds a profile by exact name, for `/profile set <name>`.
func ByName(profiles []Profile, name string) (Profile, bool) {
	for _, p := range profiles {
		if p.Name == name {
			return p, true
		}
	}
	if name == "default" {
		return Default(), true
	}
	return Profile{}, false
}
