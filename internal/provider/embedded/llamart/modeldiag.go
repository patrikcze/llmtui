package llamart

import (
	"fmt"
	"regexp"
	"strings"
)

// llama.cpp refuses a GGUF written for a newer release with one of these
// load-log lines, then returns only an opaque "failed to load model". They are
// the usual symptom of a new model family (Qwen4's "qwen4" pre-tokenizer on
// b12774, for example), so Load names them instead of leaving the person to
// read the native log.
var (
	unknownPreTokenizerPattern = regexp.MustCompile(`unknown pre-tokenizer type: '([^']{1,64})'`)
	unknownArchitecturePattern = regexp.MustCompile(`unknown model architecture: '([^']{1,64})'`)
)

// unsupportedModelHint returns an actionable sentence, starting with "; ",
// when the captured native log shows llama.cpp rejecting the GGUF's
// pre-tokenizer or architecture, and "" otherwise. loaded is the llama.cpp
// version that ran (may be empty), pinned the build llmtui verifies, and
// overridden reports a library_path/YZMA_LIB runtime chosen by the person.
func unsupportedModelHint(lines []string, loaded, pinned string, overridden bool) string {
	kind, name := "", ""
	for i := len(lines) - 1; i >= 0 && kind == ""; i-- {
		if match := unknownPreTokenizerPattern.FindStringSubmatch(lines[i]); match != nil {
			kind, name = "pre-tokenizer", match[1]
		} else if match := unknownArchitecturePattern.FindStringSubmatch(lines[i]); match != nil {
			kind, name = "architecture", match[1]
		}
	}
	if kind == "" {
		return ""
	}
	runtime := "this llama.cpp runtime"
	if loaded = strings.TrimSpace(loaded); loaded != "" {
		runtime = "llama.cpp " + loaded
	}
	// Managed runtimes are hash-verified against the pin, so without an
	// override the loaded runtime is the pinned one.
	advice := fmt.Sprintf("llmtui's pinned llama.cpp %s cannot load it; update llmtui when a release pins a newer llama.cpp, or use a server that supports this model (llama-server, LM Studio, Ollama)", pinned)
	if overridden {
		advice = fmt.Sprintf("the runtime comes from library_path or YZMA_LIB: point it at llama.cpp %s or newer, or remove the override to use the verified pinned runtime", pinned)
	}
	return fmt.Sprintf(
		"; this GGUF needs a newer llama.cpp: %s does not know the model %s %q (%s)",
		runtime, kind, sanitizeModelName(name), advice,
	)
}

// sanitizeModelName keeps a GGUF-supplied name printable: the value comes
// from the model file, so control and non-ASCII bytes are replaced before
// the name reaches an error message rendered in the terminal.
func sanitizeModelName(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, name)
}
