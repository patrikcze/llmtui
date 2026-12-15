package mlxrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

// defaultContext bounds an unconfigured context the way the llama.cpp
// runtime does: min(model maximum, 8192).
const defaultContext = 8192

// verifiedToolPairs lists the renderer/parser pairs whose native tool calls
// were verified end to end on real hardware. Native tools are reported only
// for these; every other import falls back to llmtui's prompt-based tool
// protocol. See docs/architecture/mlx-runtime-feasibility.md §11.
var verifiedToolPairs = map[[2]string]bool{
	{"qwen3-vl-instruct", "qwen3"}: true,
}

// Runtime drives one MLX worker. Like every embedded.Runtime it is not
// thread-safe; the embedded Provider serializes calls.
type Runtime struct {
	proc    *process
	opts    embedded.Options
	sidecar Sidecar
	ready   wireEvent
	seq     int
}

// New returns an unloaded MLX runtime.
func New() embedded.Runtime { return &Runtime{} }

// Probe checks platform, runtime presence and a fresh import using stat
// calls and two small file reads. It starts nothing and loads nothing.
func (r *Runtime) Probe(opts embedded.Options) error {
	if !Supported() {
		return ErrUnsupportedPlatform
	}
	if err := ProbeRuntime(opts.MLX.RuntimeDir); err != nil {
		return err
	}
	side, err := ReadSidecar(opts.MLX.StoreDir, opts.ModelPath)
	if err != nil {
		return importHint(err, opts.ModelPath)
	}
	if err := CheckFresh(side); err != nil {
		return importHint(err, opts.ModelPath)
	}
	return nil
}

func importHint(err error, source string) error {
	if errors.Is(err, ErrNotImported) || errors.Is(err, ErrStale) {
		return fmt.Errorf("%w; run: llmtui mlx import %q", err, source)
	}
	return err
}

// Load verifies the runtime and the import, starts the worker and waits for
// it to load the model.
func (r *Runtime) Load(ctx context.Context, opts embedded.Options, progress func(string)) (embedded.ModelMeta, error) {
	if progress == nil {
		progress = func(string) {}
	}
	if !Supported() {
		return embedded.ModelMeta{}, ErrUnsupportedPlatform
	}
	r.shutdown()
	progress("verifying MLX runtime …")
	sums, err := VerifyRuntime(opts.MLX.RuntimeDir)
	if err != nil {
		return embedded.ModelMeta{}, err
	}
	side, err := ReadSidecar(opts.MLX.StoreDir, opts.ModelPath)
	if err != nil {
		return embedded.ModelMeta{}, importHint(err, opts.ModelPath)
	}
	if err := CheckFresh(side); err != nil {
		return embedded.ModelMeta{}, importHint(err, opts.ModelPath)
	}
	if side.WorkerSums != sums {
		return embedded.ModelMeta{}, fmt.Errorf("MLX model was imported with a different worker build; run: llmtui mlx import %q", opts.ModelPath)
	}

	progress(fmt.Sprintf("starting MLX worker for %s …", filepath.Base(opts.ModelPath)))
	proc, err := startWorker(opts.MLX.RuntimeDir, opts.MLX.StoreDir, "serve", "--model", side.Name,
		"--context", strconv.Itoa(effectiveContext(opts.ContextSize, side.ContextLength)))
	if err != nil {
		return embedded.ModelMeta{}, err
	}
	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	ev, err := proc.waitEvent(readyCtx)
	if err != nil {
		proc.kill()
		if ctx.Err() != nil {
			return embedded.ModelMeta{}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return embedded.ModelMeta{}, fmt.Errorf("MLX worker did not become ready within %s", readyTimeout)
		}
		return embedded.ModelMeta{}, err
	}
	if ev.Event != "ready" {
		proc.kill()
		return embedded.ModelMeta{}, fmt.Errorf("MLX worker sent %q before ready: %s", ev.Event, ev.Message)
	}
	if ev.Protocol != ProtocolVersion {
		proc.kill()
		return embedded.ModelMeta{}, fmt.Errorf("MLX worker speaks protocol %d, llmtui needs %d; rebuild the worker", ev.Protocol, ProtocolVersion)
	}
	if ev.ManifestDigest != side.ManifestDigest {
		proc.kill()
		return embedded.ModelMeta{}, errors.New("MLX store content does not match its import record; re-run llmtui mlx import")
	}
	r.proc, r.opts, r.sidecar, r.ready = proc, opts, side, ev

	ctxLen := effectiveContext(opts.ContextSize, ev.ContextLength)
	return embedded.ModelMeta{
		Name:         filepath.Base(opts.ModelPath),
		Architecture: side.Architecture,
		Quantization: "mlx",
		NCtxTrain:    ev.ContextLength,
		ContextSize:  ctxLen,
		HasTemplate:  true,
		Protocol:     provider.ResolveModelProtocol(opts.ModelPath, side.Architecture),
	}, nil
}

func effectiveContext(configured, modelMax int) int {
	switch {
	case configured > 0 && (modelMax == 0 || configured <= modelMax):
		return configured
	case configured > 0:
		return modelMax
	case modelMax > 0 && modelMax < defaultContext:
		return modelMax
	default:
		return defaultContext
	}
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolName   string         `json:"tool_name,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string `json:"id,omitempty"`
	Function struct {
		Index     int             `json:"index"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

type wireOptions struct {
	Temperature  *float64 `json:"temperature,omitempty"`
	TopP         *float64 `json:"top_p,omitempty"`
	TopK         *int     `json:"top_k,omitempty"`
	MinP         *float64 `json:"min_p,omitempty"`
	NumPredict   int      `json:"num_predict,omitempty"`
	Stop         []string `json:"stop,omitempty"`
	Seed         *int     `json:"seed,omitempty"`
	ContextLimit int      `json:"context_limit,omitempty"`
}

type wireGenerate struct {
	Op       string        `json:"op"`
	ID       string        `json:"id"`
	Messages []wireMessage `json:"messages"`
	Tools    []wireTool    `json:"tools,omitempty"`
	Think    *bool         `json:"think,omitempty"`
	Options  wireOptions   `json:"options"`
}

// buildRequest maps an embedded request to the worker's wire request.
func buildRequest(id string, opts embedded.Options, ctxLen int, req embedded.GenRequest) (wireGenerate, error) {
	out := wireGenerate{Op: "generate", ID: id}
	for _, m := range req.Messages {
		if len(m.Images) > 0 {
			return out, errors.New("the MLX engine does not support image input yet")
		}
		wm := wireMessage{Role: string(m.Role), Content: m.Content, ToolName: m.ToolName, ToolCallID: m.ToolCallID}
		for i, c := range m.ToolCalls {
			var tc wireToolCall
			tc.ID = c.ID
			tc.Function.Index = i
			tc.Function.Name = c.Name
			args := strings.TrimSpace(c.Arguments)
			if args == "" {
				args = "{}"
			}
			if !json.Valid([]byte(args)) {
				return out, fmt.Errorf("tool call %q has invalid JSON arguments", c.Name)
			}
			tc.Function.Arguments = json.RawMessage(args)
			wm.ToolCalls = append(wm.ToolCalls, tc)
		}
		out.Messages = append(out.Messages, wm)
	}
	for _, t := range req.Tools {
		var wt wireTool
		wt.Type = "function"
		wt.Function.Name, wt.Function.Description, wt.Function.Parameters = t.Name, t.Description, t.Parameters
		out.Tools = append(out.Tools, wt)
	}
	switch strings.ToLower(strings.TrimSpace(req.Reasoning)) {
	case "on":
		v := true
		out.Think = &v
	case "off":
		v := false
		out.Think = &v
	}
	temp, topP := req.Temperature, req.TopP
	out.Options.Temperature = &temp
	if topP > 0 {
		out.Options.TopP = &topP
	}
	if s := opts.Sampling; s.TopK > 0 || s.MinP > 0 {
		if s.TopK > 0 {
			k := s.TopK
			out.Options.TopK = &k
		}
		if s.MinP > 0 {
			p := s.MinP
			out.Options.MinP = &p
		}
	}
	if opts.Sampling.Seed != 0 {
		seed := int(opts.Sampling.Seed)
		out.Options.Seed = &seed
	}
	out.Options.Stop = opts.Sampling.Stop
	out.Options.NumPredict = req.MaxTokens
	out.Options.ContextLimit = ctxLen
	return out, nil
}

// Generate runs one completion in the worker. A worker that died since the
// last request is restarted first, so one crash costs one failed turn.
func (r *Runtime) Generate(ctx context.Context, req embedded.GenRequest, emit func(embedded.GenDelta)) (embedded.GenResult, error) {
	if req.Grammar != "" {
		return embedded.GenResult{}, errors.New("the MLX engine does not support GBNF-constrained output")
	}
	if r.proc == nil {
		return embedded.GenResult{}, errors.New("MLX runtime is not loaded")
	}
	if !r.proc.alive() {
		if req.Progress != nil {
			req.Progress("MLX worker stopped; restarting …")
		}
		if _, err := r.Load(ctx, r.opts, req.Progress); err != nil {
			return embedded.GenResult{}, fmt.Errorf("restart MLX worker: %w", err)
		}
	}
	r.seq++
	id := fmt.Sprintf("g%d", r.seq)
	wire, err := buildRequest(id, r.opts, effectiveContext(r.opts.ContextSize, r.ready.ContextLength), req)
	if err != nil {
		return embedded.GenResult{}, err
	}
	if err := r.proc.send(wire); err != nil {
		return embedded.GenResult{}, r.proc.exitError()
	}

	var result embedded.GenResult
	calls := 0
	cancelSent := false
	waitCtx := ctx
	for {
		ev, err := r.proc.waitEvent(waitCtx)
		if err != nil {
			if ctx.Err() != nil && !cancelSent {
				cancelSent = true
				_ = r.proc.send(map[string]string{"op": "cancel", "id": id})
				var cancel context.CancelFunc
				waitCtx, cancel = context.WithTimeout(context.Background(), cancelTimeout)
				defer cancel()
				continue
			}
			if ctx.Err() != nil {
				// The worker ignored the cancel: it is no longer trustworthy.
				r.proc.kill()
				return result, ctx.Err()
			}
			return result, err
		}
		if ev.ID != id {
			continue
		}
		switch ev.Event {
		case "delta":
			if cancelSent || ev.Text == "" {
				continue
			}
			kind := embedded.DeltaText
			if ev.Kind == "reasoning" {
				kind = embedded.DeltaReasoning
			}
			emit(embedded.GenDelta{Kind: kind, Text: ev.Text})
		case "tool_call":
			call, err := toolCall(ev.Call, r.seq, calls)
			if err != nil {
				return result, &embedded.MalformedToolCallError{Format: embedded.ToolFormat("mlx/" + r.sidecar.Parser)}
			}
			calls++
			result.ToolCalls = append(result.ToolCalls, call)
		case "done":
			result.PromptTokens = ev.PromptTokens
			result.CompletionTokens = ev.CompletionTokens
			result.CompletionEstimated = ev.CompletionEstimate
			if ev.CachedPromptTokens != nil {
				result.CachedPromptTokens, result.CachedPromptKnown = *ev.CachedPromptTokens, true
			}
			result.Truncated = ev.DoneReason == "length"
			if ev.DoneReason == "cancelled" {
				return result, ctx.Err()
			}
			return result, nil
		case "error":
			switch ev.Code {
			case "malformed_tool_call":
				return result, &embedded.MalformedToolCallError{Format: embedded.ToolFormat("mlx/" + r.sidecar.Parser)}
			case "context_exceeded":
				return result, fmt.Errorf("prompt exceeds the configured MLX context: %s", ev.Message)
			default:
				return result, fmt.Errorf("MLX worker %s: %s", ev.Code, ev.Message)
			}
		}
	}
}

func toolCall(raw json.RawMessage, seq, index int) (provider.ToolCall, error) {
	var c wireToolCall
	if err := json.Unmarshal(raw, &c); err != nil || c.Function.Name == "" {
		return provider.ToolCall{}, errors.New("unreadable tool call")
	}
	args := strings.TrimSpace(string(c.Function.Arguments))
	if args == "" || args == "null" {
		args = "{}"
	}
	id := c.ID
	if id == "" {
		id = fmt.Sprintf("mlx_call_%d_%d", seq, index)
	}
	return provider.ToolCall{ID: id, Name: c.Function.Name, Arguments: args}, nil
}

// Close stops the worker, releasing the model and its GPU memory.
func (r *Runtime) Close() error {
	r.shutdown()
	return nil
}

func (r *Runtime) shutdown() {
	if r.proc != nil {
		r.proc.stop()
		r.proc = nil
	}
}

// FingerprintFields identifies what an MLX response depends on beyond the
// shared request fields: the imported content, its renderer and parser, and
// the worker build that produced it.
func (r *Runtime) FingerprintFields(opts embedded.Options) []string {
	side, err := ReadSidecar(opts.MLX.StoreDir, opts.ModelPath)
	if err != nil {
		return []string{"mlx-not-imported", filepath.Clean(opts.ModelPath)}
	}
	return []string{"mlx", side.ManifestDigest, side.Renderer, side.Parser, side.WorkerSums}
}

// ModelCapabilities reports what is verified for the imported model.
func (r *Runtime) ModelCapabilities(opts embedded.Options) embedded.RuntimeCapabilities {
	side, err := ReadSidecar(opts.MLX.StoreDir, opts.ModelPath)
	if err != nil {
		arch, ctx, _ := SourceArchitecture(opts.ModelPath)
		return embedded.RuntimeCapabilities{Architecture: arch, ContextWindow: ctx}
	}
	return embedded.RuntimeCapabilities{
		NativeTools:   NativeToolsVerified(side),
		Architecture:  side.Architecture,
		ContextWindow: side.ContextLength,
		// Reasoning, structured output and vision stay unsupported until
		// verified on real hardware.
	}
}
