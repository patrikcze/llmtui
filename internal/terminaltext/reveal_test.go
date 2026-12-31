package terminaltext

import (
	"strings"
	"testing"
)

func TestRevealShowsWhatATerminalWouldHide(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"direction override": {"notes\u202etxt.sh", "notes⟨U+202E⟩txt.sh"},
		"isolates":           {"a\u2066b\u2069", "a⟨U+2066⟩b⟨U+2069⟩"},
		"direction marks":    {"a\u200e\u200f\u061cb", "a⟨U+200E⟩⟨U+200F⟩⟨U+061C⟩b"},
		"zero width space":   {"rm\u200b-rf", "rm⟨U+200B⟩-rf"},
		"joiner in ASCII":    {"pay\u200dpal", "pay⟨U+200D⟩pal"},
		"joiner at the end":  {"س\u200c", "س⟨U+200C⟩"},
		"byte order mark":    {"\ufeffx", "⟨U+FEFF⟩x"},
		"soft hyphen":        {"a\u00adb", "a⟨U+00AD⟩b"},
		"no-break space":     {"rm\u00a0x", "rm⟨U+00A0⟩x"},
		"line separator":     {"a\u2028b", "a⟨U+2028⟩b"},
		"Hangul filler":      {"a\u3164b", "a⟨U+3164⟩b"},
		"tags":               {"a\U000e0041", "a⟨U+E0041⟩"},
		"selector on Latin":  {"a\ufe0f", "a⟨U+FE0F⟩"},
		"escape sequence":    {"\x1b[2Kok\r", "⟨U+001B⟩[2Kok⟨U+000D⟩"},
		"C1 control":         {"a\u009bb", "a⟨U+009B⟩b"},
		"invalid bytes":      {"a\xffb", "a⟨0xFF⟩b"},
		"tab and newline":    {"a\tb\n", "a    b\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Reveal(tc.input); got != tc.want {
				t.Errorf("Reveal(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRevealKeepsOrdinaryText(t *testing.T) {
	for _, text := range []string{
		"příliš žluťoučký kůň", "שלום עולם", "مرحبا بالعالم", "می\u200cخواهم", "क्\u200dष", "日本語\u3000テキスト",
		"👩\u200d💻 👨\u200d👩\u200d👧 ❤\ufe0f 1\ufe0f\u20e3 🇨🇿", "e\u0301", "葛\U000e0100", "👩🏽\u200d🚀", "👁\ufe0f\u200d🗨\ufe0f",
		"🏴\U000e0067\U000e0062\U000e0073\U000e0063\U000e0074\U000e007f",
	} {
		if got := Reveal(text); got != text {
			t.Errorf("Reveal(%q) = %q, want it unchanged", text, got)
		}
	}
	if got := Reveal(strings.Repeat("a", 3)); got != "aaa" {
		t.Error(got)
	}
}
