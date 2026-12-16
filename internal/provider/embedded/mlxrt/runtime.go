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

// verifiedToolProfile identifies a model/format/runtime combination whose
// native tool calls were verified end to end on real hardware (Audit F-08).
type verifiedToolProfile struct {
	Architecture  string
	Renderer      string
	Parser        string
	Thinking      bool
	OllamaVersion string
}

// verifiedToolProfiles lists the exact profiles whose native tool calling was
// verified on hardware. Every other import falls back to llmtui's prompt-based
// tool protocol. See docs/architecture/mlx-runtime-feasibility.md §11.
var verifiedToolProfiles = []verifiedToolProfile{
	{
		Architecture:  "Qwen3ForCausalLM",
		Renderer:      "qwen3-vl-instruct",
		Parser:        "qwen3",
		Thinking:      false,
		OllamaVersion: "v0.40.22",
	},
}

// Runtime drives one MLX worker. Like every embedded.Runtime its
// Load/Generate/Close calls are serialized by the embedded Provider.
// ModelCapabilities and FingerprintFields may run concurrently with them
// (the TUI asks for capabilities while rendering), so they only touch the
// mutex-guarded import-record cache.
type Runtime struct {
	proc                  *process
	storeLock             *storeLock
	opts                  embedded.Options
	sidecar               Sidecar
	ready                 wireEvent
	seq                   int
	workerProtocol        int
	recycledForMemory     bool
	lastOSCriticalRecycle time.Time

	diagMu        sync.Mutex
	diagLoaded    bool
	diagMLXVer    string
	diagOllamaVer string
	diagProtocol  int
	diagVariant   string
	diagMinMacOS  string
	diagTrust     string
	diagMetal     bool
	diagDevice    string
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
	ver, err := VerifyRuntimeDetail(opts.MLX.RuntimeDir)
	if err != nil {
		return embedded.ModelMeta{}, err
	}
	sums := ver.Sums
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

	lock, err := acquireStoreLock(opts.MLX.StoreDir, false)
	if err != nil {
		return embedded.ModelMeta{}, err
	}

	progress(fmt.Sprintf("starting MLX worker for %s …", filepath.Base(opts.ModelPath)))
	proc, err := startWorker(opts.MLX.RuntimeDir, opts.MLX.StoreDir, "serve", "--model", side.Name,
		"--context", strconv.Itoa(effectiveContext(opts.ContextSize, side.ContextLength)))
	if err != nil {
		lock.release()
		return embedded.ModelMeta{}, err
	}
	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	ev, err := proc.waitEvent(readyCtx)
	if err != nil {
		proc.kill()
		lock.release()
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
		lock.release()
		return embedded.ModelMeta{}, fmt.Errorf("MLX worker sent %q before ready: %s", ev.Event, ev.Message)
	}
	if ev.Protocol < MinProtocolVersion || ev.Protocol > ProtocolVersion {
		proc.kill()
		lock.release()
		return embedded.ModelMeta{}, fmt.Errorf("MLX worker speaks protocol %d, llmtui supports %d-%d; rebuild the worker", ev.Protocol, MinProtocolVersion, ProtocolVersion)
	}
	if ev.Protocol >= ProtocolVersion && !ev.Metal {
		proc.kill()
		lock.release()
		return embedded.ModelMeta{}, errors.New("MLX worker did not confirm Metal GPU initialization; refusing non-Metal fallback")
	}
	if ev.ManifestDigest != side.ManifestDigest {
		proc.kill()
		lock.release()
		return embedded.ModelMeta{}, errors.New("MLX store content does not match its import record; re-run llmtui mlx import")
	}
	variant := ev.Variant
	if variant == "" && ver.HasMeta {
		variant = ver.Meta.Variant
	}
	minMacOS := ""
	if ver.HasMeta {
		minMacOS = ver.Meta.EffectiveMinMacOS
	}
	r.proc, r.storeLock, r.opts, r.sidecar, r.ready = proc, lock, opts, side, ev
	r.workerProtocol = ev.Protocol
	r.recycledForMemory = false
	r.diagMu.Lock()
	r.diagLoaded = true
	r.diagMLXVer = ev.MLXVersion
	r.diagOllamaVer = ev.Ollama
	r.diagProtocol = ev.Protocol
	r.diagVariant = variant
	r.diagMinMacOS = minMacOS
	r.diagTrust = ver.TrustClass.Summary()
	r.diagMetal = ev.Metal
	r.diagDevice = ev.Device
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
	Isolated bool          `json:"isolated,omitempty"`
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
	out.Isolated = req.Isolated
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
	if req.Isolated && r.workerProtocol < ProtocolVersion {
		return embedded.GenResult{}, fmt.Errorf("isolated MLX requests require worker protocol %d (running protocol %d); rebuild the worker with workers/mlx/build.sh", ProtocolVersion, r.workerProtocol)
	}
	if sys := readSystemMemory(); sys.PressureLevel >= vmPressureCritical && req.Progress != nil {
		if !r.inOSRecycleCooldown(nowFunc()) {
			req.Progress("system memory pressure is critical; MLX will reclaim GPU memory after this turn")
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
				return result, errors.New(qualifyTerminationError(msg))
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

func (r *Runtime) inOSRecycleCooldown(now time.Time) bool {
	return !r.lastOSCriticalRecycle.IsZero() && now.Sub(r.lastOSCriticalRecycle) < memoryRecycleCooldown
}

// tryClearAllocatorCache asks a protocol v3+ worker to release idle Metal
// allocator free-list buffers without unloading weights or live KV cache.
func (r *Runtime) tryClearAllocatorCache() (wireMemory, bool) {
	if r.proc == nil || !r.proc.alive() || r.workerProtocol < ProtocolVersion {
		return wireMemory{}, false
	}
	r.seq++
	id := fmt.Sprintf("cc%d", r.seq)
	if err := r.proc.send(map[string]string{"op": "clear_cache", "id": id}); err != nil {
		return wireMemory{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), clearCacheTimeout)
	defer cancel()
	for {
		ev, err := r.proc.waitEvent(ctx)
		if err != nil {
			return wireMemory{}, false
		}
		if ev.ID != id {
			continue
		}
		if ev.Event == "cache_cleared" && ev.Memory != nil {
			return *ev.Memory, true
		}
		return wireMemory{}, false
	}
}

// handleTurnMemory records the worker's MLX allocator counters, attempts
// lightweight allocator-cache release before recycling when applicable, applies
// cooldown hysteresis against sustained OS-wide critical pressure, and stops
// the worker immediately when emergency memory release is required (Audit F-06).
func (r *Runtime) handleTurnMemory(mem *wireMemory, progress func(string)) {
	var counters wireMemory
	if mem != nil {
		counters = *mem
	}
	sys := readSystemMemory()
	// Reset OS-critical cooldown once host memory pressure normalizes.
	if sys.PressureLevel < vmPressureCritical {
		r.lastOSCriticalRecycle = time.Time{}
	}

	assess := assessMemoryPressure(counters, sys)

	// Before recycling or warning with a sizeable allocator free-list cache,
	// ask the worker to clear idle Metal buffers (preserves weights & KV cache).
	if assess.Action != memoryActionOK && counters.Cache >= clearCacheThresholdBytes {
		if updated, ok := r.tryClearAllocatorCache(); ok {
			counters = updated
			mem = &counters
			sys = readSystemMemory()
			assess = assessMemoryPressure(counters, sys)
		}
	}

	// Hysteresis: under sustained OS-wide critical pressure (driven by other
	// apps while MLX itself is below its self-critical limit), avoid killing
	// and reloading the worker on every turn within the cooldown window.
	now := nowFunc()
	if assess.Action == memoryActionRecycle && assess.OSCritical && !assess.SelfCritical && r.inOSRecycleCooldown(now) {
		assess.Action = memoryActionWarn
		assess.Note = fmt.Sprintf(
			"sustained system memory pressure (MLX active %s, allocator cache %s) — keeping freshly restarted MLX worker warm during cooldown to avoid reload thrashing",
			formatBytes(max(counters.Active, 0)), formatBytes(max(counters.Cache, 0)),
		)
	}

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
		if assess.OSCritical && !assess.SelfCritical {
			r.lastOSCriticalRecycle = now
		}
		r.shutdown()
		r.recycledForMemory = true
	}
}

// NativeDiagnostics reports the managed MLX worker version, confirmed Metal
// status, runtime trust classification, latest allocator memory counters, and
// any active memory-pressure note without blocking or starting a worker.
func (r *Runtime) NativeDiagnostics() embedded.NativeDiagnostics {
	r.diagMu.Lock()
	defer r.diagMu.Unlock()
	return embedded.NativeDiagnostics{
		Loaded:             r.diagLoaded,
		Engine:             embedded.EngineMLX,
		MLXVersion:         r.diagMLXVer,
		OllamaVersion:      r.diagOllamaVer,
		ProtocolVersion:    r.diagProtocol,
		RuntimeVariant:     r.diagVariant,
		EffectiveMinMacOS:  r.diagMinMacOS,
		RuntimeTrust:       r.diagTrust,
		MetalActive:        r.diagMetal,
		Device:             r.diagDevice,
		ActiveMemoryBytes:  r.diagMemory.Active,
		PeakMemoryBytes:    r.diagMemory.Peak,
		CacheMemoryBytes:   r.diagMemory.Cache,
		MemoryPressureNote: r.diagPressure,
	}
}

// Close stops the worker, releasing the model and its GPU memory.
func (r *Runtime) Close() error {
	r.recycledForMemory = false
	r.lastOSCriticalRecycle = time.Time{}
	r.shutdown()
	return nil
}

func (r *Runtime) shutdown() {
	if r.proc != nil {
		r.proc.stop()
		r.proc = nil
	}
	if r.storeLock != nil {
		r.storeLock.release()
		r.storeLock = nil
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
