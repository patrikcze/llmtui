package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

// TestEmbeddedMLXProviderIntegration drives the real factory, embedded
// provider, mlxrt client and llmtui-mlx-worker with native MLX. It is an
// opt-in lane: it needs Apple Silicon, a worker built with
// workers/mlx/build.sh, and a model imported with `llmtui mlx import`.
// It was validated with mlx-community/Qwen3-4B-Instruct-2507-4bit imported
// with --renderer qwen3-vl-instruct; see docs/embedded-mlx.md.
func TestEmbeddedMLXProviderIntegration(t *testing.T) {
	modelDir := os.Getenv("LLMTUI_TEST_MLX_MODEL")
	runtimeDir := os.Getenv("LLMTUI_TEST_MLX_RUNTIME")
	storeDir := os.Getenv("LLMTUI_TEST_MLX_STORE")
	if modelDir == "" || runtimeDir == "" || storeDir == "" {
		t.Skip("set LLMTUI_TEST_MLX_MODEL, LLMTUI_TEST_MLX_RUNTIME and LLMTUI_TEST_MLX_STORE to run the native MLX integration test")
	}
	build := func(t *testing.T, contextSize int, stop []string) provider.Provider {
		t.Helper()
		pc := config.ProviderConfig{
			Type: "embedded", Engine: "mlx", ModelPath: modelDir, ContextSize: contextSize,
			MLX: &config.EmbeddedMLXConfig{RuntimeDir: runtimeDir, StoreDir: storeDir},
		}
		if stop != nil {
			pc.Sampling = &config.SamplingConfig{Stop: stop}
		}
		prov, err := BuildProvider("local-mlx", pc, config.NetworkConfig{})
		if err != nil {
			t.Fatalf("BuildProvider: %v", err)
		}
		t.Cleanup(func() {
			if err := provider.CloseProvider(prov); err != nil {
				t.Errorf("CloseProvider: %v", err)
			}
		})
		return prov
	}
	user := func(s string) []provider.Message { return []provider.Message{{Role: provider.RoleUser, Content: s}} }

	prov := build(t, 8192, nil)
	if err := prov.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	caps := provider.CapabilitiesFor(prov, "")
	if caps.NativeTools != provider.CapabilitySupported || caps.StructuredOutput != provider.CapabilityUnsupported {
		t.Fatalf("capabilities = %+v", caps)
	}

	t.Run("stream with real usage", func(t *testing.T) {
		res := collectMLX(t, prov, provider.ChatRequest{Messages: user("Name the capital of the Czech Republic in one word."), MaxTokens: 32, Stream: true}, nil)
		if res.err != nil || res.deltas < 2 || !strings.Contains(res.text, "Prague") {
			t.Fatalf("deltas %d text %q err %v", res.deltas, res.text, res.err)
		}
		if u := res.done.Usage; u == nil || u.PromptTokens == 0 || u.CompletionTokens == 0 || u.Estimated || !u.CachedPromptKnown {
			t.Fatalf("usage = %+v", u)
		}
		t.Logf("text %q usage %+v", res.text, *res.done.Usage)
	})

	t.Run("multi-turn reuses cached prefix and reports MLX diagnostics", func(t *testing.T) {
		msgs := []provider.Message{
			{Role: provider.RoleSystem, Content: "You are concise and accurate."},
			{Role: provider.RoleUser, Content: "Remember the code word: Vltava. Reply with OK."},
		}
		first := collectMLX(t, prov, provider.ChatRequest{Messages: msgs, MaxTokens: 16, Stream: true}, nil)
		if first.err != nil || first.text == "" {
			t.Fatalf("first turn: %q err %v", first.text, first.err)
		}
		msgs = append(msgs,
			provider.Message{Role: provider.RoleAssistant, Content: first.text},
			provider.Message{Role: provider.RoleUser, Content: "What was the code word? Reply with one word."},
		)
		second := collectMLX(t, prov, provider.ChatRequest{Messages: msgs, MaxTokens: 16, Stream: true}, nil)
		if second.err != nil || !strings.Contains(second.text, "Vltava") {
			t.Fatalf("second turn: %q err %v", second.text, second.err)
		}
		if u := second.done.Usage; u == nil || !u.CachedPromptKnown || u.CachedPromptTokens == 0 {
			t.Fatalf("multi-turn should reuse cached prefix: %+v", u)
		}
		ep, ok := prov.(*embedded.Provider)
		if !ok {
			t.Fatalf("provider is %T, want *embedded.Provider", prov)
		}
		diag := ep.NativeDiagnostics()
		if !diag.Loaded || diag.Engine != embedded.EngineMLX || diag.MLXVersion == "" || diag.ActiveMemoryBytes <= 0 || diag.PeakMemoryBytes <= 0 {
			t.Fatalf("native diagnostics = %+v", diag)
		}
		if diag.ProtocolVersion >= 3 && (!diag.MetalActive || diag.Device != "metal") {
			t.Fatalf("protocol v3 must confirm Metal device: %+v", diag)
		}
		t.Logf("second %q usage %+v diag %+v", second.text, *second.done.Usage, diag)

		if diag.ProtocolVersion >= 3 {
			// F-07: isolated request B must not leak state or displace Conversation A's prefix cache.
			iso := collectMLX(t, prov, provider.ChatRequest{
				Messages: []provider.Message{
					{Role: provider.RoleSystem, Content: "You are a strict JSON verifier."},
					{Role: provider.RoleUser, Content: `Return {"ok":true} and nothing else.`},
				},
				Isolated:  true,
				MaxTokens: 24,
				Stream:    true,
			}, nil)
			if iso.err != nil || iso.text == "" {
				t.Fatalf("isolated request: %q err %v", iso.text, iso.err)
			}
			if iso.done.Usage == nil || iso.done.Usage.CachedPromptTokens != 0 {
				t.Fatalf("isolated request should not reuse cached prefix: %+v", iso.done.Usage)
			}

			msgs = append(msgs,
				provider.Message{Role: provider.RoleAssistant, Content: second.text},
				provider.Message{Role: provider.RoleUser, Content: "Repeat the code word once more."},
			)
			third := collectMLX(t, prov, provider.ChatRequest{Messages: msgs, MaxTokens: 16, Stream: true}, nil)
			if third.err != nil || !strings.Contains(third.text, "Vltava") {
				t.Fatalf("third turn after isolated: %q err %v", third.text, third.err)
			}
			if u := third.done.Usage; u == nil || !u.CachedPromptKnown || u.CachedPromptTokens < 30 {
				t.Fatalf("conversation prefix should survive isolated request: %+v", u)
			}
			t.Logf("isolated %q (cached=%d) -> third %q usage %+v", iso.text, iso.done.Usage.CachedPromptTokens, third.text, *third.done.Usage)
		}
	})

	t.Run("cancel then generate again", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := time.Now()
		res := collectMLX(t, prov, provider.ChatRequest{Messages: user("Write a long story about a castle."), MaxTokens: 400, Stream: true}, func(deltas int) bool {
			if deltas == 5 {
				cancel()
			}
			return true
		}, ctx)
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", res.err)
		}
		t.Logf("cancelled after %d deltas in %s", res.deltas, time.Since(started))
		again := collectMLX(t, prov, provider.ChatRequest{Messages: user("Say OK."), MaxTokens: 8, Stream: true}, nil)
		if again.err != nil || again.text == "" {
			t.Fatalf("after cancel: %q %v", again.text, again.err)
		}
	})

	t.Run("native tool round trip", func(t *testing.T) {
		tools := []provider.ToolSpec{{Name: "get_weather", Description: "Get the current weather for a city.",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`)}}
		msgs := user("What is the weather in Prague? Use the tool.")
		first := collectMLX(t, prov, provider.ChatRequest{Messages: msgs, Tools: tools, MaxTokens: 128, Stream: true}, nil)
		if first.err != nil || len(first.done.ToolCalls) != 1 || first.done.ToolCalls[0].Name != "get_weather" {
			t.Fatalf("first turn: calls %+v err %v text %q", first.done.ToolCalls, first.err, first.text)
		}
		call := first.done.ToolCalls[0]
		if !strings.Contains(call.Arguments, "Prague") {
			t.Fatalf("call = %+v", call)
		}
		t.Logf("native call %+v (worker-supplied ID %q)", call, call.ID)
		if call.ID == "" {
			call.ID = "call_1" // what tools.EnsureToolCallIDs does in the TUI
		}
		msgs = append(msgs,
			provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{call}},
			provider.Message{Role: provider.RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: `{"temperature_c": 3, "sky": "overcast"}`})
		second := collectMLX(t, prov, provider.ChatRequest{Messages: msgs, Tools: tools, MaxTokens: 96, Stream: true}, nil)
		if second.err != nil || len(second.done.ToolCalls) != 0 || !strings.Contains(second.text, "3") {
			t.Fatalf("second turn: %q calls %+v err %v", second.text, second.done.ToolCalls, second.err)
		}
		if u := second.done.Usage; u == nil || !u.CachedPromptKnown || u.CachedPromptTokens == 0 {
			t.Fatalf("follow-up should reuse the cached prefix: %+v", u)
		}
		t.Logf("follow-up %q usage %+v", second.text, *second.done.Usage)
	})

	t.Run("plain answer is not a tool call", func(t *testing.T) {
		tools := []provider.ToolSpec{{Name: "get_weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}}
		res := collectMLX(t, prov, provider.ChatRequest{Messages: user("What is 2+2? Answer with the number only."), Tools: tools, MaxTokens: 16, Stream: true}, nil)
		if res.err != nil || len(res.done.ToolCalls) != 0 || !strings.Contains(res.text, "4") {
			t.Fatalf("%q calls %+v err %v", res.text, res.done.ToolCalls, res.err)
		}
	})

	t.Run("max tokens truncates", func(t *testing.T) {
		res := collectMLX(t, prov, provider.ChatRequest{Messages: user("Count from 1 to 100."), MaxTokens: 10, Stream: true}, nil)
		if res.err != nil || !res.done.Truncated || res.done.Usage.CompletionTokens != 10 {
			t.Fatalf("truncated %v usage %+v err %v", res.done.Truncated, res.done.Usage, res.err)
		}
	})

	t.Run("stop string reports estimated usage", func(t *testing.T) {
		stopProv := build(t, 8192, []string{"5"})
		res := collectMLX(t, stopProv, provider.ChatRequest{Messages: user("Count from 1 to 10, separated by spaces."), MaxTokens: 64, Stream: true}, nil)
		if res.err != nil || strings.Contains(res.text, "5") || res.done.Usage == nil || !res.done.Usage.Estimated {
			t.Fatalf("%q usage %+v err %v", res.text, res.done.Usage, res.err)
		}
	})

	t.Run("prompt over the context limit is refused", func(t *testing.T) {
		small := build(t, 64, nil)
		res := collectMLX(t, small, provider.ChatRequest{Messages: user(strings.Repeat("castle ", 200)), MaxTokens: 8, Stream: true}, nil)
		if res.err == nil || !strings.Contains(res.err.Error(), "context") {
			t.Fatalf("err = %v", res.err)
		}
	})
}

type mlxRun struct {
	text   string
	deltas int
	done   provider.ChatEvent
	err    error
}

func collectMLX(t *testing.T, prov provider.Provider, req provider.ChatRequest, onDelta func(int) bool, ctxs ...context.Context) mlxRun {
	t.Helper()
	ctx := context.Background()
	if len(ctxs) > 0 {
		ctx = ctxs[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	events, err := prov.Chat(ctx, req)
	if err != nil {
		return mlxRun{err: err}
	}
	var run mlxRun
	var b strings.Builder
	for ev := range events {
		switch ev.Type {
		case provider.EventDelta:
			b.WriteString(ev.Delta)
			run.deltas++
			if onDelta != nil {
				onDelta(run.deltas)
			}
		case provider.EventDone:
			run.done = ev
		case provider.EventError:
			run.err = ev.Err
		}
	}
	run.text = b.String()
	return run
}
