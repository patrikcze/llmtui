package provider

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveModelProtocolGPTOSS(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, architecture string
		want                      bool
	}{
		{name: "openai id", model: "openai/gpt-oss-20b", want: true},
		{name: "ollama id", model: "gpt-oss:20b", want: true},
		{name: "gguf path", model: "/models/gpt-oss-20b-MXFP4.gguf", want: true},
		{name: "architecture wins", model: "custom.gguf", architecture: "gpt-oss", want: true},
		{name: "not substring", model: "mygpt-ossified-model", want: false},
		{name: "ordinary model", model: "qwen3:8b", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ResolveModelProtocol(test.model, test.architecture)
			if (got.Family == ModelFamilyGPTOSS) != test.want {
				t.Fatalf("ResolveModelProtocol(%q, %q) = %+v", test.model, test.architecture, got)
			}
		})
	}
}

func TestGPTOSSReasoningEffort(t *testing.T) {
	t.Parallel()
	protocol := ResolveModelProtocol("gpt-oss:20b", "")
	for _, test := range []struct {
		configured, want string
		ok               bool
	}{
		{"", "medium", true}, {"auto", "medium", true}, {"on", "medium", true},
		{"low", "low", true}, {"medium", "medium", true}, {"high", "high", true},
		{"off", "", false}, {"max", "", false},
	} {
		got, ok := ReasoningEffort(protocol, test.configured)
		if got != test.want || ok != test.ok {
			t.Errorf("ReasoningEffort(%q) = %q, %v; want %q, %v", test.configured, got, ok, test.want, test.ok)
		}
	}
}

func TestContainsHarmonyControlToken(t *testing.T) {
	t.Parallel()
	if !ContainsHarmonyControlToken("answer<|channel|>analysis") {
		t.Fatal("expected Harmony control token to be rejected")
	}
	if ContainsHarmonyControlToken("ordinary <angle> text") {
		t.Fatal("ordinary text was rejected")
	}
}

// feedGuard pushes every delta through the guard and returns the
// concatenated emitted text, failing the test immediately if Feed rejects
// the stream.
func feedGuard(t *testing.T, g *HarmonyContentGuard, deltas ...string) string {
	t.Helper()
	var out strings.Builder
	for _, delta := range deltas {
		emitted, err := g.Feed(delta)
		if err != nil {
			t.Fatalf("Feed(%q) returned %v, want no error", delta, err)
		}
		out.WriteString(emitted)
	}
	return out.String()
}

func TestHarmonyContentGuardRejectsRecipientMarker(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		deltas []string
	}{
		{"known dotted form", []string{"to=functions.read_file"}},
		{"space-separated form", []string{"to=functions grep..."}},
		{"stripped remnant", []string{"to=...?"}},
		// This is the shape actually observed from LM Studio serving
		// gpt-oss: the recipient name is corrupted into unrelated bytes by
		// a decode failure, but the "to=" marker itself survives intact.
		// The guard must reject it on the marker, not on a catalog of
		// previously observed corruptions.
		{"arbitrary corruption after the marker", []string{"to=..??…?????…???—???……"}},
		{"leading whitespace before the marker", []string{"  \n", "to=functions.x"}},
		{"marker split across stream chunks", []string{"t", "o", "=functions.x"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var g HarmonyContentGuard
			var err error
			for _, delta := range test.deltas {
				var emitted string
				emitted, err = g.Feed(delta)
				if err != nil {
					break
				}
				if emitted != "" {
					t.Fatalf("Feed(%q) emitted %q before the marker was rejected", delta, emitted)
				}
			}
			if err == nil {
				_, err = g.Finish()
			}
			if !errors.Is(err, ErrHarmonyProtocol) {
				t.Fatalf("got err = %v, want ErrHarmonyProtocol", err)
			}
		})
	}
}

func TestHarmonyContentGuardPassesOrdinaryContent(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		deltas []string
	}{
		{"plain sentence", []string{"The event was created."}},
		// Shares a prefix with the marker but diverges before it completes;
		// must not be held back or rejected.
		{"prefix of the marker that diverges", []string{"together, we can plan this."}},
		{"marker-length prefix split across chunks", []string{"t", "o", "day is a good day"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var g HarmonyContentGuard
			var got strings.Builder
			got.WriteString(feedGuard(t, &g, test.deltas...))
			tail, err := g.Finish()
			if err != nil {
				t.Fatalf("Finish() returned %v, want no error", err)
			}
			got.WriteString(tail)
			want := strings.Join(test.deltas, "")
			if got.String() != want {
				t.Fatalf("got %q, want %q", got.String(), want)
			}
		})
	}
}

// TestHarmonyContentGuardFlushesUnresolvedPrefixAtFinish covers a turn whose
// entire visible content is a strict prefix of the marker (e.g. the model's
// whole answer is the word "to") with nothing more ever arriving. The
// marker never completes, so Finish must release it as ordinary content
// instead of treating an unresolved prefix as a confirmed violation — a
// real, no-arguments tool-call-only turn (see
// TestGPTOSSResponseKeepsThinkingPrivate in the ollama package) hits this
// same path with empty content.
func TestHarmonyContentGuardFlushesUnresolvedPrefixAtFinish(t *testing.T) {
	t.Parallel()
	var g HarmonyContentGuard
	emitted, err := g.Feed("to")
	if err != nil || emitted != "" {
		t.Fatalf("Feed(%q) = (%q, %v), want (\"\", nil) while still ambiguous", "to", emitted, err)
	}
	tail, err := g.Finish()
	if err != nil {
		t.Fatalf("Finish() = %v, want no error for an unresolved marker prefix", err)
	}
	if tail != "to" {
		t.Fatalf("Finish() = %q, want the held-back %q flushed through", tail, "to")
	}
}

func TestResolveModelProtocolQwen38(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, architecture string
		want                      bool
	}{
		{name: "lm studio id", model: "qwen/qwen3.8-27b", want: true},
		{name: "hugging face id", model: "Qwen/Qwen3.8-27B", want: true},
		{name: "ollama tag", model: "qwen3.8:27b", want: true},
		{name: "mlx underscore", model: "mlx-community/Qwen3_8-27B-4bit", want: true},
		{name: "hyphenated", model: "qwen-3.8", want: true},
		{name: "gguf path", model: "/models/Qwen3.8-27B-Q4_K_M.gguf", want: true},
		{name: "architecture", model: "custom.gguf", architecture: "qwen3.8", want: true},
		{name: "longer version", model: "qwen3.80-test", want: false},
		{name: "qwen3 8b underscore", model: "qwen3_8b", want: false},
		{name: "qwen3 8b ollama", model: "qwen3:8b", want: false},
		{name: "qwen3 8b hyphen", model: "Qwen/Qwen3-8B", want: false},
		{name: "qwen3.6", model: "qwen3.6-35b-a3b", want: false},
		{name: "qwen2.5", model: "qwen2.5-7b", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ResolveModelProtocol(test.model, test.architecture)
			if (got.Family == ModelFamilyQwen38) != test.want {
				t.Fatalf("ResolveModelProtocol(%q, %q) = %+v", test.model, test.architecture, got)
			}
			if test.want && (got.HarmonyRequired || got.DefaultReasoningEffort != "") {
				t.Fatalf("Qwen 3.8 protocol = %+v, want no Harmony and no default effort", got)
			}
		})
	}
}

func TestQwen38ReasoningEffort(t *testing.T) {
	t.Parallel()
	protocol := ResolveModelProtocol("qwen3.8-27b", "")
	for _, test := range []struct {
		configured, want string
		ok               bool
	}{
		{"low", "low", true}, {"medium", "medium", true},
		// The official template raises an exception for "high".
		{"high", "xhigh", true}, {"HIGH", "xhigh", true}, {"xhigh", "xhigh", true},
		{"", "", false}, {"auto", "", false}, {"on", "", false}, {"off", "", false}, {"max", "", false},
	} {
		got, ok := ReasoningEffort(protocol, test.configured)
		if got != test.want || ok != test.ok {
			t.Errorf("ReasoningEffort(%q) = %q, %v; want %q, %v", test.configured, got, ok, test.want, test.ok)
		}
	}
	if got, ok := ReasoningEffort(ResolveModelProtocol("qwen3:8b", ""), "high"); ok || got != "" {
		t.Errorf("unknown family ReasoningEffort(high) = %q, %v; want none", got, ok)
	}
}

func TestResolveModelProtocolQwen4(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, architecture string
		want                      bool
	}{
		{name: "hugging face id", model: "Qwen/Qwen4-35B-A3B", want: true},
		{name: "lm studio id", model: "qwen/qwen4-35b-a3b", want: true},
		{name: "ollama tag", model: "qwen4:35b", want: true},
		{name: "bare", model: "qwen4", want: true},
		{name: "hyphenated", model: "qwen-4", want: true},
		{name: "split gguf path", model: "/models/Qwen4-35B-A3B-Uncensored-AD-IQ2_XXS-00001-of-00002.gguf", want: true},
		{name: "architecture is shared with Qwen 3.8-Flash-Next", model: "custom.gguf", architecture: "qwen4exp", want: false},
		{name: "qwen4exp id", model: "qwen4exp-test", want: false},
		{name: "longer version", model: "qwen4.5-30b", want: false},
		{name: "longer version underscore", model: "qwen4_5", want: false},
		{name: "two digits", model: "qwen40-7b", want: false},
		{name: "qwen3 4b", model: "Qwen/Qwen3-4B", want: false},
		{name: "qwen3 4b ollama", model: "qwen3:4b", want: false},
		{name: "letter before", model: "xqwen4", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ResolveModelProtocol(test.model, test.architecture)
			if (got.Family == ModelFamilyQwen4) != test.want {
				t.Fatalf("ResolveModelProtocol(%q, %q) = %+v", test.model, test.architecture, got)
			}
			if test.want && (!got.JinjaTemplateRequired || !got.ReasoningSupported || got.HarmonyRequired || got.DefaultReasoningEffort != "") {
				t.Fatalf("Qwen4 protocol = %+v", got)
			}
		})
	}
	if got := ResolveModelProtocol("Qwen3.8-Flash-Next-Q4.gguf", "qwen4exp"); got.Family != ModelFamilyQwen38 {
		t.Errorf("Qwen 3.8-Flash-Next resolved to %+v, want Qwen 3.8", got)
	}
}

func TestResolveGGUFModelProtocolUsesQwen4PreTokenizer(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, architecture, pre string
		want                           ModelFamily
	}{
		{name: "renamed Qwen4 file", model: "/models/local.gguf", architecture: "qwen4exp", pre: "qwen4", want: ModelFamilyQwen4},
		{name: "case and space", model: "/models/local.gguf", pre: " QWEN4 ", want: ModelFamilyQwen4},
		{name: "Qwen 3.8-Flash-Next shares the architecture", model: "/models/Qwen3.8-Flash-Next.gguf", architecture: "qwen4exp", pre: "qwen35", want: ModelFamilyQwen38},
		{name: "other pre-tokenizer falls back", model: "/models/gpt-oss-20b.gguf", pre: "gpt-4o", want: ModelFamilyGPTOSS},
		{name: "unknown", model: "/models/local.gguf", pre: "llama-bpe", want: ModelFamilyUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ResolveGGUFModelProtocol(test.model, test.architecture, test.pre); got.Family != test.want {
				t.Fatalf("family = %v, want %v", got.Family, test.want)
			}
		})
	}
}

func TestQwen4ReasoningEffort(t *testing.T) {
	t.Parallel()
	protocol := ResolveModelProtocol("qwen4-35b-a3b", "")
	if !HasReasoningEffortLevels(protocol) {
		t.Fatal("Qwen4 has effort levels")
	}
	for _, test := range []struct {
		configured, want string
		ok               bool
	}{
		// The official template takes xhigh, high, low and off only.
		{"low", "low", true}, {"medium", "high", true}, {"high", "xhigh", true}, {"XHIGH", "xhigh", true},
		{"", "", false}, {"auto", "", false}, {"on", "", false}, {"off", "", false}, {"max", "", false},
	} {
		got, ok := ReasoningEffort(protocol, test.configured)
		if got != test.want || ok != test.ok {
			t.Errorf("ReasoningEffort(%q) = %q, %v; want %q, %v", test.configured, got, ok, test.want, test.ok)
		}
	}
	if HasReasoningEffortLevels(ResolveModelProtocol("gpt-oss-20b", "")) || HasReasoningEffortLevels(ModelProtocol{}) {
		t.Error("only Qwen 3.8 and Qwen4 have template effort levels")
	}
}
