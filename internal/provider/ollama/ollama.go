// Package ollama implements a provider for the native Ollama API.
package ollama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
)

// Provider speaks the native Ollama HTTP API (/api/chat, /api/tags, /api/show).
type Provider struct {
	name    string
	baseURL string
	client  *http.Client

	capMu     sync.RWMutex
	probedCap map[string]provider.ContextCapacity
}

// Option customizes a Provider.
type Option func(*Provider)

// WithHTTPClient overrides the HTTP client (used in tests).
func WithHTTPClient(c *http.Client) Option {
	return func(p *Provider) { p.client = c }
}

// WithName sets the configured provider name, so two ollama-typed providers
// (e.g. "ollama" and "ollama-remote") stay distinguishable in the status bar
// and cache attribution.
func WithName(name string) Option {
	return func(p *Provider) {
		if name != "" {
			p.name = name
		}
	}
}

// New creates an Ollama provider. baseURL defaults to http://localhost:11434.
func New(baseURL string, opts ...Option) *Provider {
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	p := &Provider{
		name:    "ollama",
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{}, // no global timeout: streams are long-lived
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *Provider) Name() string { return p.name }

// HealthCheck pings the Ollama root endpoint.
func (p *Provider) HealthCheck(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/", nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s unreachable: %w", p.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("%s returned status %d", p.name, resp.StatusCode)
	}
	return nil
}

type tagsResponse struct {
	Models []struct {
		Name    string `json:"name"`
		Details struct {
			ParameterSize string `json:"parameter_size"`
		} `json:"details"`
		// Capabilities is Ollama's own model-capability list (e.g.
		// "completion", "vision", "tools", "embedding"). It's authoritative:
		// prefer it over the model-ID heuristic in provider.SupportsVision.
		Capabilities []string `json:"capabilities"`
	} `json:"models"`
}

func (p *Provider) ListModels(ctx context.Context) ([]provider.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, provider.DefaultTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list models: status %d", resp.StatusCode)
	}
	var out tagsResponse
	if err := provider.DecodeJSONLimited(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	models := make([]provider.ModelInfo, 0, len(out.Models))
	for _, m := range out.Models {
		info := provider.ModelInfo{
			ID:          m.Name,
			Name:        m.Name,
			Description: m.Details.ParameterSize,
		}
		// Older Ollama servers omit "capabilities" entirely; leave Vision nil
		// (unknown) so callers fall back to the model-ID heuristic instead of
		// concluding "no vision" from an empty list.
		if m.Capabilities != nil {
			v := slices.Contains(m.Capabilities, "vision")
			info.Vision = &v
		}
		models = append(models, info)
	}
	return models, nil
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []wireMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	Options  chatOptions   `json:"options"`
	Tools    []wireTool    `json:"tools,omitempty"`
	// Think is either a boolean for generic reasoning models or a string
	// effort level for GPT-OSS and Qwen 3.8. nil omits it.
	Think any `json:"think,omitempty"`
	// Format accepts either "json" or a JSON Schema object. LLMTUI uses the
	// schema form so callers get field-level constraints where supported.
	Format json.RawMessage `json:"format,omitempty"`
}

// wireTool declares one callable function (same shape as the OpenAI format).
type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
}

// wireToolCall is one tool invocation. Ollama transports the arguments as a
// JSON object, not a string, so RawMessage bridges both directions.
type wireToolCall struct {
	ID       string `json:"id,omitempty"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// wireMessage is the native Ollama message format; images are base64 strings.
type wireMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	Images    []string       `json:"images,omitempty"`
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
	Thinking  string         `json:"thinking,omitempty"`
}

func toWireTools(specs []provider.ToolSpec) []wireTool {
	if len(specs) == 0 {
		return nil
	}
	out := make([]wireTool, 0, len(specs))
	for _, s := range specs {
		out = append(out, wireTool{Type: "function", Function: wireFunction{
			Name:        s.Name,
			Description: s.Description,
			Parameters:  provider.NormalizeToolParameters(s.Parameters),
			Strict:      s.Strict,
		}})
	}
	return out
}

func toWireToolCalls(calls []provider.ToolCall) []wireToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]wireToolCall, 0, len(calls))
	for _, c := range calls {
		var wc wireToolCall
		wc.ID = c.ID
		wc.Function.Name = c.Name
		if json.Valid([]byte(c.Arguments)) {
			wc.Function.Arguments = json.RawMessage(c.Arguments)
		} else {
			wc.Function.Arguments = json.RawMessage("{}")
		}
		out = append(out, wc)
	}
	return out
}

func fromWireToolCalls(calls []wireToolCall) []provider.ToolCall {
	out := make([]provider.ToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, provider.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: string(c.Function.Arguments)})
	}
	return out
}

func toWireMessages(msgs []provider.Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireMessage{
			Role:      string(m.Role),
			Content:   m.Content,
			ToolCalls: toWireToolCalls(m.ToolCalls),
			ToolName:  m.ToolName,
		}
		if m.Continuation != nil && len(m.ToolCalls) > 0 {
			wm.Thinking = m.Continuation.Reasoning
		}
		for _, img := range m.Images {
			wm.Images = append(wm.Images, base64.StdEncoding.EncodeToString(img.Data))
		}
		out = append(out, wm)
	}
	return out
}

type chatOptions struct {
	// Temperature and top_p are sent unconditionally: 0 is a meaningful value
	// (deterministic sampling), so omitempty would silently fall back to the
	// model default. num_predict keeps omitempty — 0 there means "unset".
	Temperature float64 `json:"temperature"`
	TopP        float64 `json:"top_p"`
	NumPredict  int     `json:"num_predict,omitempty"`
}

// chatChunk is one NDJSON line from /api/chat.
type chatChunk struct {
	Message struct {
		Content string `json:"content"`
		// Thinking is streamed separately by reasoning models.
		Thinking  string         `json:"thinking"`
		ToolCalls []wireToolCall `json:"tool_calls"`
	} `json:"message"`
	Done bool `json:"done"`
	// DoneReason is Ollama's finish-reason equivalent: "stop" for a natural
	// completion, "length" when max_tokens (num_predict) cut it off.
	DoneReason      string `json:"done_reason"`
	Error           string `json:"error"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	EvalCount       int    `json:"eval_count"`
}

// Chat sends a chat request. Ollama streams newline-delimited JSON objects.
func (p *Provider) Chat(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	if err := provider.ValidateResponseConstraint(req); err != nil {
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}
	if req.ResponseConstraint != nil && len(req.ResponseConstraint.JSONSchema) == 0 {
		return nil, fmt.Errorf("%s: response constraint requires a JSON Schema", p.name)
	}
	body := chatRequest{
		Model:    req.Model,
		Messages: toWireMessages(req.Messages),
		Stream:   req.Stream,
		Tools:    toWireTools(req.Tools),
		Options: chatOptions{
			Temperature: req.Temperature,
			TopP:        req.TopP,
			NumPredict:  req.MaxTokens,
		},
	}
	protocol := provider.ResolveModelProtocol(req.Model, "")
	if protocol.HarmonyRequired {
		effort, ok := provider.ReasoningEffort(protocol, req.Reasoning)
		if !ok {
			return nil, fmt.Errorf("%s: GPT-OSS reasoning must be low, medium, or high; disabling reasoning is unsupported", p.name)
		}
		body.Think = effort
	}
	if req.ResponseConstraint != nil {
		body.Format = req.ResponseConstraint.JSONSchema
	}
	if !protocol.HarmonyRequired {
		switch req.Reasoning {
		case "on":
			body.Think = true
		case "off":
			body.Think = false
		case "low", "medium", "high":
			// Ollama's Qwen 3.8 renderer advertises false, low, medium and
			// xhigh, and resolves an unadvertised name such as "high" to its
			// medium default, so high must be sent as xhigh.
			if effort, ok := provider.ReasoningEffort(protocol, req.Reasoning); ok {
				body.Think = effort
			}
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/chat", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("chat request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("chat request: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	events := make(chan provider.ChatEvent)
	go p.streamResponse(ctx, resp.Body, req, events)
	return events, nil
}

// streamResponse parses newline-delimited JSON chunks. Non-streaming
// responses are a single JSON object, which the same loop handles.
func (p *Provider) streamResponse(ctx context.Context, body io.ReadCloser, req provider.ChatRequest, events chan<- provider.ChatEvent) {
	defer close(events)
	defer body.Close()

	var (
		usage       *provider.Usage
		completion  strings.Builder
		toolCalls   []provider.ToolCall
		reasoning   strings.Builder
		streamBytes int
		truncated   bool
		sawDone     bool
		protocol    = provider.ResolveModelProtocol(req.Model, "")
		guard       provider.HarmonyContentGuard
	)

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for scanner.Scan() {
		streamBytes += len(scanner.Bytes())
		if streamBytes > provider.MaxResponseBytes {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrResponseTooLarge})
			return
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var chunk chatChunk
		if err := json.Unmarshal(line, &chunk); err != nil {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("decode stream chunk: %w", err)})
			return
		}
		if chunk.Error != "" {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: errors.New(chunk.Error)})
			return
		}
		if chunk.Message.Thinking != "" {
			reasoning.WriteString(chunk.Message.Thinking)
			event := provider.ChatEvent{Type: provider.EventReasoning, Delta: chunk.Message.Thinking}
			if protocol.HarmonyRequired {
				event.Delta = ""
				event.ReasoningBytes = len(chunk.Message.Thinking)
			}
			if !provider.Emit(ctx, events, event) {
				provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
				return
			}
		}
		if len(chunk.Message.ToolCalls) > 0 {
			// Ollama sends each tool call complete (never fragmented), so
			// collecting across chunks is enough; they ride the Done event.
			toolCalls = append(toolCalls, fromWireToolCalls(chunk.Message.ToolCalls)...)
			if err := provider.ValidateToolCalls(toolCalls); err != nil {
				provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
				return
			}
		}
		if chunk.Message.Content != "" {
			visible := chunk.Message.Content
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
		if chunk.Done {
			sawDone = true
			truncated = chunk.DoneReason == "length"
			if chunk.PromptEvalCount > 0 || chunk.EvalCount > 0 {
				usage = &provider.Usage{
					PromptTokens:     chunk.PromptEvalCount,
					CompletionTokens: chunk.EvalCount,
					TotalTokens:      chunk.PromptEvalCount + chunk.EvalCount,
				}
			}
			break
		}
	}

	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("read stream: %w", err)})
		return
	}
	// A clean scanner EOF (no read error) is not, by itself, proof the model
	// finished: an interrupted connection looks identical on the wire. Only
	// an explicit chunk carrying "done":true counts as a terminal signal —
	// mirrors the equivalent OpenAI streamResponse fix.
	if !sawDone {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrStreamInterrupted})
		return
	}
	if protocol.HarmonyRequired {
		tail, err := guard.Finish()
		if err != nil {
			provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
			return
		}
		completion.WriteString(tail)
		if tail != "" && !provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventDelta, Delta: tail}) {
			provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
			return
		}
	}

	if usage == nil {
		prompt := 0
		for _, m := range req.Messages {
			prompt += provider.EstimateTokens(m.Content)
			prompt += provider.EstimatedTokensPerImage * len(m.Images)
		}
		c := provider.EstimateTokens(completion.String())
		usage = &provider.Usage{
			PromptTokens:     prompt,
			CompletionTokens: c,
			TotalTokens:      prompt + c,
			Estimated:        true,
		}
	}
	turn := &provider.AssistantTurn{
		FinalContent: completion.String(), Reasoning: reasoning.String(), ToolCalls: toolCalls,
		Completed: len(toolCalls) == 0 && !truncated,
	}
	if len(toolCalls) > 0 && reasoning.Len() > 0 {
		turn.Continuation = &provider.ProviderContinuation{Reasoning: reasoning.String()}
	}
	provider.Emit(ctx, events, provider.ChatEvent{
		Type: provider.EventDone, Usage: usage, ToolCalls: toolCalls, Truncated: truncated, Turn: turn,
		ToolCallDiagnostics: provider.ObserveToolCallResponse(req.Model, req.Stream, completion.String(), toolCalls, truncated, false),
	})
}

// Capabilities describes the native Ollama API.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		SupportsStreaming:    true,
		SupportsModelList:    true,
		SupportsTokenUsage:   true, // prompt_eval_count / eval_count
		SupportsJSONMode:     true, // format: json
		SupportsSystemPrompt: true,
		// Support is selected-model dependent. Until model metadata is
		// available, keep it unknown and learn from the first real request.
		NativeTools:      provider.CapabilityUnknown,
		ReasoningEvents:  provider.CapabilityUnknown,
		StructuredOutput: provider.CapabilitySupported,
	}
}

func (p *Provider) CapabilitiesFor(model string) provider.Capabilities {
	caps := p.Capabilities()
	protocol := provider.ResolveModelProtocol(model, "")
	if protocol.Family == provider.ModelFamilyGPTOSS {
		caps.ModelFamily = protocol.Family
		caps.TemplateOwnership = provider.TemplateOwnershipProvider
		caps.HarmonyProtocol = provider.CapabilitySupported
		caps.ReasoningContinuation = provider.CapabilitySupported
		caps.StructuredReasoning = provider.CapabilitySupported
		caps.StreamingReasoning = provider.CapabilitySupported
		caps.NativeTools = provider.CapabilitySupported
		caps.ReasoningEvents = provider.CapabilitySupported
	}
	model = strings.TrimSpace(model)
	if model != "" {
		p.capMu.RLock()
		probed, ok := p.probedCap[model]
		p.capMu.RUnlock()
		if ok && probed.Authoritative && probed.AdmittedSequenceTokens > 0 {
			caps.ContextWindowTokens = probed.AdmittedSequenceTokens
		}
	}
	return caps
}

type showResponse struct {
	Parameters string         `json:"parameters"`
	ModelInfo  map[string]any `json:"model_info"`
}

// ProbeContextCapacity queries Ollama's /api/show endpoint for model metadata.
// Only an explicit Modelfile `num_ctx` parameter is treated as an authoritative
// per-sequence window; `model_info.<arch>.context_length` is the model's
// architectural maximum, not the active server's OLLAMA_CONTEXT_LENGTH default.
func (p *Provider) ProbeContextCapacity(ctx context.Context, model string) (provider.ContextCapacity, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return provider.ContextCapacity{Backend: "ollama", Note: "no model selected"}, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body, err := json.Marshal(struct {
		Model string `json:"model"`
	}{Model: model})
	if err != nil {
		return provider.ContextCapacity{Backend: "ollama"}, err
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, p.baseURL+"/api/show", bytes.NewReader(body))
	if err != nil {
		return provider.ContextCapacity{Backend: "ollama"}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		p.clearCachedCapacity(model)
		return provider.ContextCapacity{
			Backend: "ollama",
			Note:    "/api/show unavailable",
		}, fmt.Errorf("probe ollama /api/show: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		p.clearCachedCapacity(model)
		return provider.ContextCapacity{
			Backend: "ollama",
			Note:    fmt.Sprintf("/api/show returned status %d", resp.StatusCode),
		}, fmt.Errorf("probe ollama /api/show: status %d", resp.StatusCode)
	}
	var out showResponse
	if err := provider.DecodeJSONLimited(resp.Body, &out); err != nil {
		p.clearCachedCapacity(model)
		return provider.ContextCapacity{
			Backend: "ollama",
			Note:    "malformed /api/show metadata",
		}, fmt.Errorf("decode ollama /api/show: %w", err)
	}
	capInfo := interpretOllamaShow(out)
	p.storeCachedCapacity(model, capInfo)
	return capInfo, nil
}

func (p *Provider) storeCachedCapacity(model string, c provider.ContextCapacity) {
	p.capMu.Lock()
	if p.probedCap == nil {
		p.probedCap = make(map[string]provider.ContextCapacity)
	}
	p.probedCap[model] = c
	p.capMu.Unlock()
}

func (p *Provider) clearCachedCapacity(model string) {
	p.capMu.Lock()
	delete(p.probedCap, model)
	p.capMu.Unlock()
}

func interpretOllamaShow(out showResponse) provider.ContextCapacity {
	var modelMax int
	for k, v := range out.ModelInfo {
		if strings.HasSuffix(strings.ToLower(k), ".context_length") || strings.EqualFold(k, "context_length") {
			if n, ok := jsonPositiveInt(v); ok && n > modelMax {
				modelMax = n
			}
		}
	}
	numCtx, numCtxSeen, numCtxInvalid := parseOllamaNumCtx(out.Parameters)
	if numCtxInvalid {
		return provider.ContextCapacity{
			Backend:        "ollama",
			ModelMaxTokens: modelMax,
			Note:           "Modelfile num_ctx parameter is invalid or inconsistent",
		}
	}
	if numCtxSeen {
		if modelMax > 0 && numCtx > modelMax {
			return provider.ContextCapacity{
				Backend:        "ollama",
				ModelMaxTokens: modelMax,
				Note:           fmt.Sprintf("Modelfile num_ctx (%d) exceeds model max context_length (%d)", numCtx, modelMax),
			}
		}
		return provider.ContextCapacity{
			Backend:                "ollama",
			AdmittedSequenceTokens: numCtx,
			ModelMaxTokens:         modelMax,
			Authoritative:          true,
			Note:                   "explicit Modelfile num_ctx parameter",
		}
	}
	if modelMax > 0 {
		return provider.ContextCapacity{
			Backend:        "ollama",
			ModelMaxTokens: modelMax,
			Note:           "no explicit Modelfile num_ctx; active OLLAMA_CONTEXT_LENGTH server window is not advertised",
		}
	}
	return provider.ContextCapacity{
		Backend: "ollama",
		Note:    "/api/show reported neither num_ctx nor context_length",
	}
}

func parseOllamaNumCtx(parameters string) (val int, seen, invalid bool) {
	for _, line := range strings.Split(parameters, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 || !strings.EqualFold(fields[0], "num_ctx") {
			continue
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || n <= 0 {
			return 0, true, true
		}
		if seen && val != n {
			return 0, true, true
		}
		val = n
		seen = true
	}
	return val, seen, false
}

func jsonPositiveInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n > 0 && n == float64(int(n)) {
			return int(n), true
		}
	case int:
		if n > 0 {
			return n, true
		}
	}
	return 0, false
}
