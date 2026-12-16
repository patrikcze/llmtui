package llamart

import (
	"testing"

	"github.com/hybridgroup/yzma/pkg/llama"
)

func TestVisibleControlTokens(t *testing.T) {
	// Token ids and types as in Qwen4-35B-A3B's GGUF vocabulary, where the
	// reasoning and tool delimiters are control tokens (type 3).
	qwen4 := map[string]llama.Token{"<think>": 248068, "</think>": 248069, "<tool_call>": 248058, "</tool_call>": 248059}
	tests := []struct {
		name     string
		vocab    map[string][]llama.Token
		control  map[llama.Token]bool
		want     []llama.Token
		excluded []llama.Token
	}{
		{
			name: "qwen4 control delimiters become visible",
			vocab: map[string][]llama.Token{
				"<think>": {qwen4["<think>"]}, "</think>": {qwen4["</think>"]},
				"<tool_call>": {qwen4["<tool_call>"]}, "</tool_call>": {qwen4["</tool_call>"]},
			},
			control: map[llama.Token]bool{248068: true, 248069: true, 248058: true, 248059: true, 248046: true},
			want:    []llama.Token{248068, 248069, 248058, 248059},
			// <|im_end|> is control too but is not a delimiter.
			excluded: []llama.Token{248046},
		},
		{
			name: "user-defined delimiters (Qwen3) are left alone",
			vocab: map[string][]llama.Token{
				"<think>": {151667}, "</think>": {151668}, "<tool_call>": {151657}, "</tool_call>": {151658},
			},
			control:  map[llama.Token]bool{},
			excluded: []llama.Token{151667, 151668, 151657, 151658},
		},
		{
			name: "multi-token spellings are not single delimiters",
			vocab: map[string][]llama.Token{
				"<think>": {27, 26865, 29}, "</think>": {522, 26865, 29},
			},
			control:  map[llama.Token]bool{27: true, 29: true},
			excluded: []llama.Token{27, 29, 522, 26865},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := visibleControlTokens(
				func(text string) []llama.Token { return tt.vocab[text] },
				func(token llama.Token) bool { return tt.control[token] },
			)
			if len(got) != len(tt.want) {
				t.Fatalf("visible = %v, want %v", got, tt.want)
			}
			for _, token := range tt.want {
				if !got[token] {
					t.Errorf("token %d not visible", token)
				}
			}
			for _, token := range tt.excluded {
				if got[token] {
					t.Errorf("token %d must stay hidden", token)
				}
			}
		})
	}
}
