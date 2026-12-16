package llamart

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

// TestQwen4RuntimeIntegration loads a real Qwen4 GGUF once and checks what
// b12774 could not do: the "qwen4" pre-tokenizer, the qwen4exp 35B-A3B
// architecture, split-file loading, the model's own Jinja template,
// reasoning routing and native tool calls.
//
// It is opt-in and separate from LLMTUI_TEST_GGUF because a Qwen4-35B-A3B
// file is tens of gigabytes: set LLMTUI_TEST_QWEN4_GGUF to the GGUF (the
// first part of a split model) and YZMA_LIB to the pinned runtime.
func TestQwen4RuntimeIntegration(t *testing.T) {
	libraryPath := os.Getenv("YZMA_LIB")
	modelPath := os.Getenv("LLMTUI_TEST_QWEN4_GGUF")
	if libraryPath == "" || modelPath == "" {
		t.Skip("set YZMA_LIB and LLMTUI_TEST_QWEN4_GGUF to run the Qwen4 integration test")
	}
	gpuLayers := -1
	if os.Getenv("LLMTUI_TEST_CPU") == "1" {
		gpuLayers = 0
	}
	opts := embedded.Options{
		ModelPath:   modelPath,
		LibraryPath: libraryPath,
		ContextSize: 8192,
		GPULayers:   gpuLayers,
		BatchSize:   512,
		Sampling:    embedded.Sampling{TopK: 20, MinP: 0.05, Seed: 1},
	}
	runtime := New()
	started := time.Now()
	meta, err := runtime.Load(context.Background(), opts, nil)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	defer func() {
		if err := runtime.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	t.Logf("load: %s; architecture %s; %s; model %.2f GiB; parameters %.2fB; context %d",
		time.Since(started).Round(time.Millisecond), meta.Architecture, meta.Quantization,
		float64(meta.SizeBytes)/(1<<30), float64(meta.Parameters)/1e9, meta.ContextSize)
	if meta.Architecture != "qwen4exp" {
		t.Errorf("architecture = %q, want qwen4exp", meta.Architecture)
	}
	if meta.Protocol.Family != provider.ModelFamilyQwen4 || !meta.Protocol.JinjaTemplateRequired {
		t.Fatalf("protocol = %+v, want Qwen4 with a required Jinja template", meta.Protocol)
	}
	if !meta.HasTemplate {
		t.Fatal("Qwen4 GGUF has no chat template")
	}

	t.Run("reasoning off answers directly", func(t *testing.T) {
		got := generateIntegration(t, runtime, embedded.GenRequest{
			Messages:  []provider.Message{{Role: provider.RoleUser, Content: "Reply with exactly the single word: pong"}},
			Reasoning: "off",
			MaxTokens: 24,
		})
		t.Logf("off: %d prompt + %d completion tokens in %s; text %q", got.result.PromptTokens, got.result.CompletionTokens, got.elapsed.Round(time.Millisecond), got.text)
		if got.reasoning != "" {
			t.Errorf("reasoning off produced reasoning %q", got.reasoning)
		}
		if !strings.Contains(strings.ToLower(got.text), "pong") {
			t.Errorf("text = %q, want pong", got.text)
		}
		if strings.Contains(got.text, "<think>") || strings.Contains(got.text, "</think>") {
			t.Errorf("think tags leaked into text: %q", got.text)
		}
	})

	t.Run("reasoning is routed apart from the answer", func(t *testing.T) {
		got := generateIntegration(t, runtime, embedded.GenRequest{
			Messages:  []provider.Message{{Role: provider.RoleUser, Content: "What is 17 + 25? Answer with the number only."}},
			Reasoning: "low",
			MaxTokens: 512,
		})
		t.Logf("low: %d prompt + %d completion tokens in %s; reasoning %d bytes; text %q", got.result.PromptTokens, got.result.CompletionTokens, got.elapsed.Round(time.Millisecond), len(got.reasoning), got.text)
		// Qwen4's </think> is a control token: before visibleControlTokens it
		// rendered as nothing, and the answer stayed in the reasoning stream.
		if strings.Contains(got.text, "<think>") || strings.Contains(got.text, "</think>") ||
			strings.Contains(got.reasoning, "</think>") {
			t.Errorf("think tags leaked: text %q, reasoning %q", got.text, got.reasoning)
		}
		if !strings.Contains(got.text, "42") {
			t.Errorf("text = %q (reasoning %q), want the answer 42 outside reasoning", got.text, got.reasoning)
		}
	})

	for _, reasoning := range []string{"off", "low"} {
		t.Run("native tool call reasoning "+reasoning, func(t *testing.T) {
			qwen4ToolCall(t, runtime, opts, reasoning)
		})
	}
}

// qwen4ToolCall asks for one weather call. With reasoning low the call
// follows a closed think block (low keeps the reasoning, and the run,
// bounded).
func qwen4ToolCall(t *testing.T, runtime *Runtime, opts embedded.Options, reasoning string) {
	t.Helper()
	toolFormat, ok := embedded.ResolveToolFormat(opts.ToolFormat, opts.ModelPath)
	if !ok {
		toolFormat = embedded.ToolFormatQwen
	}
	var visible strings.Builder
	result, err := runtime.Generate(context.Background(), embedded.GenRequest{
		Messages: []provider.Message{{
			Role:    provider.RoleUser,
			Content: "Use the weather tool for Prague. Do not answer from memory.",
		}},
		Tools: []provider.ToolSpec{{
			Name:        "weather",
			Description: "Get current weather for a city",
			Parameters:  []byte(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		}},
		ToolFormat: toolFormat,
		Reasoning:  reasoning,
		MaxTokens:  1024,
	}, func(delta embedded.GenDelta) {
		if delta.Kind == embedded.DeltaText {
			visible.WriteString(delta.Text)
		}
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if len(result.ToolCalls) != 1 || result.ToolCalls[0].Name != "weather" {
		t.Fatalf("ToolCalls = %+v, visible = %q", result.ToolCalls, visible.String())
	}
	var arguments map[string]any
	err = json.Unmarshal([]byte(result.ToolCalls[0].Arguments), &arguments)
	city, _ := arguments["city"].(string)
	if err != nil || !strings.Contains(strings.ToLower(city), "prague") {
		t.Errorf("arguments = %q, error = %v", result.ToolCalls[0].Arguments, err)
	}
	if strings.Contains(visible.String(), "<tool_call>") || strings.Contains(visible.String(), "<function=") {
		t.Errorf("tool markup leaked into visible text: %q", visible.String())
	}
}
