package llamart

import (
	"os"
	"strings"
	"testing"

	"github.com/hybridgroup/yzma/pkg/llama"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

// testdata/qwen4-35b-a3b.jinja is llama.cpp's models/templates/Qwen4-35B-A3B.jinja,
// unmodified, at llama.cpp v1.2.0 (b13368, commit 7b923e60), the runtime
// llmtui pins. sha256 50383841da44f207c2963a785171af043576cd160e905140878537cf72dd4e78.
// It is the full official template: macros, namespaces, a sorted tool-result
// pass, {% generation %} blocks and raise_exception guards on efforts.
func qwen4Template(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/qwen4-35b-a3b.jinja")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func qwen4Protocol(t *testing.T) provider.ModelProtocol {
	t.Helper()
	protocol := provider.ResolveGGUFModelProtocol("/models/renamed.gguf", "qwen4exp", "qwen4")
	if protocol.Family != provider.ModelFamilyQwen4 || !protocol.JinjaTemplateRequired {
		t.Fatalf("protocol = %+v, want Qwen4 with a required Jinja template", protocol)
	}
	return protocol
}

// failingNative records any use of llama.cpp's restricted renderer, which
// recognizes the Qwen4 template only as generic ChatML.
func failingNative(t *testing.T) nativeTemplateRenderer {
	return func(string, []llama.ChatMessage) (string, error) {
		t.Helper()
		t.Error("llama_chat_apply_template was used for a Qwen4 template")
		return "<|im_start|>user\nhi<|im_end|>\n<|im_start|>assistant\n", nil
	}
}

func TestQwen4TemplateCompilesAndOwnsEveryPrompt(t *testing.T) {
	template := qwen4Template(t)
	protocol := qwen4Protocol(t)
	messages := []provider.Message{{Role: provider.RoleUser, Content: "hi"}}

	// Plain chat — auto reasoning, no tools, no effort — is the request the
	// native fast path used to take, dropping the template's system turn.
	rendered, err := renderChatTemplateWithProtocol(template, messages, nil, "auto", embedded.ReasoningEffortAuto, false, protocol, failingNative(t))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := "<|im_start|>system\nReasoning effort is set to high.<|im_end|>\n" +
		"<|im_start|>user\nhi<|im_end|>\n<|im_start|>assistant\n<think>"
	if rendered.text != want {
		t.Fatalf("rendered = %q\nwant       %q", rendered.text, want)
	}
	if !rendered.startsReasoning {
		t.Fatal("prompt ending in <think> must start the reasoning router in reasoning mode")
	}
}

func TestQwen4TemplateNativeFastPathStillServesOtherFamilies(t *testing.T) {
	// Guard against over-reach: only the Qwen4 protocol forces Jinja. The
	// same text under an unknown family keeps llama.cpp's renderer.
	calls := 0
	native := func(string, []llama.ChatMessage) (string, error) {
		calls++
		return "native", nil
	}
	rendered, err := renderChatTemplateWithProtocol(qwen4Template(t), []provider.Message{{Role: provider.RoleUser, Content: "hi"}}, nil, "auto", embedded.ReasoningEffortAuto, false, provider.ModelProtocol{}, native)
	if err != nil || rendered.text != "native" || calls != 1 {
		t.Fatalf("rendered = %q, calls = %d, err = %v", rendered.text, calls, err)
	}
}

func TestQwen4TemplateReasoningControls(t *testing.T) {
	template := qwen4Template(t)
	protocol := qwen4Protocol(t)
	messages := []provider.Message{{Role: provider.RoleUser, Content: "hi"}}
	tests := []struct {
		name       string
		reasoning  string
		configured embedded.ReasoningEffort
		effort     string
		thinking   bool
	}{
		{"auto keeps template default", "auto", embedded.ReasoningEffortAuto, "high", true},
		{"on keeps template default", "on", embedded.ReasoningEffortAuto, "high", true},
		{"think low", "low", embedded.ReasoningEffortAuto, "low", true},
		{"think medium maps to high", "medium", embedded.ReasoningEffortAuto, "high", true},
		{"think high maps to xhigh", "high", embedded.ReasoningEffortAuto, "xhigh", true},
		{"configured medium", "on", embedded.ReasoningEffortMedium, "high", true},
		{"configured xhigh", "auto", embedded.ReasoningEffortXHigh, "xhigh", true},
		{"request beats configured", "low", embedded.ReasoningEffortHigh, "low", true},
		{"off", "off", embedded.ReasoningEffortAuto, "off", false},
		// The template raises "Conflicting thinking settings" for
		// enable_thinking=false with any effort but off.
		{"off ignores configured effort", "off", embedded.ReasoningEffortHigh, "off", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := renderChatTemplateWithProtocol(template, messages, nil, tc.reasoning, tc.configured, false, protocol, failingNative(t))
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if !strings.HasPrefix(rendered.text, "<|im_start|>system\nReasoning effort is set to "+tc.effort+".") {
				t.Fatalf("rendered = %q, want effort %s", rendered.text, tc.effort)
			}
			wantSuffix := "<|im_start|>assistant\n<think></think>"
			if tc.thinking {
				wantSuffix = "<|im_start|>assistant\n<think>"
			}
			if !strings.HasSuffix(rendered.text, wantSuffix) {
				t.Fatalf("rendered = %q, want suffix %q", rendered.text, wantSuffix)
			}
			if rendered.startsReasoning != tc.thinking {
				t.Fatalf("startsReasoning = %v, want %v", rendered.startsReasoning, tc.thinking)
			}
		})
	}
}

func TestQwen4TemplateRejectsUnmappedEffort(t *testing.T) {
	// Guards the fixture: without the Qwen4 mapping, "medium" reaches the
	// template and its exception fires.
	_, err := renderChatTemplateWithProtocol(qwen4Template(t), []provider.Message{{Role: provider.RoleUser, Content: "hi"}}, nil, "on", embedded.ReasoningEffortMedium, false, provider.ModelProtocol{JinjaTemplateRequired: true}, failingNative(t))
	if err == nil || !strings.Contains(err.Error(), "Unexpected reasoning effort medium") {
		t.Fatalf("err = %v, want the template's effort exception", err)
	}
}

func TestQwen4TemplateRendersNativeToolTurns(t *testing.T) {
	protocol := qwen4Protocol(t)
	tools := []provider.ToolSpec{weatherToolSpec()}
	messages := []provider.Message{
		{Role: provider.RoleSystem, Content: "Be brief."},
		{Role: provider.RoleUser, Content: "Weather in Prague?"},
		{
			Role: provider.RoleAssistant,
			ToolCalls: []provider.ToolCall{{
				ID:        "call-1",
				Name:      "weather",
				Arguments: `{"city":"Prague","days":2}`,
			}},
		},
		{Role: provider.RoleTool, ToolCallID: "call-1", ToolName: "weather", Content: `{"temp":21}`},
	}
	rendered, err := renderChatTemplateWithProtocol(qwen4Template(t), messages, tools, "auto", embedded.ReasoningEffortAuto, false, protocol, failingNative(t))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, fragment := range []string{
		"<tools>\n{\"function\": {\"description\": \"Get weather\"",
		"<|im_start|>system\nBe brief.<|im_end|>\n",
		"<|im_start|>assistant\n<think></think><tool_call>\n<function=weather>\n" +
			"<parameter=city>\nPrague\n</parameter>\n<parameter=days>\n2\n</parameter>\n</function>\n</tool_call><|im_end|>\n",
		"<|im_start|>tool\n{\"temp\":21}\n<|im_end|>\n",
	} {
		if !strings.Contains(rendered.text, fragment) {
			t.Errorf("rendered prompt lacks %q:\n%s", fragment, rendered.text)
		}
	}
	if !strings.HasSuffix(rendered.text, "<|im_start|>assistant\n<think>") {
		t.Errorf("rendered prompt does not open the next reply with <think>: %q", rendered.text)
	}
}

func TestQwen4ToolCallOutputParses(t *testing.T) {
	// The exact block Qwen4's template teaches, as the model streams it after
	// its reasoning has been routed away.
	raw := "<tool_call>\n<function=weather>\n<parameter=city>\nPrague\n</parameter>\n" +
		"<parameter=days>\n2\n</parameter>\n</function>\n</tool_call>"
	format, ok := embedded.ResolveToolFormat(embedded.ToolFormatAuto, "/models/Qwen4-35B-A3B-IQ2_XXS-00001-of-00002.gguf")
	if !ok || format != embedded.ToolFormatQwen {
		t.Fatalf("tool format = %q, %v; want qwen", format, ok)
	}
	router := newToolOutputRouter(format, []provider.ToolSpec{weatherToolSpec()})
	var visible strings.Builder
	for _, piece := range []string{raw[:17], raw[17:61], raw[61:]} {
		for _, text := range router.Push(piece) {
			visible.WriteString(text)
		}
	}
	tail, calls, err := router.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	visible.WriteString(strings.Join(tail, ""))
	if strings.TrimSpace(visible.String()) != "" {
		t.Errorf("tool markup leaked as visible text: %q", visible.String())
	}
	if len(calls) != 1 || calls[0].Name != "weather" {
		t.Fatalf("calls = %+v", calls)
	}
	if !strings.Contains(calls[0].Arguments, `"city":"Prague"`) || !strings.Contains(calls[0].Arguments, `"days":2`) {
		t.Errorf("arguments = %s", calls[0].Arguments)
	}
}
