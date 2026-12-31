// Package openai implements a provider for any OpenAI-compatible server:
// LM Studio, vLLM, llama.cpp, Unsloth, and similar local backends.
package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
)

// Provider speaks the OpenAI chat completions API.
type Provider struct {
	name    string
	baseURL string
	apiKey  string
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

// New creates an OpenAI-compatible provider. name is the configured provider
// name (e.g. "lmstudio"); baseURL should include the /v1 suffix.
func New(name, baseURL, apiKey string, opts ...Option) *Provider {
	p := &Provider{
		name:    name,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{}, // no global timeout: streams are long-lived
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *Provider) Name() string { return p.name }

func (p *Provider) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return req, nil
}

// HealthCheck verifies the server answers the /models endpoint.
func (p *Provider) HealthCheck(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := p.newRequest(ctx, http.MethodGet, "/models", nil)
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

type modelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func (p *Provider) ListModels(ctx context.Context) ([]provider.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, provider.DefaultTimeout)
	defer cancel()
	req, err := p.newRequest(ctx, http.MethodGet, "/models", nil)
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
	var out modelsResponse
	if err := provider.DecodeJSONLimited(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	vision := p.lmStudioVisionByID(ctx)
	models := make([]provider.ModelInfo, 0, len(out.Data))
	for _, m := range out.Data {
		info := provider.ModelInfo{ID: m.ID, Name: m.ID}
		if v, ok := vision[m.ID]; ok {
			info.Vision = &v
		}
		models = append(models, info)
	}
	return models, nil
}

// lmStudioModelsResponse is LM Studio's native model listing (distinct from
// the plain OpenAI-compatible /models endpoint), which reports each model's
// real type: "vlm" for vision-capable, "llm" for text-only, "embeddings" for
// embedding models.
type lmStudioModelsResponse struct {
	Data []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"data"`
}

// lmStudioVisionByID queries LM Studio's native /api/v0/models endpoint for
// authoritative per-model vision capability. It returns nil when the
// endpoint isn't available — any other OpenAI-compatible backend (vLLM,
// llama.cpp, Unsloth, generic servers) — so callers fall back to the
// model-ID heuristic via provider.ResolveVision.
func (p *Provider) lmStudioVisionByID(ctx context.Context) map[string]bool {
	root := strings.TrimSuffix(p.baseURL, "/v1")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/api/v0/models", nil)
	if err != nil {
		return nil
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out lmStudioModelsResponse
	if err := provider.DecodeJSONLimited(resp.Body, &out); err != nil {
		return nil
	}
	result := make(map[string]bool, len(out.Data))
	for _, m := range out.Data {
		if m.Type == "" {
			continue
		}
		result[m.ID] = m.Type == "vlm"
	}
	return result
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []wireMessage `json:"messages"`
	// Temperature and TopP are sent unconditionally: 0 is a meaningful value
	// (deterministic sampling), so omitempty would silently fall back to the
	// server default. Config defaults always populate them.
	Temperature float64        `json:"temperature"`
	TopP        float64        `json:"top_p"`
	MaxTokens   int            `json:"max_tokens,omitempty"`
	Stream      bool           `json:"stream"`
	StreamOpts  *streamOptions `json:"stream_options,omitempty"`
	Tools       []wireTool     `json:"tools,omitempty"`
	// ReasoningEffort is the structured effort control used by compatible
	// servers: GPT-OSS always, Qwen 3.8 when the user chose low, medium or
	// high. It is omitted for every other model family.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// ChatTemplateKwargs passes template variables to backends that support
	// them (vLLM, llama.cpp server). Only enable_thinking (plus Qwen 3.8's
	// reasoning_effort) is set, and only when the user chose an explicit
	// reasoning mode; backends that don't know the field ignore it. Never
	// sent to api.openai.com, which rejects unknown request fields.
	ChatTemplateKwargs map[string]any  `json:"chat_template_kwargs,omitempty"`
	ResponseFormat     *responseFormat `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type       string              `json:"type"`
	JSONSchema *jsonSchemaResponse `json:"json_schema,omitempty"`
}

type jsonSchemaResponse struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// wireTool is the OpenAI function-calling tool declaration.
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

// wireToolCall is one tool invocation in an assistant message or response.
type wireToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function wireFunctionCall `json:"function"`
}

type wireFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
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

// toWireToolCalls replays assistant tool calls from history. Arguments that
// are not valid JSON (a truncated or malformed call, or the empty string a
// no-argument call can carry) are sent as "{}", matching the Ollama
// provider. OpenAI-compatible servers parse history arguments: Ollama's /v1
// endpoint answers 400 "invalid tool call arguments" and llama.cpp's server
// 500 "Failed to parse tool call arguments as JSON", so one bad call would
// otherwise fail every later request in the session (audit P3-8). The
// model still sees its mistake through the correlated tool result's error.
func toWireToolCalls(calls []provider.ToolCall) []wireToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]wireToolCall, 0, len(calls))
	for _, c := range calls {
		args := c.Arguments
		if !json.Valid([]byte(args)) {
			args = "{}"
		}
		out = append(out, wireToolCall{ID: c.ID, Type: "function",
			Function: wireFunctionCall{Name: c.Name, Arguments: args}})
	}
	return out
}

func fromWireToolCalls(calls []wireToolCall) []provider.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]provider.ToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, provider.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	return out
}

// wireMessage is the OpenAI message format. Content is a plain string for
// text-only messages and a list of content parts when images are attached.
type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	// Reasoning is the community Chat Completions convention recommended by
	// OpenAI for returning GPT-OSS raw CoT during an active tool cycle.
	Reasoning string `json:"reasoning,omitempty"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

func toWireMessages(msgs []provider.Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		if len(m.Images) == 0 {
			reasoning := ""
			if m.Continuation != nil && len(m.ToolCalls) > 0 {
				reasoning = m.Continuation.Reasoning
			}
			out = append(out, wireMessage{
				Role:       string(m.Role),
				Content:    m.Content,
				ToolCalls:  toWireToolCalls(m.ToolCalls),
				ToolCallID: m.ToolCallID,
				Reasoning:  reasoning,
			})
			continue
		}
		parts := make([]contentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, contentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			mime := img.MIME
			if mime == "" {
				mime = "image/png"
			}
			parts = append(parts, contentPart{
				Type: "image_url",
				ImageURL: &imageURL{
					URL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img.Data),
				},
			})
		}
		out = append(out, wireMessage{Role: string(m.Role), Content: parts})
	}
	return out
}

// openAIHosted reports whether the base URL is OpenAI's own API, which has no
// chat template to pass variables to.
func (p *Provider) openAIHosted() bool {
	u, err := url.Parse(p.baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "openai.com" || strings.HasSuffix(host, ".openai.com")
}

// Chat sends a chat completion request, streaming when req.Stream is set.
func (p *Provider) Chat(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	if err := provider.ValidateResponseConstraint(req); err != nil {
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}
	if req.ResponseConstraint != nil && len(req.ResponseConstraint.JSONSchema) == 0 {
		return nil, fmt.Errorf("%s: response constraint requires a JSON Schema", p.name)
	}
	body := chatCompletionRequest{
		Model:       req.Model,
		Messages:    toWireMessages(req.Messages),
		Temperature: req.Temperature,
		TopP:        req.TopP,
		MaxTokens:   req.MaxTokens,
		Stream:      req.Stream,
		Tools:       toWireTools(req.Tools),
	}
	protocol := provider.ResolveModelProtocol(req.Model, "")
	if protocol.HarmonyRequired {
		effort, ok := provider.ReasoningEffort(protocol, req.Reasoning)
		if !ok {
			return nil, fmt.Errorf("%s: GPT-OSS reasoning must be low, medium, or high; disabling reasoning is unsupported", p.name)
		}
		body.ReasoningEffort = effort
	}
	if constraint := req.ResponseConstraint; constraint != nil {
		name := constraint.Name
		if name == "" {
			name = "response"
		}
		body.ResponseFormat = &responseFormat{Type: "json_schema", JSONSchema: &jsonSchemaResponse{
			Name: name, Strict: constraint.Strict, Schema: constraint.JSONSchema,
		}}
	}
	if req.Stream {
		body.StreamOpts = &streamOptions{IncludeUsage: true}
	}
	if !protocol.HarmonyRequired && !p.openAIHosted() {
		switch req.Reasoning {
		case "on":
			body.ChatTemplateKwargs = map[string]any{"enable_thinking": true}
		case "off":
			body.ChatTemplateKwargs = map[string]any{"enable_thinking": false}
		case "low", "medium", "high":
			// Qwen 3.8's template reads reasoning_effort from the template
			// variables (vLLM, llama.cpp server, LM Studio); servers that map
			// the top-level field themselves read that one. Both carry the
			// same value, which is constant for the request, so the rendered
			// system prefix is identical on every continuation.
			if effort, ok := provider.ReasoningEffort(protocol, req.Reasoning); ok {
				body.ReasoningEffort = effort
				body.ChatTemplateKwargs = map[string]any{"enable_thinking": true, "reasoning_effort": effort}
			}
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := p.newRequest(ctx, http.MethodPost, "/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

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
	if req.Stream {
		go p.streamResponse(ctx, resp.Body, req, events)
	} else {
		go p.wholeResponse(ctx, resp.Body, req, events)
	}
	return events, nil
}

type chatCompletionResponse struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Message struct {
			Content          string         `json:"content"`
			Reasoning        string         `json:"reasoning"`
			ReasoningContent string         `json:"reasoning_content"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usagePayload `json:"usage"`
}

type usagePayload struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		// CachedTokens is a pointer so an absent field stays "unknown"
		// rather than reading as zero reuse.
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *usagePayload) toUsage() *provider.Usage {
	if u == nil {
		return nil
	}
	usage := provider.Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		usage = usage.WithCachedPrompt(*u.PromptTokensDetails.CachedTokens)
	}
	return &usage
}

func (p *Provider) wholeResponse(ctx context.Context, body io.ReadCloser, req provider.ChatRequest, events chan<- provider.ChatEvent) {
	defer close(events)
	defer body.Close()

	var out chatCompletionResponse
	if err := provider.DecodeJSONLimited(body, &out); err != nil {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("decode response: %w", err)})
		return
	}
	if err := inBandError(out.Error); err != nil {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
		return
	}
	if len(out.Choices) == 0 {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: fmt.Errorf("response contained no choices")})
		return
	}
	toolCalls := fromWireToolCalls(out.Choices[0].Message.ToolCalls)
	if err := provider.ValidateToolCalls(toolCalls); err != nil {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: err})
		return
	}
	content := out.Choices[0].Message.Content
	protocol := provider.ResolveModelProtocol(req.Model, "")
	reasoning := out.Choices[0].Message.Reasoning
	if reasoning == "" {
		reasoning = out.Choices[0].Message.ReasoningContent
	}
	if reasoning != "" {
		event := provider.ChatEvent{Type: provider.EventReasoning, Delta: reasoning}
		if protocol.HarmonyRequired {
			event.Delta = ""
			event.ReasoningBytes = len(reasoning)
		}
		if !provider.Emit(ctx, events, event) {
			provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
			return
		}
	}
	if protocol.HarmonyRequired && (provider.ContainsHarmonyControlToken(content) || looksLikeUnparsedToolCall(content)) {
		provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventError, Err: provider.ErrHarmonyProtocol})
		return
	}
	malformed := !protocol.HarmonyRequired && len(toolCalls) == 0 && looksLikeUnparsedToolCall(content)
	if !malformed && !provider.Emit(ctx, events, provider.ChatEvent{Type: provider.EventDelta, Delta: content}) {
		provider.TryEmit(events, provider.ChatEvent{Type: provider.EventError, Err: ctx.Err()})
		return
	}
	usage := out.Usage.toUsage()
	if usage == nil {
		usage = estimateUsage(req, content)
	}
	finishReason := out.Choices[0].FinishReason
	truncated := finishReason != nil && *finishReason == "length"
	turn := &provider.AssistantTurn{FinalContent: content, Reasoning: reasoning, ToolCalls: toolCalls, Completed: len(toolCalls) == 0 && !truncated}
	if len(toolCalls) > 0 && reasoning != "" {
		turn.Continuation = &provider.ProviderContinuation{Reasoning: reasoning}
	}
	provider.Emit(ctx, events, provider.ChatEvent{
		Type: provider.EventDone, Usage: usage, ToolCalls: toolCalls, Truncated: truncated, Turn: turn, MalformedToolCall: malformed,
		ToolCallDiagnostics: provider.ObserveToolCallResponse(req.Model, false, content, toolCalls, truncated, malformed),
	})
}

// looksLikeUnparsedToolCall reports whether content is a failed tool-call
// attempt rather than a real answer. Harmony's function recipient is the
// reliable signal, whether the backend preserves its normal dot separator or
// degrades it to whitespace (observed from LM Studio as `to=functions grep`).
// Optional whitespace around '=' covers the same token-stripping failure. LM
// Studio can also strip the recipient and tool name entirely, leaving only
// `to=...?`; that ambiguous remnant is rejected only as the whole completion
// so ordinary prose containing the notation remains valid.
func looksLikeUnparsedToolCall(content string) bool {
	trimmed := strings.TrimSpace(content)
	return strings.HasPrefix(trimmed, "to=functions.") || strings.HasPrefix(trimmed, "to=functions ") || trimmed == "to=...?"
}

func estimateUsage(req provider.ChatRequest, completion string) *provider.Usage {
	prompt := 0
	for _, m := range req.Messages {
		prompt += provider.EstimateTokens(m.Content)
		prompt += provider.EstimatedTokensPerImage * len(m.Images)
	}
	c := provider.EstimateTokens(completion)
	return &provider.Usage{
		PromptTokens:     prompt,
		CompletionTokens: c,
		TotalTokens:      prompt + c,
		Estimated:        true,
	}
}

// Capabilities describes a generic OpenAI-compatible server. Token usage is
// requested via stream_options but not all servers honor it.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		SupportsStreaming:    true,
		SupportsModelList:    true,
		SupportsTokenUsage:   true,
		SupportsJSONMode:     true,
		SupportsSystemPrompt: true,
		// Generic OpenAI-compatible servers vary by implementation and model.
		// Unknown preserves a bounded optimistic tool attempt; a config
		// override or one real rejection supplies authoritative knowledge.
		NativeTools:      provider.CapabilityUnknown,
		ReasoningEvents:  provider.CapabilityUnknown,
		StructuredOutput: provider.CapabilitySupported,
	}
}

// CapabilitiesFor adds centralized selected-model protocol knowledge without
// changing the conservative behavior for unknown OpenAI-compatible servers.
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
