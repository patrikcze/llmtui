// Package redact holds the one shared, best-effort secret-shaped-text
// pattern used before writing a bounded record to disk (agent runs,
// project facts, episode summaries). It is not a secret manager and it is
// not exhaustive — see Secrets' doc comment — so callers must still avoid
// storing raw prompts, tool output, or credentials in the first place;
// this is a last-line pattern match, not a substitute for that discipline.
//
// A leaf package with no internal imports, so every caller (internal/agent,
// internal/history, internal/memoryindex, ...) can depend on it without
// creating an import cycle.
package redact

import (
	"regexp"
)

const placeholder = "[REDACTED]"

// credentialName matches the end of a key that names a credential, together
// with the closing quote a JSON or YAML key may have, plain or escaped.
const credentialName = `(?:token|secret|password|passwd|api[_-]?key|(?:secret|access|private)[_-]?key)\\*["']?`

var (
	privateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [^-\n]*PRIVATE KEY-----.*?(?:-----END [^-\n]*PRIVATE KEY-----|\z)`)

	// An authorization value is a scheme followed by its credentials. Schemes
	// with comma-separated parameters take the rest of the line.
	authorizationPattern = regexp.MustCompile(`(?i)(authorization\\*["']?\s*[=:]\s*\\*["']?)` +
		`(?:(?:digest|hawk|aws4-hmac-sha256)\s[^\r\n]*|(?:(?:basic|bearer|token|negotiate|apikey)\s+)?\\*[^\s,;"'\\}]+)`)
	bearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}`)

	// Quoted values run to their closing quote, so spaces and punctuation
	// inside them are covered. An unterminated one runs to the end.
	escapedAssignmentPattern = regexp.MustCompile(`(?i)(` + credentialName + `\s*[=:]\s*)\\"(?:[^"\\]|\\[^"])*(\\"|$)`)
	doubleAssignmentPattern  = regexp.MustCompile(`(?i)(` + credentialName + `\s*[=:]\s*)"(?:[^"\\]|\\(?s:.))*("|\\?$)`)
	singleAssignmentPattern  = regexp.MustCompile(`(?i)(` + credentialName + `\s*[=:]\s*)'[^']*('|$)`)
	// Whatever the quoted patterns did not recognize, such as a value behind
	// several levels of escaping, runs to the next separator. A value they did
	// replace is its own first alternative, ending at its closing quote, so
	// that whatever follows it is still examined.
	bareAssignmentPattern = regexp.MustCompile(`(?i)(` + credentialName + `\s*[=:]\s*)` +
		`(?:(\\*["']\[REDACTED\]\\*(?:["']|$))|\\*["']?[^\s,;}"'\\][^\s,;}]*)`)

	// GitHub issues ghp_, gho_, ghu_, ghs_, ghr_ and github_pat_ tokens; the
	// hyphenated spellings are kept for the shapes older records used. The
	// leading group stands in for a boundary, because "_" counts as a word
	// character and a token may follow one.
	githubKeyPattern = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]|github_pat)_(?:[A-Za-z0-9_-]|\.[A-Za-z0-9]){16,}`)
	keyPattern       = regexp.MustCompile(`\b(?:sk|ghp|github_pat)-[A-Za-z0-9_-]{8,}\b`)
)

// Secrets replaces likely private-key blocks, authorization values, bearer
// tokens, credential assignments (key=value, key: value, and quoted JSON or
// YAML forms), and sk-/GitHub style API keys with a fixed placeholder. It is a
// best-effort pattern match, not a secret scanner: it catches the shapes
// llmtui's own persisted records have been observed to carry, nothing more.
// Applying it twice gives the same result as applying it once.
func Secrets(value string) string {
	value = privateKeyPattern.ReplaceAllString(value, "[REDACTED PRIVATE KEY]")
	value = authorizationPattern.ReplaceAllString(value, `${1}[REDACTED]`)
	value = bearerPattern.ReplaceAllString(value, "Bearer [REDACTED]")
	value = escapedAssignmentPattern.ReplaceAllString(value, `${1}\"[REDACTED]${2}`)
	value = doubleAssignmentPattern.ReplaceAllString(value, `${1}"[REDACTED]${2}`)
	value = singleAssignmentPattern.ReplaceAllString(value, `${1}'[REDACTED]${2}`)
	value = bareAssignmentPattern.ReplaceAllStringFunc(value, redactBare)
	return Keys(value)
}

// Keys replaces only sk- and GitHub style API keys, which their own format
// identifies. Unlike Secrets it never hides something for standing where a
// credential would.
func Keys(value string) string {
	value = githubKeyPattern.ReplaceAllString(value, "${1}[REDACTED KEY]")
	return keyPattern.ReplaceAllString(value, "[REDACTED KEY]")
}

func redactBare(match string) string {
	parts := bareAssignmentPattern.FindStringSubmatch(match)
	if parts[2] != "" {
		return match // already replaced, quotes kept
	}
	return parts[1] + placeholder
}
