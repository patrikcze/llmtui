package llamart

import "github.com/hybridgroup/yzma/pkg/llama"

// visibleDelimiterTexts are the reasoning and tool-call delimiters that the
// reasoning router and the Qwen-style tool parser read from generated text.
var visibleDelimiterTexts = []string{"<think>", "</think>", "<tool_call>", "</tool_call>"}

// visibleControlTokens returns the vocabulary's control tokens whose text is
// exactly one of visibleDelimiterTexts. Generation renders pieces with
// special=false, so llama.cpp turns control tokens into empty text. Qwen3
// marks these delimiters user-defined, which renders anyway; Qwen4 marks
// them control, so without this set its </think> vanished, every answer and
// tool call after reasoning stayed in the reasoning stream, and a tool call's
// <tool_call> wrapper was lost. Other control tokens (end-of-turn and the
// like) stay hidden.
func visibleControlTokens(tokenize func(string) []llama.Token, isControl func(llama.Token) bool) map[llama.Token]bool {
	visible := map[llama.Token]bool{}
	for _, text := range visibleDelimiterTexts {
		tokens := tokenize(text)
		if len(tokens) == 1 && isControl(tokens[0]) {
			visible[tokens[0]] = true
		}
	}
	return visible
}
