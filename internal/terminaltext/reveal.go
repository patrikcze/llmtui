package terminaltext

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reveal prepares untrusted text for a surface where someone decides whether
// to allow an action. Where Sanitize removes what a terminal would interpret,
// Reveal spells it out: escape sequences and other controls, direction
// overrides and isolates, invisible characters, look-alike spaces, and invalid
// bytes appear as ⟨U+202E⟩ or ⟨0xFF⟩. Ordinary text in any script is
// unchanged, including the joiners and selectors that Persian, Indic scripts
// and emoji need. Newlines are kept and tabs become spaces.
//
// The result is for reading only and never replaces the value acted upon.
func Reveal(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	previous := rune(0)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "⟨0x%02X⟩", s[i])
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("    ")
		case deceptive(r, previous, s[i+size:]):
			fmt.Fprintf(&b, "⟨U+%04X⟩", r)
		default:
			b.WriteRune(r)
		}
		previous = r
		i += size
	}
	return b.String()
}

const (
	zeroWidthNonJoiner = '\u200c'
	zeroWidthJoiner    = '\u200d'
	blackFlag          = '\U0001f3f4'
)

func deceptive(r, previous rune, rest string) bool {
	switch {
	case r < utf8.RuneSelf:
		return unicode.IsControl(r)
	case r == zeroWidthJoiner || r == zeroWidthNonJoiner:
		// They shape text between two characters of a script that uses them,
		// or join emoji. Next to ASCII, or doubled, they only hide.
		next, _ := utf8.DecodeRuneInString(rest)
		return !joinable(previous) || !joinable(next)
	case r >= 0xfe00 && r <= 0xfe0f:
		// Emoji presentation, including keycaps such as "1️⃣".
		return previous == 0 || unicode.In(previous, unicode.Latin, unicode.Variation_Selector) || unicode.IsSpace(previous)
	case r >= 0xe0100 && r <= 0xe01ef:
		return !unicode.Is(unicode.Han, previous)
	case r >= 0xe0020 && r <= 0xe007f:
		// Tags spell the region of a flag such as Scotland's.
		return previous != blackFlag && (previous < 0xe0020 || previous > 0xe007f)
	case r == '\u3000': // the ordinary space of Chinese and Japanese text
		return false
	case unicode.IsSpace(r), unicode.Is(unicode.Zs, r), unicode.IsControl(r), unicode.Is(unicode.Cf, r):
		return true
	case unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r): // Hangul fillers and similar
		return true
	case unicode.Is(unicode.Co, r):
		return true
	}
	return false
}

func joinable(r rune) bool {
	return r >= utf8.RuneSelf && r != utf8.RuneError &&
		(unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsSymbol(r))
}
