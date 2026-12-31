package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/terminaltext"
)

type streamChunk struct {
	// Error is how a server reports a failure once the response has started
	// and the status code can no longer change.
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// Reasoning models (served by LM Studio, vLLM, …) stream their
			// thinking separately from the visible answer.
			Reasoning        string           `json:"reasoning"`
			ReasoningContent string           `json:"reasoning_content"`
			ToolCalls        []streamToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usagePayload `json:"usage"`
}

// maxInBandErrorBytes bounds the server text quoted in an error.
const maxInBandErrorBytes = 1024

// inBandError turns the "error" member of a response body into an error, or
// nil when there is none. Servers send an object with a message, a plain
// string, or something of their own; the last is quoted as it came.
func inBandError(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var detail struct {
		Message string `json:"message"`
	}
	text := ""
	if json.Unmarshal(raw, &text) != nil && json.Unmarshal(raw, &detail) == nil {
		text = detail.Message
	}
	if text = strings.TrimSpace(text); text == "" {
		text = string(raw)
	}
	text, _ = terminaltext.TruncateBytes(text, maxInBandErrorBytes)
	return fmt.Errorf("server reported an error: %s", text)
}

// streamToolCall is one fragment of a streamed tool call: the id and name
// arrive on the first fragment for an index, the JSON arguments in pieces.
type streamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// toolCallAccumulator reassembles streamed tool-call fragments. The
// OpenAI streaming contract keys fragments by "index", with the call's id
// and name on its first fragment and argument text in later ones — the
// shape LM Studio emits (testdata/lmstudio_gemma4_parallel_tool_calls.sse).
// Some OpenAI-compatible servers instead reuse one index (or omit it, which
// decodes as 0) for every call in a parallel batch. Keying by index alone
// then concatenated two calls' arguments into one invalid call (audit
// P3-7). So each wire index maps to its current call, and a fragment that
// names a *different* non-empty id, or a different non-empty function name,
// than that call already has starts a new call instead. A server that
// repeats the same id or name on every fragment never splits.
type toolCallAccumulator struct {
	order         []int
	calls         map[int]*provider.ToolCall
	current       map[int]int // wire index → key in calls
	argumentBytes int
}

func (a *toolCallAccumulator) add(fragments []streamToolCall) error {
	if a.calls == nil {
		a.calls = make(map[int]*provider.ToolCall)
		a.current = make(map[int]int)
	}
	for _, f := range fragments {
		key, ok := a.current[f.Index]
		if ok && startsNewToolCall(a.calls[key], f) {
			ok = false
		}
		if !ok {
			if len(a.calls) >= provider.MaxToolCalls {
				return fmt.Errorf("provider returned too many tool calls (maximum %d)", provider.MaxToolCalls)
			}
			key = len(a.order)
			a.calls[key] = &provider.ToolCall{}
			a.current[f.Index] = key
			a.order = append(a.order, key)
		}
		tc := a.calls[key]
		if f.ID != "" {
			tc.ID = f.ID
		}
		if f.Function.Name != "" {
			tc.Name = f.Function.Name
		}
		a.argumentBytes += len(f.Function.Arguments)
		if a.argumentBytes > provider.MaxToolCallArgumentBytes {
			return fmt.Errorf("provider tool-call arguments exceed the %d byte limit", provider.MaxToolCallArgumentBytes)
		}
		tc.Arguments += f.Function.Arguments
	}
	return nil
}

// startsNewToolCall reports whether fragment f begins a different call than
// tc, the call currently open at f's wire index: it carries an id or a
// function name that conflicts with one tc already has.
func startsNewToolCall(tc *provider.ToolCall, f streamToolCall) bool {
	return (f.ID != "" && tc.ID != "" && f.ID != tc.ID) ||
		(f.Function.Name != "" && tc.Name != "" && f.Function.Name != tc.Name)
}

func (a *toolCallAccumulator) result() ([]provider.ToolCall, error) {
	if len(a.order) == 0 {
		return nil, nil
	}
	out := make([]provider.ToolCall, 0, len(a.order))
	for _, idx := range a.order {
		out = append(out, *a.calls[idx])
	}
	if err := provider.ValidateToolCalls(out); err != nil {
		return nil, err
	}
	return out, nil
}

// streamResponse parses a server-sent-events stream of chat completion chunks.
// Each event is a line of the form "data: {json}" terminated by "data: [DONE]".
func (p *Provider) streamResponse(ctx context.Context, body io.ReadCloser, req provider.ChatRequest, events chan<- provider.ChatEvent) {
	defer close(events)
	defer body.Close()

	var (
		usage           *provider.Usage
		completion      strings.Builder
		reasoning       strings.Builder
		toolCalls       toolCallAccumulator
		streamBytes     int
		finishLen       bool
		sawDone         bool
		sawFinishReason bool
		protocol        = provider.ResolveModelProtocol(req.Model, "")
		guard           provider.HarmonyContentGuard
	)

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for scanner.Scan() {
		streamBytes += len(scanner.Bytes())
		if streamBytes > provider.MaxResponseBytes {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrResponseTooLarge})
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue // SSE keep-alive or comment
		}
		data, found := strings.CutPrefix(line, "data:")
		if !found {
			// Older llama.cpp servers put the error in a field of its own.
			if detail, isError := strings.CutPrefix(line, "error:"); isError {
				if err := inBandError([]byte(detail)); err != nil {
					provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
					return
				}
			}
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("decode stream chunk: %w", err)})
			return
		}
		// An error ends the stream here. What came before it is an unfinished
		// reply, whatever the server sends next.
		if err := inBandError(chunk.Error); err != nil {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
			return
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.toUsage()
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil {
				sawFinishReason = true
				if *choice.FinishReason == "length" {
					finishLen = true
				}
			}
			// Tool-call fragments carry no visible text; reassemble them and
			// report them with the Done event.
			if err := toolCalls.add(choice.Delta.ToolCalls); err != nil {
				provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
				return
			}
			reasoningDelta := choice.Delta.Reasoning
			if reasoningDelta == "" {
				reasoningDelta = choice.Delta.ReasoningContent
			}
			if reasoningDelta != "" {
				reasoning.WriteString(reasoningDelta)
				// Emit reasoning as activity so consumers know the model is
				// working during a long thinking phase (and don't time out).
				event := provider.ChatEvent{Type: provider.EventReasoning, Delta: reasoningDelta}
				if protocol.HarmonyRequired {
					event.Delta = ""
					event.ReasoningBytes = len(reasoningDelta)
				}
				if !provider.Emit(ctx, events, event) {
					provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
					return
				}
			}
			if choice.Delta.Content == "" {
				continue
			}
			visible := choice.Delta.Content
			if protocol.HarmonyRequired {
				var err error
				visible, err = guard.Feed(visible)
				if err != nil {
					provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
					return
				}
			}
			completion.WriteString(visible)
			if visible != "" && !provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventDelta, Delta: visible}) {
				provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
				return
			}
		}
	}

	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("read stream: %w", err)})
		return
	}

	// A clean scanner EOF (no read error) is not, by itself, proof the model
	// finished: an interrupted connection looks identical on the wire. Only
	// an explicit "[DONE]" sentinel or a chunk carrying finish_reason counts
	// as a terminal signal; anything else must fail rather than be reported
	// as an ordinary yield.
	if !sawDone && !sawFinishReason {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrStreamInterrupted})
		return
	}

	calls, err := toolCalls.result()
	if err != nil {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
		return
	}

	if protocol.HarmonyRequired {
		tail, err := guard.Finish()
		if err != nil || looksLikeUnparsedToolCall(completion.String()+tail) {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrHarmonyProtocol})
			return
		}
		completion.WriteString(tail)
		if tail != "" && !provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventDelta, Delta: tail}) {
			provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
			return
		}
	}

	if usage == nil {
		usage = estimateUsage(req, completion.String())
	}
	malformed := !protocol.HarmonyRequired && len(calls) == 0 && looksLikeUnparsedToolCall(completion.String())
	turn := &provider.AssistantTurn{
		FinalContent: completion.String(), Reasoning: reasoning.String(), ToolCalls: calls,
		Completed: len(calls) == 0 && !finishLen,
	}
	if len(calls) > 0 && reasoning.Len() > 0 {
		turn.Continuation = &provider.ProviderContinuation{Reasoning: reasoning.String()}
	}
	provider.Emit(ctx, events, provider.ChatEvent{
		Type: provider.EventDone, Usage: usage, ToolCalls: calls, Truncated: finishLen, Turn: turn, MalformedToolCall: malformed,
		ToolCallDiagnostics: provider.ObserveToolCallResponse(req.Model, true, completion.String(), calls, finishLen, malformed),
	})
}
