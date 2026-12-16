package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/testutil"
)

func collect(t *testing.T, events <-chan provider.ChatEvent) (string, *provider.Usage, error) {
	t.Helper()
	var (
		text  strings.Builder
		usage *provider.Usage
	)
	for ev := range events {
		switch ev.Type {
		case provider.EventDelta:
			text.WriteString(ev.Delta)
		case provider.EventDone:
			usage = ev.Usage
		case provider.EventError:
			return text.String(), usage, ev.Err
		}
	}
	return text.String(), usage, nil
}

func TestChatStreaming(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s, want /v1/chat/completions", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", auth)
		}
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !req.Stream {
			t.Error("expected stream=true in request")
		}
		if req.Model != "test-model" {
			t.Errorf("model = %q, want test-model", req.Model)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		fmt.Fprint(w, ": keep-alive comment\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" world\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL+"/v1", "test-key")
	events, err := p.Chat(context.Background(), provider.ChatRequest{
		Model:    "test-model",
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	text, usage, err := collect(t, events)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if text != "Hello world" {
		t.Errorf("text = %q, want %q", text, "Hello world")
	}
	if usage == nil {
		t.Fatal("usage missing")
	}
	if usage.TotalTokens != 7 || usage.Estimated {
		t.Errorf("usage = %+v, want total 7 not estimated", usage)
	}
}

func TestChatSendsJSONSchemaResponseFormat(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`)
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" || req.ResponseFormat.JSONSchema == nil {
			t.Fatalf("response_format = %+v", req.ResponseFormat)
		}
		got := req.ResponseFormat.JSONSchema
		if got.Name != "answer" || !got.Strict || string(got.Schema) != string(schema) {
			t.Errorf("json_schema = %+v", got)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": `{"answer":"ok"}`}}}})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{
		Model: "m", ResponseConstraint: &provider.ResponseConstraint{Name: "answer", JSONSchema: schema, Strict: true},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if _, _, err := collect(t, events); err != nil {
		t.Fatal(err)
	}
}

func TestChatStreamingEstimatesUsageWhenAbsent(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"response text here\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{
		Model:    "m",
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "hello there"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, usage, err := collect(t, events)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if usage == nil || !usage.Estimated {
		t.Fatalf("usage = %+v, want estimated usage", usage)
	}
	if usage.TotalTokens == 0 {
		t.Error("estimated total tokens should be > 0")
	}
}

func TestChatNonStreaming(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "full reply"}}},
			"usage":   map[string]int{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	text, usage, err := collect(t, events)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if text != "full reply" {
		t.Errorf("text = %q, want full reply", text)
	}
	if usage == nil || usage.TotalTokens != 7 {
		t.Errorf("usage = %+v, want total 7", usage)
	}
}

// collectDoneEvent drains the channel and returns the last EventDone seen,
// so tests can inspect fields (like Truncated) that the plain collect
// helper above doesn't expose.
func collectDoneEvent(t *testing.T, events <-chan provider.ChatEvent) provider.ChatEvent {
	t.Helper()
	var done provider.ChatEvent
	for ev := range events {
		if ev.Type == provider.EventDone {
			done = ev
		}
	}
	return done
}

func TestChatStreamingSurfacesTruncation(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if !done.Truncated {
		t.Fatal("Truncated = false, want true for finish_reason=length")
	}
}

func TestChatStreamingFinishReasonStopIsNotTruncated(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if done.Truncated {
		t.Fatal("Truncated = true, want false for finish_reason=stop")
	}
}

func TestChatNonStreamingSurfacesTruncation(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": "cut off mid-"},
				"finish_reason": "length",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if !done.Truncated {
		t.Fatal("Truncated = false, want true for finish_reason=length")
	}
}

func TestChatNonStreamingFinishReasonStopIsNotTruncated(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": "complete reply"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if done.Truncated {
		t.Fatal("Truncated = true, want false for finish_reason=stop")
	}
}

func TestChatHTTPError(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	_, err := p.Chat(context.Background(), provider.ChatRequest{Model: "missing"})
	if err == nil {
		t.Fatal("expected error for 404 response")
	}
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("error %q should mention status 404", err)
	}
}

func TestChatMalformedStreamChunk(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {not json}\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, _, err = collect(t, events)
	if err == nil {
		t.Fatal("expected error for malformed chunk")
	}
}

// TestChatStreamingInterruptedTransportIsNotClean guards against treating a
// clean scanner EOF as a legitimate model yield. The handler writes partial
// content and returns without an explicit "[DONE]" sentinel or any
// finish_reason — indistinguishable, on the wire, from a connection dropped
// mid-turn. This must surface as an error, never as a normal EventDone that
// callers could mistake for task completion.
func TestChatStreamingInterruptedTransportIsNotClean(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"}}]}\n\n")
		// No "[DONE]" and no finish_reason: the handler just returns.
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, _, err = collect(t, events)
	if !errors.Is(err, provider.ErrStreamInterrupted) {
		t.Fatalf("stream error = %v, want ErrStreamInterrupted for EOF without a terminal signal", err)
	}
}

// TestChatStreamingFinishReasonWithoutDoneSentinelIsClean documents that a
// finish_reason alone (without a trailing "[DONE]") is still an accepted
// terminal signal: not every OpenAI-compatible server emits both.
func TestChatStreamingFinishReasonWithoutDoneSentinelIsClean(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	text, _, err := collect(t, events)
	if err != nil {
		t.Fatalf("stream error = %v, want a clean finish via finish_reason alone", err)
	}
	if text != "done" {
		t.Errorf("text = %q, want %q", text, "done")
	}
}

func TestChatStreamingRejectsOversizedResponse(t *testing.T) {
	chunk := strings.Repeat("x", 600*1024)
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 8; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", chunk)
		}
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, _, err = collect(t, events)
	if !errors.Is(err, provider.ErrResponseTooLarge) {
		t.Fatalf("stream error = %v, want ErrResponseTooLarge", err)
	}
}

func TestChatNonStreamingRejectsOversizedResponse(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, strings.Repeat("x", provider.MaxResponseBytes))
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	_, _, err = collect(t, events)
	if !errors.Is(err, provider.ErrResponseTooLarge) {
		t.Fatalf("response error = %v, want ErrResponseTooLarge", err)
	}
}

func TestListModels(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"id": "model-a"}, {"id": "model-b"}},
			})
		case "/api/v0/models":
			// Generic OpenAI-compatible servers (vLLM, llama.cpp, ...) don't
			// implement LM Studio's native models endpoint.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := New("test", srv.URL+"/v1", "")
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 || models[0].ID != "model-a" {
		t.Errorf("models = %+v, want model-a and model-b", models)
	}
	if models[0].Vision != nil || models[1].Vision != nil {
		t.Errorf("Vision = %+v, want nil (no LM Studio endpoint) so callers fall back to the heuristic", models)
	}
}

func TestListModelsUsesLMStudioVisionCapability(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"id": "qwen/qwen3.6-27b"}, {"id": "openai/gpt-oss-20b"}},
			})
		case "/api/v0/models":
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "qwen/qwen3.6-27b", "type": "vlm"},
					{"id": "openai/gpt-oss-20b", "type": "llm"},
				},
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := New("test", srv.URL+"/v1", "")
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	byID := map[string]*bool{}
	for _, m := range models {
		byID[m.ID] = m.Vision
	}
	if v := byID["qwen/qwen3.6-27b"]; v == nil || !*v {
		t.Errorf("qwen/qwen3.6-27b Vision = %v, want true (heuristic alone would miss this model)", v)
	}
	if v := byID["openai/gpt-oss-20b"]; v == nil || *v {
		t.Errorf("openai/gpt-oss-20b Vision = %v, want false", v)
	}
}

func TestHealthCheckUnreachable(t *testing.T) {
	p := New("test", "http://127.0.0.1:1", "")
	if err := p.HealthCheck(context.Background()); err == nil {
		t.Error("expected health check failure for unreachable server")
	}
}

// captureChatBody sends req through a Chat call to a stub server and returns
// the raw JSON request body, so tests can assert on exact wire shape
// (presence or absence of a field) rather than a decoded struct's zero value.
func captureChatBody(t *testing.T, req provider.ChatRequest) string {
	t.Helper()
	var body string
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	p := New("test", srv.URL+"/v1", "")
	events, err := p.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	for range events {
	}
	return body
}

// TestChatNonStreamingFlagsLeakedHarmonyToolCall guards against LM Studio's
// Harmony parser failing to convert a gpt-oss tool-call attempt into
// structured tool_calls and instead leaking the raw, still-tokenized
// attempt into content (observed verbatim from LM Studio serving
// openai/gpt-oss-20b). That text must not be surfaced as a normal answer.
func TestChatNonStreamingFlagsLeakedHarmonyToolCall(t *testing.T) {
	const leaked = `to=functions.read_file?<|constrain|>json<|message|>{"path":"llmtui-agent","content?"}`
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": leaked, "tool_calls": []any{}},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var sawDelta bool
	var done provider.ChatEvent
	for ev := range events {
		if ev.Type == provider.EventDelta {
			sawDelta = true
		}
		if ev.Type == provider.EventDone {
			done = ev
		}
	}
	if sawDelta {
		t.Error("leaked tool-call text must never be emitted as a delta")
	}
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a leaked Harmony tool-call attempt")
	}
	if len(done.ToolCalls) != 0 {
		t.Errorf("ToolCalls = %+v, want none: nothing was actually parsed", done.ToolCalls)
	}
}

// TestChatNonStreamingFlagsLeakedToolCallWithoutHarmonyTokens guards a
// degraded leak shape observed verbatim from LM Studio serving
// openai/gpt-oss-20b: the backend's Harmony parser can strip every control
// token and still fail to produce structured tool_calls, leaving only the
// "to=functions." recipient prefix and garbled remnants (e.g.
// "to=functions.grep...commentary?"). Requiring a control token alongside
// the prefix missed this shape entirely, letting the leaked text stand in as
// a real, verified answer and short-circuit the agent loop's verifier.
func TestChatNonStreamingFlagsLeakedToolCallWithoutHarmonyTokens(t *testing.T) {
	const leaked = "to=functions.grep...commentary?"
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": leaked, "tool_calls": []any{}},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var sawDelta bool
	var done provider.ChatEvent
	for ev := range events {
		if ev.Type == provider.EventDelta {
			sawDelta = true
		}
		if ev.Type == provider.EventDone {
			done = ev
		}
	}
	if sawDelta {
		t.Error("leaked tool-call text must never be emitted as a delta")
	}
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a token-stripped leaked tool-call attempt")
	}
}

// TestChatNonStreamingFlagsSpaceSeparatedHarmonyRecipient guards the
// degraded recipient form observed from LM Studio serving gpt-oss. The
// backend replaced Harmony's function-name separator with whitespace and
// returned the attempted call as ordinary assistant content.
func TestChatNonStreamingFlagsSpaceSeparatedHarmonyRecipient(t *testing.T) {
	const leaked = "to=functions grep..."
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": leaked, "tool_calls": []any{}},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var sawDelta bool
	var done provider.ChatEvent
	for ev := range events {
		if ev.Type == provider.EventDelta {
			sawDelta = true
		}
		if ev.Type == provider.EventDone {
			done = ev
		}
	}
	if sawDelta {
		t.Error("space-separated leaked tool-call text must never be emitted as a delta")
	}
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a space-separated Harmony recipient")
	}
}

func TestChatNonStreamingFlagsStrippedHarmonyRecipient(t *testing.T) {
	const leaked = "  to=...?\n"
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"content": leaked, "tool_calls": []any{}},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var sawDelta bool
	var done provider.ChatEvent
	for ev := range events {
		if ev.Type == provider.EventDelta {
			sawDelta = true
		}
		if ev.Type == provider.EventDone {
			done = ev
		}
	}
	if sawDelta {
		t.Error("stripped leaked tool-call text must never be emitted as a delta")
	}
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a stripped Harmony recipient")
	}
}

func TestChatNonStreamingOrdinaryReplyIsNotFlaggedMalformed(t *testing.T) {
	for _, reply := range []string{
		"a normal, complete reply",
		"The placeholder is written as to=...? in this example.",
	} {
		t.Run(reply, func(t *testing.T) {
			srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": reply}}},
				})
			}))
			defer srv.Close()

			p := New("test", srv.URL, "")
			events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: false})
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			text, _, err := collect(t, events)
			if err != nil {
				t.Fatalf("stream error: %v", err)
			}
			if text != reply {
				t.Errorf("text = %q, want the ordinary reply preserved", text)
			}
			done := collectDoneEvent(t, events)
			if done.MalformedToolCall {
				t.Error("MalformedToolCall = true, want false for an ordinary reply")
			}
		})
	}
}

// TestChatStreamingFlagsLeakedHarmonyToolCall guards the streaming path's
// equivalent detection. Unlike the non-streaming path it cannot suppress the
// already-streamed deltas (the leak is only recognizable once the full text
// has arrived), but it must still flag EventDone so the caller can drop the
// turn from conversation history instead of keeping it as a real answer.
func TestChatStreamingFlagsLeakedHarmonyToolCall(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"to=functions.read_file?\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<|constrain|>json<|message|>{\\\"path\\\":\\\"x\\\"}\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a leaked Harmony tool-call attempt")
	}
}

func TestChatStreamingFlagsSpaceSeparatedHarmonyRecipient(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"to=functions grep...\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a space-separated Harmony recipient")
	}
}

func TestChatStreamingFlagsStrippedHarmonyRecipient(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"to=...?\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	done := collectDoneEvent(t, events)
	if !done.MalformedToolCall {
		t.Error("MalformedToolCall = false, want true for a stripped Harmony recipient")
	}
}

func TestChatSendsQwen38ReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		name, model, reasoning string
		want                   []string // substrings of the raw body
		absent                 []string
	}{
		{name: "high is xhigh", model: "qwen/qwen3.8-27b", reasoning: "high",
			want: []string{`"reasoning_effort":"xhigh"`, `"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"xhigh"}`}},
		{name: "low", model: "Qwen3_8-27B-4bit", reasoning: "low",
			want: []string{`"reasoning_effort":"low"`, `"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"low"}`}},
		{name: "medium", model: "qwen3.8:27b", reasoning: "medium",
			want: []string{`"reasoning_effort":"medium"`, `"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"medium"}`}},
		{name: "on carries no effort", model: "qwen3.8-27b", reasoning: "on",
			want: []string{`"chat_template_kwargs":{"enable_thinking":true}`}, absent: []string{"reasoning_effort"}},
		{name: "off carries no effort", model: "qwen3.8-27b", reasoning: "off",
			want: []string{`"chat_template_kwargs":{"enable_thinking":false}`}, absent: []string{"reasoning_effort"}},
		{name: "auto sends nothing", model: "qwen3.8-27b", reasoning: "",
			absent: []string{"reasoning_effort", "chat_template_kwargs"}},
		{name: "other qwen ignores effort", model: "qwen3-8b", reasoning: "high",
			absent: []string{"reasoning_effort", "chat_template_kwargs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := captureChatBody(t, provider.ChatRequest{Model: tc.model, Reasoning: tc.reasoning})
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %s: %s", want, body)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(body, absent) {
					t.Errorf("body must omit %s: %s", absent, body)
				}
			}
		})
	}
}

func TestChatSendsQwen4ReasoningEffort(t *testing.T) {
	// Qwen4's template accepts only low, high, xhigh and off; llama-server
	// and vLLM pass chat_template_kwargs to it unchanged.
	for _, tc := range []struct {
		name, model, reasoning, effort string
	}{
		{"low", "qwen/qwen4-35b-a3b", "low", "low"},
		{"medium is high", "Qwen/Qwen4-35B-A3B", "medium", "high"},
		{"high is xhigh", "qwen4:35b", "high", "xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := captureChatBody(t, provider.ChatRequest{Model: tc.model, Reasoning: tc.reasoning})
			for _, want := range []string{
				`"reasoning_effort":"` + tc.effort + `"`,
				`"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"` + tc.effort + `"}`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %s: %s", want, body)
				}
			}
		})
	}
}

func TestOpenAIHostedOmitsTemplateKwargs(t *testing.T) {
	for _, tc := range []struct {
		baseURL string
		want    bool
	}{
		{"https://api.openai.com/v1", true},
		{"https://API.OpenAI.com/v1/", true},
		{"http://localhost:1234/v1", false},
		{"http://192.168.1.2:8000/v1", false},
		{"https://notopenai.com/v1", false},
		{"https://api.openai.com.example.net/v1", false},
	} {
		if got := New("test", tc.baseURL, "").openAIHosted(); got != tc.want {
			t.Errorf("openAIHosted(%q) = %v, want %v", tc.baseURL, got, tc.want)
		}
	}
}

func TestChatSendsEnableThinkingWhenReasoningSet(t *testing.T) {
	for _, tc := range []struct {
		reasoning string
		want      string // substring of the raw body, or "" for absent
	}{
		{"", ""},
		{"on", `"chat_template_kwargs":{"enable_thinking":true}`},
		{"off", `"chat_template_kwargs":{"enable_thinking":false}`},
	} {
		body := captureChatBody(t, provider.ChatRequest{Model: "m", Reasoning: tc.reasoning})
		if tc.want == "" {
			if strings.Contains(body, "chat_template_kwargs") {
				t.Fatalf("reasoning=%q: body must omit chat_template_kwargs: %s", tc.reasoning, body)
			}
			continue
		}
		if !strings.Contains(body, tc.want) {
			t.Fatalf("reasoning=%q: body missing %s: %s", tc.reasoning, tc.want, body)
		}
	}
}
