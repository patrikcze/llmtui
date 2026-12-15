package mlxrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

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

// Runtime drives one MLX worker. Like every embedded.Runtime its
// Load/Generate/Close calls are serialized by the embedded Provider.
// ModelCapabilities and FingerprintFields may run concurrently with them
// (the TUI asks for capabilities while rendering), so they only touch the
// mutex-guarded import-record cache.
type Runtime struct {
	proc              *process
	opts              embedded.Options
	sidecar           Sidecar
	ready             wireEvent
	seq               int
	recycledForMemory bool

	diagMu        sync.Mutex
	diagLoaded    bool
	diagMLXVer    string
	diagOllamaVer string
	diagMemory    wireMemory
	diagPressure  string

	cacheMu sync.Mutex
	cache   map[string]cachedSidecar
}

// cachedSidecar memoizes an import record briefly, so per-frame capability
// lookups do not read the store on every render.
type cachedSidecar struct {
	side    Sidecar
	err     error
	fetched time.Time
}

// sidecarTTL bounds how stale a cached import record can be.
const sidecarTTL = 2 * time.Second

func (r *Runtime) cachedSidecar(opts embedded.Options) (Sidecar, error) {
	key := opts.MLX.StoreDir + "\x00" + filepath.Clean(opts.ModelPath)
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if c, ok := r.cache[key]; ok && time.Since(c.fetched) < sidecarTTL {
		return c.side, c.err
	}
	side, err := ReadSidecar(opts.MLX.StoreDir, opts.ModelPath)
	if r.cache == nil {
		r.cache = map[string]cachedSidecar{}
	}
	r.cache[key] = cachedSidecar{side: side, err: err, fetched: time.Now()}
	return side, err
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
	r.recycledForMemory = false
	r.diagMu.Lock()
	r.diagLoaded = true
	r.diagMLXVer = ev.MLXVersion
	r.diagOllamaVer = ev.Ollama
	r.diagMemory = wireMemory{}
	r.diagPressure = ""
	r.diagMu.Unlock()
	r.cacheMu.Lock()
	r.cache = nil // capability lookups see the record just loaded
	r.cacheMu.Unlock()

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
		if !r.recycledForMemory {
			return embedded.GenResult{}, errors.New("MLX runtime is not loaded")
		}
		if req.Progress != nil {
			req.Progress("restarting MLX worker (previously stopped under memory pressure) …")
		}
		if _, err := r.Load(ctx, r.opts, req.Progress); err != nil {
			return embedded.GenResult{}, fmt.Errorf("restart MLX worker: %w", err)
		}
	} else if !r.proc.alive() {
		if req.Progress != nil {
			req.Progress("MLX worker stopped; restarting …")
		}
		if _, err := r.Load(ctx, r.opts, req.Progress); err != nil {
			return embedded.GenResult{}, fmt.Errorf("restart MLX worker: %w", err)
		}
	}
	if sys := readSystemMemory(); sys.PressureLevel >= vmPressureCritical && req.Progress != nil {
		req.Progress("system memory pressure is critical; MLX will release GPU memory after this turn")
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
	malformed := false
	cancelSent := false
	waitCtx := ctx
	stopWait := func() {}
	defer func() { stopWait() }()
	// requestCancel asks the worker to stop this generation and bounds how
	// long llmtui waits for its terminal event.
	requestCancel := func() {
		if cancelSent {
			return
		}
		cancelSent = true
		_ = r.proc.send(map[string]string{"op": "cancel", "id": id})
		waitCtx, stopWait = context.WithTimeout(context.Background(), cancelTimeout)
	}
	malformedErr := func() error {
		return &embedded.MalformedToolCallError{Format: embedded.ToolFormat("mlx/" + r.sidecar.Parser)}
	}
	for {
		ev, err := r.proc.waitEvent(waitCtx)
		if err != nil {
			if ctx.Err() != nil && !cancelSent {
				requestCancel()
				continue
			}
			if cancelSent && errors.Is(err, context.DeadlineExceeded) {
				// The worker ignored the cancel: it is no longer trustworthy.
				r.proc.kill()
				r.diagMu.Lock()
				r.diagLoaded = false
				r.diagMu.Unlock()
				if malformed {
					return result, malformedErr()
				}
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
			if cancelSent {
				continue
			}
			call, err := toolCall(ev.Call)
			if err != nil {
				// Never drop a recognizable attempt: stop the worker and
				// report it once its terminal event arrives, so the next
				// request does not find the worker busy.
				malformed = true
				requestCancel()
				continue
			}
			result.ToolCalls = append(result.ToolCalls, call)
		case "done":
			r.handleTurnMemory(ev.Memory, req.Progress)
			if malformed {
				return result, malformedErr()
			}
			result.PromptTokens = ev.PromptTokens
			result.CompletionTokens = ev.CompletionTokens
			result.CompletionEstimated = ev.CompletionEstimate
			if ev.CachedPromptTokens != nil {
				result.CachedPromptTokens, result.CachedPromptKnown = *ev.CachedPromptTokens, true
			}
			result.Truncated = ev.DoneReason == "length"
			if ev.DoneReason == "cancelled" {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				return result, errors.New("MLX worker cancelled the generation unexpectedly")
			}
			return result, nil
		case "error":
			switch {
			case malformed || ev.Code == "malformed_tool_call":
				return result, malformedErr()
			case ev.Code == "context_exceeded":
				return result, fmt.Errorf("prompt exceeds the configured MLX context: %s", ev.Message)
			default:
				msg := fmt.Sprintf("MLX worker %s: %s", ev.Code, ev.Message)
				if looksLikeOOM(ev.Message) {
					msg += " (likely out of unified memory — try a smaller context_size or quantization)"
				}
				return result, errors.New(msg)
			}
		}
	}
}

// toolCall converts a worker call. An ID is kept only when the worker sent
// one; otherwise it stays empty so the TUI assigns a session-unique ID
// (tools.EnsureToolCallIDs), exactly as for Ollama, which sends none.
func toolCall(raw json.RawMessage) (provider.ToolCall, error) {
	var c wireToolCall
	if err := json.Unmarshal(raw, &c); err != nil || c.Function.Name == "" {
		return provider.ToolCall{}, errors.New("unreadable tool call")
	}
	args := strings.TrimSpace(string(c.Function.Arguments))
	if args == "" || args == "null" {
		args = "{}"
	}
	return provider.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: args}, nil
}

// handleTurnMemory records the worker's MLX allocator counters, surfaces any
// memory-pressure warning through progress, and stops the worker immediately
// under critical pressure so wired Metal memory is released while idle.
func (r *Runtime) handleTurnMemory(mem *wireMemory, progress func(string)) {
	var counters wireMemory
	if mem != nil {
		counters = *mem
	}
	assess := assessMemoryPressure(counters, readSystemMemory())
	r.diagMu.Lock()
	if mem != nil {
		r.diagMemory = counters
	}
	r.diagPressure = assess.Note
	r.diagMu.Unlock()
	if assess.Action == memoryActionOK {
		return
	}
	if progress != nil && assess.Note != "" {
		progress(assess.Note)
	}
	if assess.Action == memoryActionRecycle {
		r.shutdown()
		r.recycledForMemory = true
	}
}

// NativeDiagnostics reports the managed MLX worker version, latest allocator
// memory counters and any active memory-pressure note without blocking or
// starting a worker.
func (r *Runtime) NativeDiagnostics() embedded.NativeDiagnostics {
	r.diagMu.Lock()
	defer r.diagMu.Unlock()
	return embedded.NativeDiagnostics{
		Loaded:             r.diagLoaded,
		Engine:             embedded.EngineMLX,
		MLXVersion:         r.diagMLXVer,
		OllamaVersion:      r.diagOllamaVer,
		ActiveMemoryBytes:  r.diagMemory.Active,
		PeakMemoryBytes:    r.diagMemory.Peak,
		CacheMemoryBytes:   r.diagMemory.Cache,
		MemoryPressureNote: r.diagPressure,
	}
}

// Close stops the worker, releasing the model and its GPU memory.
func (r *Runtime) Close() error {
	r.recycledForMemory = false
	r.shutdown()
	return nil
}

func (r *Runtime) shutdown() {
	if r.proc != nil {
		r.proc.stop()
		r.proc = nil
	}
	r.diagMu.Lock()
	r.diagLoaded = false
	r.diagMu.Unlock()
}

// FingerprintFields identifies what an MLX response depends on beyond the
// shared request fields: the imported content, its renderer and parser, and
// the worker build that produced it.
func (r *Runtime) FingerprintFields(opts embedded.Options) []string {
	side, err := r.cachedSidecar(opts)
	if err != nil {
		return []string{"mlx-not-imported", filepath.Clean(opts.ModelPath)}
	}
	return []string{"mlx", side.ManifestDigest, side.Renderer, side.Parser, side.WorkerSums}
}

// ModelCapabilities reports what is verified for the imported model.
func (r *Runtime) ModelCapabilities(opts embedded.Options) embedded.RuntimeCapabilities {
	side, err := r.cachedSidecar(opts)
	if err != nil {
		return embedded.RuntimeCapabilities{}
	}
	return embedded.RuntimeCapabilities{
		NativeTools:   NativeToolsVerified(side),
		Architecture:  side.Architecture,
		ContextWindow: side.ContextLength,
		// Reasoning, structured output and vision stay unsupported until
		// verified on real hardware.
	}
}
