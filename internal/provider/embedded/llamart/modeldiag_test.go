package llamart

import (
	"strings"
	"testing"
)

func TestUnsupportedModelHint(t *testing.T) {
	// Lines as llama.cpp b12774 logged them for Qwen4-35B-A3B, and for an
	// architecture it has never heard of.
	preTokenizerLog := []string{
		"llama_model_loader: - type iq2_xxs:  120 tensors",
		"llama_model_load: error loading model: error loading model vocabulary: unknown pre-tokenizer type: 'qwen4'",
		"llama_model_load_from_file_impl: failed to load model",
	}
	architectureLog := []string{
		"llama_model_load: error loading model: error loading model architecture: unknown model architecture: 'qwen9moe'",
	}
	tests := []struct {
		name       string
		lines      []string
		overridden bool
		want       []string
		absent     []string
	}{
		{
			name:  "pre-tokenizer on the pinned runtime",
			lines: preTokenizerLog,
			want:  []string{`pre-tokenizer "qwen4"`, "llama.cpp b12774", "pinned llama.cpp b13368 cannot load it", "LM Studio"},
		},
		{
			name:       "architecture through an override",
			lines:      architectureLog,
			overridden: true,
			want:       []string{`architecture "qwen9moe"`, "library_path or YZMA_LIB", "llama.cpp b13368 or newer"},
			absent:     []string{"pinned llama.cpp b13368 cannot"},
		},
		{
			name:  "unrelated failure",
			lines: []string{"llama_model_load: error loading model: tensor 'blk.0.attn_q.weight' data is not within the file bounds"},
		},
		{
			name:  "hostile name is made printable",
			lines: []string{"unknown pre-tokenizer type: 'evil\x1b[2Jname'"},
			want:  []string{`"evil?[2Jname"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hint := unsupportedModelHint(tt.lines, "b12774", "b13368", tt.overridden)
			if len(tt.want) == 0 {
				if hint != "" {
					t.Fatalf("hint = %q, want none", hint)
				}
				return
			}
			if !strings.HasPrefix(hint, "; this GGUF needs a newer llama.cpp") {
				t.Fatalf("hint = %q", hint)
			}
			for _, fragment := range tt.want {
				if !strings.Contains(hint, fragment) {
					t.Errorf("hint %q lacks %q", hint, fragment)
				}
			}
			for _, fragment := range tt.absent {
				if strings.Contains(hint, fragment) {
					t.Errorf("hint %q contains %q", hint, fragment)
				}
			}
		})
	}
	if hint := unsupportedModelHint(preTokenizerLog, "", "b13368", false); !strings.Contains(hint, "this llama.cpp runtime does not know") {
		t.Errorf("hint without a loaded version = %q", hint)
	}
}
