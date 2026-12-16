// Package llamart implements embedded.Runtime with yzma's pure-Go llama.cpp
// bindings. It intentionally imports only yzma's llama, mtmd, and loader
// packages; yzma's optional downloader and network dependencies are not part
// of llmtui.
package llamart

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego"
	"github.com/hybridgroup/yzma/pkg/llama"
	"github.com/hybridgroup/yzma/pkg/loader"
	"github.com/hybridgroup/yzma/pkg/mtmd"
	"github.com/jupiterrider/ffi"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
	"github.com/patrikcze/llmtui/internal/runtime"
)

const (
	defaultContextSize = 8192
	defaultBatchSize   = 512
	allGPULayers       = 999
	tokenPieceBufSize  = 256
	// maxMoECacheMiB keeps moe_cache_mib << 20 inside llama.cpp's uint64
	// byte count.
	maxMoECacheMiB = math.MaxUint64 >> 20
)

type backendState struct {
	mu               sync.Mutex
	dir              string
	llamaInitialized bool
	mtmdInitialized  bool
	// llamaVersion and backendLoadErrors are recorded once, right after a
	// successful initialization, for NativeDiagnostics. ggml does not report
	// a backend library it failed to open (a Vulkan backend without
	// libvulkan, say): inference silently falls back to the CPU.
	nativeInfoRecorded bool
	llamaVersion       string
	backendLoadErrors  []string
}

var globalBackend backendState

var abortCallbacks struct {
	once       sync.Once
	callback   uintptr
	nextID     atomic.Uintptr
	registered sync.Map
}

// Runtime owns one llama.cpp model and context. Calls are serialized by the
// embedded provider; Runtime itself deliberately provides no concurrency
// contract. The context carries a conversation sequence with a reusable
// token prefix and a scratch sequence for isolated control requests
// (sequence.go).
type Runtime struct {
	model llama.Model
	lctx  llama.Context
	vocab llama.Vocab
	mem   llama.Memory
	mctx  mtmd.Context

	template  string
	nCtx      int
	batchSize int
	opts      embedded.Options
	protocol  provider.ModelProtocol
	kvTokens  []llama.Token
	// visibleControl holds the control tokens generation renders as text:
	// reasoning and tool delimiters that some vocabularies (Qwen4) mark as
	// control. See visibleControlTokens.
	visibleControl map[llama.Token]bool
	// kvContaminated is set as soon as mtmd evaluation may have inserted image
	// embeddings. Prefix reuse stays disabled until a later text request has
	// cleared memory and rebuilt a text-only cache.
	kvContaminated bool
	vision         visionNative
	kv             kvNative
	// nSeqMax is the sequence count the loaded context accepted. Isolated
	// requests use the control sequence only when it is at least
	// contextSequences; otherwise they share sequence 0 as before.
	nSeqMax int

	// purego callback slots live for the process lifetime. Install one callback
	// per context and update this flag per request instead of allocating a new
	// callback for every generation.
	abort   atomic.Bool
	abortID uintptr
}

// New returns an unloaded llama.cpp runtime.
func New() *Runtime {
	return &Runtime{kvTokens: []llama.Token{}, vision: defaultVisionNative(), kv: defaultKVNative()}
}

// Probe performs stat-only library validation. It never loads native code.
func (r *Runtime) Probe(opts embedded.Options) error {
	_, err := r.probeDir(opts)
	return err
}

// probeDir resolves the library directory and performs the same stat-only
// validation as Probe, returning the resolved directory. Load calls this
// instead of Probe so the (potentially expensive, for managed tiers)
// directory resolution and verification happens exactly once per call.
func (r *Runtime) probeDir(opts embedded.Options) (string, error) {
	dir, err := resolveLibraryDir(opts)
	if err != nil {
		return "", err
	}

	filename := loader.GetLibraryFilename(dir, "llama")
	info, err := os.Stat(filename)
	if err != nil {
		return "", fmt.Errorf(
			"llama.cpp library not found at %q: %w; run `llmtui runtime install` or see docs/embedded.md",
			filename,
			err,
		)
	}
	if info.IsDir() {
		return "", fmt.Errorf("llama.cpp library path %q is a directory; run `llmtui runtime install` or see docs/embedded.md", filename)
	}
	if err := validateRequiredLibraries(dir); err != nil {
		return "", fmt.Errorf("incomplete llama.cpp runtime: %w; run `llmtui runtime install` or see docs/embedded.md", err)
	}
	if opts.ModelPath != "" {
		modelInfo, err := os.Stat(opts.ModelPath)
		if err != nil {
			return "", fmt.Errorf("GGUF model not found at %q: %w", opts.ModelPath, err)
		}
		if modelInfo.IsDir() {
			return "", fmt.Errorf("GGUF model path %q is a directory", opts.ModelPath)
		}
	}
	if opts.MMProjPath != "" {
		projector, err := os.Stat(opts.MMProjPath)
		if err != nil {
			return "", fmt.Errorf("vision projector not found at %q: %w", opts.MMProjPath, err)
		}
		if projector.IsDir() {
			return "", fmt.Errorf("vision projector path %q is a directory; a matching mmproj GGUF file is required", opts.MMProjPath)
		}
		mtmdLibrary := loader.GetLibraryFilename(dir, "mtmd")
		mtmdInfo, err := os.Stat(mtmdLibrary)
		if err != nil {
			return "", fmt.Errorf("mtmd vision library not found at %q: %w; run `llmtui runtime install` or see docs/embedded.md", mtmdLibrary, err)
		}
		if mtmdInfo.IsDir() {
			return "", fmt.Errorf("mtmd vision library path %q is a directory", mtmdLibrary)
		}
	}
	return dir, nil
}

// Load initializes the process-global backend, then loads this runtime's model
// and bounded inference context. llama.cpp's backend remains initialized for
// the process lifetime; Close releases the per-runtime projector, context, and
// model.
func (r *Runtime) Load(
	ctx context.Context,
	opts embedded.Options,
	progress func(string),
) (meta embedded.ModelMeta, err error) {
	defer recoverError("load llama.cpp model", &err)

	if r.model != 0 || r.lctx != 0 {
		return meta, errors.New("llama.cpp runtime is already loaded")
	}
	if opts.ModelPath == "" {
		return meta, errors.New("GGUF model path is empty")
	}
	if opts.ContextSize < 0 {
		return meta, fmt.Errorf("context_size must not be negative: %d", opts.ContextSize)
	}
	if opts.Speculative.Type == embedded.SpeculativeDraftMTP {
		return meta, errors.New("speculative.type draft-mtp is not supported by llmtui's embedded runtime: the pinned yzma binds llama.cpp's NextN functions only in its experimental exp/speculative package, with no MTP decoder, and llmtui implements none; disable speculative decoding")
	}
	if err := opts.RopeScaling.Validate(); err != nil {
		return meta, err
	}
	if err := validateSampling(opts.Sampling); err != nil {
		return meta, err
	}
	if err := ctx.Err(); err != nil {
		return meta, err
	}
	dir, err := r.probeDir(opts)
	if err != nil {
		return meta, err
	}
	if err := ffi.EnsureAvailable(); err != nil {
		return meta, fmt.Errorf("embedded inference requires libffi: %w; install the libffi8 package on Linux (other providers remain available)", err)
	}
	nativeLogReset()
	if err := initBackend(dir); err != nil {
		return meta, fmt.Errorf("initialize llama.cpp libraries from %q: %w", dir, err)
	}
	if err := ctx.Err(); err != nil {
		return meta, err
	}

	modelParams := llama.ModelDefaultParams()
	gpuLayers, err := gpuLayerCount(opts.GPULayers)
	if err != nil {
		return meta, err
	}
	modelParams.NGpuLayers = gpuLayers

	started := time.Now()
	emitProgress(progress, "loading model weights …")
	model, err := llama.ModelLoadFromFile(opts.ModelPath, modelParams)
	if err != nil {
		return meta, fmt.Errorf("load GGUF model: %w%s%s", err, nativeLogTail(3), loadFailureHint(opts))
	}
	loaded := false
	defer func() {
		if loaded {
			return
		}
		var cleanupErrors []error
		if r.mctx != 0 {
			if freeErr := mtmd.Free(r.mctx); freeErr != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("free projector after load failure: %w", freeErr))
			}
			r.mctx = 0
		}
		if r.lctx != 0 {
			if freeErr := llama.Free(r.lctx); freeErr != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("free context after load failure: %w", freeErr))
			}
			r.lctx = 0
		}
		if model != 0 {
			if freeErr := llama.ModelFree(model); freeErr != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("free model after load failure: %w", freeErr))
			}
		}
		unregisterAbortSignal(r.abortID)
		r.abortID = 0
		err = errors.Join(err, errors.Join(cleanupErrors...))
	}()
	if err := ctx.Err(); err != nil {
		return meta, err
	}
	emitProgress(progress, fmt.Sprintf("model weights loaded in %s", time.Since(started).Round(time.Millisecond)))

	vocab := llama.ModelGetVocab(model)
	if vocab == 0 {
		return meta, errors.New("loaded model has no vocabulary")
	}

	nCtxTrain := int(llama.ModelNCtxTrain(model))
	nCtx := effectiveContextSize(opts.ContextSize, nCtxTrain, opts.RopeScaling.AllowsContextExtension())
	if opts.MMProjPath != "" && nCtx > math.MaxInt32 {
		return meta, fmt.Errorf("vision context_size %d exceeds mtmd's supported maximum %d", nCtx, math.MaxInt32)
	}
	contextParams, batchSize, err := buildContextParams(opts, nCtx)
	if err != nil {
		return meta, err
	}
	r.abortID = registerAbortSignal(&r.abort)
	contextParams.AbortCallback = processAbortCallback()
	contextParams.AbortCallbackData = r.abortID

	emitProgress(progress, fmt.Sprintf("initializing %d-token context …", nCtx))
	lctx, err := llama.InitFromModel(model, contextParams)
	if err != nil {
		return meta, fmt.Errorf(
			"initialize %d-token model context: %w%s; if this is a memory failure, lower context_size, keep swa_full unset, set kv_cache_type: q8_0 (requires flash_attention auto or on), or close other model servers (e.g. LM Studio, Ollama) while the embedded model is loaded",
			nCtx, err, nativeLogTail(3),
		)
	}
	r.lctx = lctx
	r.nSeqMax = int(llama.NSeqMax(lctx))
	mem, err := llama.GetMemory(lctx)
	if err != nil {
		return meta, fmt.Errorf("get model memory: %w", err)
	}
	if opts.MMProjPath != "" {
		if err := initMTMDBackend(dir); err != nil {
			return meta, fmt.Errorf("initialize mtmd vision library from %q: %w", dir, err)
		}
		if opts.BatchSize > math.MaxInt32 {
			return meta, fmt.Errorf("batch_size %d exceeds mtmd's supported maximum %d", opts.BatchSize, math.MaxInt32)
		}
		emitProgress(progress, "loading vision projector …")
		projectorParams := mtmd.ContextParamsDefault()
		projectorParams.UseGPU = opts.GPULayers != 0
		if opts.Threads > 0 {
			projectorParams.Threads = int32(opts.Threads)
		}
		mctx, initErr := mtmd.InitFromFile(opts.MMProjPath, model, projectorParams)
		if initErr != nil {
			return meta, fmt.Errorf("load vision projector %q: %w", opts.MMProjPath, initErr)
		}
		r.mctx = mctx
		if !mtmd.SupportVision(mctx) {
			return meta, fmt.Errorf("projector %q does not provide vision support for model %q", opts.MMProjPath, opts.ModelPath)
		}
		emitProgress(progress, "vision projector ready")
	}

	template := opts.ChatTemplate
	if template == "" {
		template = llama.ModelChatTemplate(model, "")
	}
	architecture, _ := llama.ModelMetaValStr(model, "general.architecture")
	tokenizerPre, _ := llama.ModelMetaValStr(model, "tokenizer.ggml.pre")
	sizeBytes, err := uint64ToInt64(llama.ModelSize(model))
	if err != nil {
		return meta, fmt.Errorf("read model size: %w", err)
	}

	meta = embedded.ModelMeta{
		Name:         filepath.Base(opts.ModelPath),
		Architecture: architecture,
		Quantization: llama.FtypeName(llama.ModelFtype(model)),
		NCtxTrain:    nCtxTrain,
		ContextSize:  nCtx,
		SizeBytes:    sizeBytes,
		Parameters:   llama.ModelNParams(model),
		HasTemplate:  template != "",
		Protocol:     provider.ResolveGGUFModelProtocol(opts.ModelPath, architecture, tokenizerPre),
	}

	opts.Sampling.Stop = slices.Clone(opts.Sampling.Stop)
	r.model = model
	r.vocab = vocab
	r.mem = mem
	r.template = template
	r.nCtx = nCtx
	r.batchSize = batchSize
	r.opts = opts
	r.protocol = meta.Protocol
	r.kvTokens = []llama.Token{}
	r.kvContaminated = false
	r.visibleControl = visibleControlTokens(
		func(text string) []llama.Token { return llama.Tokenize(vocab, text, false, true) },
		func(token llama.Token) bool { return llama.VocabIsControl(vocab, token) },
	)
	loaded = true
	emitProgress(progress, "model ready")
	return meta, nil
}

// loadFailureHint explains a model load that llama.cpp refused because the
// GGUF names a pre-tokenizer or architecture the loaded runtime predates.
func loadFailureHint(opts embedded.Options) string {
	pinned := "(unknown)"
	if pin, err := runtime.LoadPin(); err == nil {
		pinned = pin.LlamaTag
	}
	loaded, _ := globalBackend.nativeInfo()
	overridden := opts.LibraryPath != "" || os.Getenv("YZMA_LIB") != ""
	return unsupportedModelHint(nativeLogLines(), loaded, pinned, overridden)
}

// Generate formats and tokenizes a chat request, reuses an exact token prefix
// when safe, and streams UTF-8 text until EOG, a configured stop, cancellation,
// or the request token limit.
func (r *Runtime) Generate(
	ctx context.Context,
	req embedded.GenRequest,
	emit func(embedded.GenDelta),
) (result embedded.GenResult, err error) {
	defer recoverError("generate with llama.cpp", &err)

	if r.model == 0 || r.lctx == 0 || r.vocab == 0 || r.mem == 0 {
		return result, errors.New("llama.cpp runtime is not loaded")
	}
	if err := validateRequestSampling(req); err != nil {
		return result, err
	}
	if r.template == "" {
		return result, errors.New("model has no chat template; set providers.<name>.chat_template")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	if len(req.Messages) == 0 {
		return result, errors.New("chat request has no messages")
	}
	images, err := collectAndValidateImages(req.Messages)
	if err != nil {
		return result, err
	}
	messages := req.Messages
	if len(images) > 0 {
		if r.mctx == 0 {
			return result, errors.New("image messages require providers.<name>.mmproj_path with a projector matching the model")
		}
		marker := mtmd.GetMarker(r.mctx)
		if marker == "" {
			marker = mtmd.DefaultMarker()
		}
		if marker == "" {
			return result, errors.New("mtmd returned an empty image marker")
		}
		messages = injectVisionMarkers(messages, marker)
	}
	toolFormat := req.ToolFormat
	if r.protocol.HarmonyRequired {
		if _, ok := provider.ReasoningEffort(r.protocol, req.Reasoning); !ok {
			return result, errors.New("GPT-OSS reasoning must be low, medium, or high; disabling reasoning is unsupported")
		}
	} else if len(req.Tools) > 0 && toolFormat == "" {
		var ok bool
		toolFormat, ok = embedded.ResolveToolFormat(r.opts.ToolFormat, r.opts.ModelPath)
		if !ok {
			return result, fmt.Errorf("native tool format is unknown for model %q", r.opts.ModelPath)
		}
	}
	if !r.protocol.HarmonyRequired {
		messages, err = prepareToolMessages(messages, req.Tools, toolFormat)
		if err != nil {
			return result, err
		}
	}
	preserveReasoning := req.PreserveReasoning && strings.Contains(r.template, "preserve_reasoning")
	rendered, err := renderChatTemplateWithProtocol(
		r.template,
		messages,
		req.Tools,
		req.Reasoning,
		req.ReasoningEffort,
		preserveReasoning,
		r.protocol,
		applyTemplate,
	)
	if err != nil {
		return result, err
	}
	prompt := rendered.text

	r.abort.Store(false)
	abortDone := make(chan struct{})
	stopAbort := context.AfterFunc(ctx, func() {
		r.abort.Store(true)
		close(abortDone)
	})
	defer func() {
		if !stopAbort() {
			<-abortDone
		}
		r.abort.Store(false)
	}()

	multimodal := len(images) > 0
	// control marks an isolated request evaluated in the control sequence;
	// nextPosition then tracks its positions like the multimodal path does.
	control := false
	maxNew := 0
	var nextPosition llama.Pos
	if multimodal {
		visionResult, err := r.evaluateVisionPrompt(ctx, prompt, images, req.MaxTokens, req.Progress)
		if err != nil {
			return result, err
		}
		result.PromptTokens = visionResult.promptTokens
		// Image prompts clear model memory first, so nothing is reused.
		result.CachedPromptKnown = true
		maxNew = visionResult.maxNew
		nextPosition = visionResult.nextPosition
	} else {
		promptTokens := llama.Tokenize(r.vocab, prompt, true, true)
		if len(promptTokens) == 0 {
			return result, errors.New("chat template produced no prompt tokens")
		}
		result.PromptTokens = len(promptTokens)
		// Isolated control prompts decode in full; the conversation path
		// below overwrites this with its reused KV prefix.
		result.CachedPromptKnown = true
		if req.Isolated && r.nSeqMax >= contextSequences {
			control = true
			maxNew, err = r.prepareControlPrompt(len(promptTokens), req.MaxTokens)
			if err != nil {
				return result, err
			}
			defer func() {
				if releaseErr := r.releaseControlSequence(); releaseErr != nil {
					err = errors.Join(err, releaseErr)
				}
			}()
			if err := r.decodeControlPrompt(ctx, promptTokens, req.Progress); err != nil {
				return result, err
			}
			nextPosition = llama.Pos(len(promptTokens))
		} else {
			maxNew, err = generationBudget(len(promptTokens), req.MaxTokens, r.nCtx)
			if err != nil {
				return result, err
			}
			pending, err := r.preparePrompt(promptTokens)
			if err != nil {
				return result, err
			}
			result.CachedPromptTokens = len(promptTokens) - len(pending)
			if err := r.decodePrompt(ctx, pending, len(promptTokens), req.Progress); err != nil {
				return result, err
			}
		}
	}

	sampler, err := r.newSampler(req)
	if err != nil {
		return result, err
	}
	defer llama.SamplerFree(sampler)

	assembler := &embedded.Assembler{}
	stopScanner := embedded.NewStopScanner(r.opts.Sampling.Stop)
	reasoningRouter := newReasoningRouter(rendered)
	toolRouter := newToolOutputRouter(toolFormat, req.Tools)
	var harmony *harmonyDecoder
	if r.protocol.HarmonyRequired {
		harmony = newHarmonyDecoder(req.Tools)
	}
	var routeErr error
	emitRouted := func(text string) {
		if harmony != nil {
			deltas, err := harmony.Push(text)
			if err != nil {
				routeErr = err
				return
			}
			for _, delta := range deltas {
				emit(delta)
			}
			return
		}
		for _, delta := range reasoningRouter.Push(text) {
			if delta.Kind == embedded.DeltaReasoning || len(req.Tools) == 0 {
				emit(delta)
				continue
			}
			for _, visible := range toolRouter.Push(delta.Text) {
				emit(embedded.GenDelta{Kind: embedded.DeltaText, Text: visible})
			}
		}
	}
	var batch []llama.Token
	stopped := false
	terminated := false

	for range maxNew {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if len(batch) > 0 {
			switch {
			case multimodal:
				if err := r.decodeAt(ctx, batch[0], nextPosition); err != nil {
					return result, err
				}
				nextPosition++
			case control:
				if err := r.decodeControl(ctx, batch, nextPosition); err != nil {
					return result, err
				}
				nextPosition += llama.Pos(len(batch))
			default:
				if err := r.decode(ctx, batch); err != nil {
					return result, err
				}
				r.kvTokens = append(r.kvTokens, batch...)
			}
		}

		token := llama.SamplerSample(sampler, r.lctx, -1)
		if token == llama.TokenNull {
			return result, errors.New("llama.cpp sampler returned an invalid token")
		}
		isEOG := llama.VocabIsEOG(r.vocab, token)
		if isEOG && harmony == nil {
			terminated = true
			break
		}

		if !isEOG {
			result.CompletionTokens++
		}
		piece, err := tokenPieceSpecial(r.vocab, token, harmony != nil || r.visibleControl[token])
		if err != nil {
			return result, err
		}
		text := assembler.Push(piece)
		if text != "" {
			if harmony != nil {
				emitRouted(text)
				if routeErr != nil {
					return result, routeErr
				}
			} else {
				out, stop := stopScanner.Push(text)
				if out != "" {
					emitRouted(out)
				}
				if stop {
					stopped = true
					terminated = true
					break
				}
			}
		}
		if isEOG {
			terminated = true
			break
		}
		batch = []llama.Token{token}
	}

	if !stopped || harmony != nil {
		if tail := assembler.Flush(); tail != "" {
			if harmony != nil {
				emitRouted(tail)
			} else {
				out, stop := stopScanner.Push(tail)
				if out != "" {
					emitRouted(out)
				}
				stopped = stop
			}
		}
	}
	if !stopped && harmony == nil {
		if tail := stopScanner.Flush(); tail != "" {
			emitRouted(tail)
		}
	}
	if routeErr != nil {
		return result, routeErr
	}
	// Reaching maxNew without EOS or a configured stop is a truncated turn
	// for every template, including Gemma and constrained vision captures.
	// The Harmony branch already reports this; the ordinary path must do so
	// before tool parsing and before the provider emits EventDone.
	result.Truncated = !terminated && !stopped
	if harmony != nil {
		turn, err := harmony.Finish()
		if err != nil {
			return result, err
		}
		result.ToolCalls = turn.ToolCalls
		result.Turn = &turn
		return result, nil
	}
	for _, delta := range reasoningRouter.Flush() {
		if delta.Kind == embedded.DeltaReasoning || len(req.Tools) == 0 {
			emit(delta)
			continue
		}
		for _, visible := range toolRouter.Push(delta.Text) {
			emit(embedded.GenDelta{Kind: embedded.DeltaText, Text: visible})
		}
	}
	if len(req.Tools) > 0 {
		visible, calls, err := toolRouter.Finish()
		if err != nil {
			return result, err
		}
		for _, text := range visible {
			emit(embedded.GenDelta{Kind: embedded.DeltaText, Text: text})
		}
		result.ToolCalls = calls
	}
	return result, nil
}

// Close releases the per-runtime context and model. The process-global
// backend is intentionally retained because yzma/llama.cpp exposes it as
// process-global state and other embedded Runtime instances may still use it.
func (r *Runtime) Close() (err error) {
	defer recoverError("close llama.cpp runtime", &err)

	r.abort.Store(true)
	unregisterAbortSignal(r.abortID)
	r.abortID = 0
	lctx := r.lctx
	model := r.model
	mctx := r.mctx
	r.lctx = 0
	r.model = 0
	r.vocab = 0
	r.mem = 0
	r.mctx = 0
	r.template = ""
	r.nCtx = 0
	r.nSeqMax = 0
	r.batchSize = 0
	r.protocol = provider.ModelProtocol{}
	r.kvTokens = []llama.Token{}
	r.kvContaminated = false
	r.visibleControl = nil

	var errs []error
	if mctx != 0 {
		if freeErr := mtmd.Free(mctx); freeErr != nil {
			errs = append(errs, fmt.Errorf("free mtmd projector context: %w", freeErr))
		}
	}
	if lctx != 0 {
		if freeErr := llama.Free(lctx); freeErr != nil {
			errs = append(errs, fmt.Errorf("free llama.cpp context: %w", freeErr))
		}
	}
	if model != 0 {
		if freeErr := llama.ModelFree(model); freeErr != nil {
			errs = append(errs, fmt.Errorf("free llama.cpp model: %w", freeErr))
		}
	}
	return errors.Join(errs...)
}

// NativeDiagnostics reports llama.cpp backend registrations and devices after
// the runtime has loaded. It never initializes native code.
func (r *Runtime) NativeDiagnostics() embedded.NativeDiagnostics {
	if r.lctx == 0 {
		return embedded.NativeDiagnostics{}
	}
	version, loadErrors := globalBackend.nativeInfo()
	return embedded.NativeDiagnostics{
		Loaded:            true,
		Registrations:     llama.GGMLBackendRegCount(),
		Devices:           llama.GGMLBackendDeviceCount(),
		LlamaVersion:      version,
		BackendLoadErrors: loadErrors,
	}
}

func resolveLibraryDir(opts embedded.Options) (string, error) {
	// Use the new runtime resolution system which supports 5 tiers:
	// 1. Explicit config path (library_path) - trusted
	// 2. YZMA_LIB environment variable - trusted
	// 3. Executable-relative paths - managed
	// 4. User data runtime/<tag> - managed
	// 5. Legacy ~/.local/share/llmtui/llama.cpp - managed with warning
	//
	// Tiers 1-2 are trusted: full baseline presence probe but stamp mismatch
	// only produces a warning. Tiers 3-4 require matching LLAMA_VERSION,
	// manifest, and secure ownership.

	cfg := runtime.ResolveConfig{
		ExplicitPath: opts.LibraryPath,
		YzmaLib:      os.Getenv("YZMA_LIB"),
		Platform:     nil, // use defaults
		Pin:          nil, // use embedded pin
	}

	res, err := runtime.Resolve(cfg)
	if err != nil {
		return "", err
	}

	// res.Warnings (version mismatches, legacy directory, etc.) are not
	// surfaced here: there is no logger (see CLAUDE.md's Logging
	// convention), and this function runs on every embedded-provider
	// construction, not just a diagnostic invocation. `llmtui doctor`
	// performs the same resolution and prints these warnings — that is the
	// sanctioned place to check for them, proactively and on demand.
	return res.Dir, nil
}

func initBackend(dir string) error {
	if err := runtime.PrepareLibraryDir(dir); err != nil {
		return fmt.Errorf("prepare native runtime directory: %w", err)
	}
	err := globalBackend.initLlama(dir, llama.Load, func() error {
		// Capture native logs into a bounded in-memory ring instead of
		// silencing them: nothing reaches stderr (which would corrupt the
		// TUI), and load/allocation failures can quote the decisive lines.
		llama.LogSet(nativeLogCallback())
		return llama.Init()
	})
	if err != nil {
		return err
	}
	globalBackend.recordNativeInfo(dir, llama.Version, llama.GGMLBackendLoadErrors)
	return nil
}

// recordNativeInfo stores the loaded llama.cpp version and the ggml backend
// libraries in dir that fail to open. It runs once per process.
func (state *backendState) recordNativeInfo(dir string, version func() string, loadErrors func(string) []error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.nativeInfoRecorded {
		return
	}
	state.nativeInfoRecorded = true
	state.llamaVersion = version()
	for _, err := range loadErrors(dir) {
		state.backendLoadErrors = append(state.backendLoadErrors, err.Error())
	}
}

func (state *backendState) nativeInfo() (string, []string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.llamaVersion, append([]string(nil), state.backendLoadErrors...)
}

func (state *backendState) initLlama(dir string, load func(string) error, initialize func() error) (err error) {
	state.mu.Lock()
	defer state.mu.Unlock()

	if state.llamaInitialized {
		if state.dir != dir {
			return fmt.Errorf("llama.cpp is already initialized from %q and cannot be reloaded from %q in the same process; restart llmtui to change runtime directories", state.dir, dir)
		}
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("native llama initialization panic: %v", recovered)
		}
	}()
	if err := load(dir); err != nil {
		return err
	}
	if err := initialize(); err != nil {
		return fmt.Errorf("initialize llama.cpp backends from %q: %w", dir, err)
	}
	state.dir = dir
	state.llamaInitialized = true
	return nil
}

func initMTMDBackend(dir string) (err error) {
	globalBackend.mu.Lock()
	defer globalBackend.mu.Unlock()

	if globalBackend.dir != "" && globalBackend.dir != dir {
		return fmt.Errorf("native libraries are already initialized from %q and cannot load mtmd from %q in the same process", globalBackend.dir, dir)
	}
	if globalBackend.mtmdInitialized {
		return nil
	}
	// Defensive: initBackend already registers dir for Windows DLL search
	// (mtmd is always loaded from the same dir in the current call order),
	// but this keeps initMTMDBackend correct on its own if that ordering
	// ever changes.
	if err := runtime.PrepareLibraryDir(dir); err != nil {
		return fmt.Errorf("prepare native runtime directory: %w", err)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("native mtmd initialization panic: %v", recovered)
		}
	}()
	if err := mtmd.Load(dir); err != nil {
		return err
	}
	mtmd.LogSet(nativeLogCallback())
	globalBackend.dir = dir
	globalBackend.mtmdInitialized = true
	return nil
}

func processAbortCallback() uintptr {
	abortCallbacks.once.Do(func() {
		// llama_abort_callback receives its opaque user-data pointer and
		// returns a C bool. The numeric ID avoids storing Go pointers in C.
		abortCallbacks.callback = purego.NewCallback(func(id uintptr) uintptr {
			signal, ok := abortCallbacks.registered.Load(id)
			if ok && signal.(*atomic.Bool).Load() {
				return 1
			}
			return 0
		})
	})
	return abortCallbacks.callback
}

func registerAbortSignal(signal *atomic.Bool) uintptr {
	id := abortCallbacks.nextID.Add(1)
	abortCallbacks.registered.Store(id, signal)
	return id
}

func unregisterAbortSignal(id uintptr) {
	if id != 0 {
		abortCallbacks.registered.Delete(id)
	}
}

func gpuLayerCount(configured int) (int32, error) {
	if configured == -1 {
		return allGPULayers, nil
	}
	if configured < -1 || configured > math.MaxInt32 {
		return 0, fmt.Errorf("gpu_layers %d is outside the supported range -1..%d", configured, math.MaxInt32)
	}
	return int32(configured), nil
}

func validateSampling(sampling embedded.Sampling) error {
	if sampling.TopK < 0 || sampling.TopK > math.MaxInt32 {
		return fmt.Errorf("sampling.top_k %d is outside the supported range 0..%d", sampling.TopK, math.MaxInt32)
	}
	if sampling.RepeatLastN < 0 || sampling.RepeatLastN > math.MaxInt32 {
		return fmt.Errorf("sampling.repeat_last_n %d is outside the supported range 0..%d", sampling.RepeatLastN, math.MaxInt32)
	}
	if sampling.DRYAllowedLength < 0 || sampling.DRYAllowedLength > math.MaxInt32 {
		return fmt.Errorf("sampling.dry_allowed_length %d is outside the supported range 0..%d", sampling.DRYAllowedLength, math.MaxInt32)
	}
	if sampling.DRYPenaltyLastN < -1 || sampling.DRYPenaltyLastN > math.MaxInt32 {
		return fmt.Errorf("sampling.dry_penalty_last_n %d is outside the supported range -1..%d", sampling.DRYPenaltyLastN, math.MaxInt32)
	}
	for name, value := range map[string]float64{
		"min_p":            sampling.MinP,
		"repeat_penalty":   sampling.RepeatPenalty,
		"presence_penalty": sampling.PresencePenalty,
		"dry_multiplier":   sampling.DRYMultiplier,
		"dry_base":         sampling.DRYBase,
	} {
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > math.MaxFloat32 {
			return fmt.Errorf("sampling.%s must be finite and fit in float32", name)
		}
	}
	if sampling.MinP < 0 || sampling.MinP > 1 {
		return fmt.Errorf("sampling.min_p must be between 0 and 1: %g", sampling.MinP)
	}
	if sampling.RepeatPenalty < 0 {
		return fmt.Errorf("sampling.repeat_penalty must not be negative: %g", sampling.RepeatPenalty)
	}
	if sampling.DRYMultiplier < 0 {
		return fmt.Errorf("sampling.dry_multiplier must not be negative: %g", sampling.DRYMultiplier)
	}
	if sampling.DRYMultiplier > 0 && sampling.DRYBase <= 0 {
		return fmt.Errorf("sampling.dry_base must be greater than zero when DRY is enabled: %g", sampling.DRYBase)
	}
	for _, breaker := range sampling.DRYSequenceBreakers {
		if strings.IndexByte(breaker, 0) >= 0 {
			return errors.New("sampling.dry_sequence_breakers must not contain NUL bytes")
		}
	}
	return nil
}

func validateRequestSampling(req embedded.GenRequest) error {
	if math.IsNaN(req.Temperature) || math.IsInf(req.Temperature, 0) {
		return errors.New("temperature must be finite")
	}
	if math.IsNaN(req.TopP) || math.IsInf(req.TopP, 0) {
		return errors.New("top_p must be finite")
	}
	if req.TopP < 0 || req.TopP > 1 {
		return fmt.Errorf("top_p must be between 0 and 1: %g", req.TopP)
	}
	return nil
}

func effectiveContextSize(configured, trained int, allowExtension bool) int {
	if trained <= 0 {
		trained = defaultContextSize
	}
	if configured > trained && allowExtension {
		return configured
	}
	if configured > 0 && configured < trained {
		return configured
	}
	if configured > 0 {
		return trained
	}
	if trained < defaultContextSize {
		return trained
	}
	return defaultContextSize
}

func buildContextParams(opts embedded.Options, nCtx int) (llama.ContextParams, int, error) {
	if nCtx <= 0 || uint64(nCtx) > math.MaxUint32 {
		return llama.ContextParams{}, 0, fmt.Errorf("context_size %d is outside the supported range 1..%d", nCtx, uint64(math.MaxUint32))
	}
	if opts.Threads < 0 || opts.Threads > math.MaxInt32 {
		return llama.ContextParams{}, 0, fmt.Errorf("threads %d is outside the supported range 0..%d", opts.Threads, math.MaxInt32)
	}
	if opts.ThreadsBatch < 0 || opts.ThreadsBatch > math.MaxInt32 {
		return llama.ContextParams{}, 0, fmt.Errorf("threads_batch %d is outside the supported range 0..%d", opts.ThreadsBatch, math.MaxInt32)
	}
	if opts.BatchSize < 0 || uint64(opts.BatchSize) > math.MaxUint32 {
		return llama.ContextParams{}, 0, fmt.Errorf("batch_size %d is outside the supported range 0..%d", opts.BatchSize, uint64(math.MaxUint32))
	}
	if opts.UBatchSize < 0 || uint64(opts.UBatchSize) > math.MaxUint32 {
		return llama.ContextParams{}, 0, fmt.Errorf("ubatch_size %d is outside the supported range 0..%d", opts.UBatchSize, uint64(math.MaxUint32))
	}
	if opts.MoECacheMiB < 0 || uint64(opts.MoECacheMiB) > maxMoECacheMiB {
		return llama.ContextParams{}, 0, fmt.Errorf("moe_cache_mib %d is outside the supported range 0..%d", opts.MoECacheMiB, uint64(maxMoECacheMiB))
	}

	batchSize := opts.BatchSize
	if batchSize == 0 {
		batchSize = defaultBatchSize
	}
	if batchSize > nCtx {
		batchSize = nCtx
	}
	if opts.UBatchSize > batchSize {
		return llama.ContextParams{}, 0, fmt.Errorf("ubatch_size %d cannot exceed batch_size %d", opts.UBatchSize, batchSize)
	}

	kvCacheType, err := embedded.ParseKVCacheType(opts.KVCacheType)
	if err != nil {
		return llama.ContextParams{}, 0, err
	}
	flashAttention, err := embedded.ParseFlashAttention(opts.FlashAttention)
	if err != nil {
		return llama.ContextParams{}, 0, err
	}
	kvCacheK := opts.KVCache.TypeK
	if kvCacheK == "" {
		kvCacheK = kvCacheType
	}
	kvCacheK, err = embedded.ParseKVCacheType(kvCacheK)
	if err != nil {
		return llama.ContextParams{}, 0, fmt.Errorf("kv_cache.type_k: %w", err)
	}
	kvCacheV := opts.KVCache.TypeV
	if kvCacheV == "" {
		kvCacheV = kvCacheType
	}
	kvCacheV, err = embedded.ParseKVCacheType(kvCacheV)
	if err != nil {
		return llama.ContextParams{}, 0, fmt.Errorf("kv_cache.type_v: %w", err)
	}
	if err := embedded.ValidateKVFlashCombination(kvCacheV, flashAttention); err != nil {
		return llama.ContextParams{}, 0, err
	}

	params := llama.ContextDefaultParams()
	if err := applyContextOptions(&params, opts, nCtx, batchSize, kvCacheK, kvCacheV, flashAttention); err != nil {
		return llama.ContextParams{}, 0, err
	}
	return params, batchSize, nil
}

func applyContextOptions(
	params *llama.ContextParams,
	opts embedded.Options,
	nCtx, batchSize int,
	kvCacheK, kvCacheV, flashAttention string,
) error {
	if params == nil {
		return errors.New("nil llama context parameters")
	}
	params.NCtx = uint32(nCtx)
	params.NBatch = uint32(batchSize)
	// Conversation plus control sequence over one unified KV buffer, so the
	// conversation keeps all n_ctx cells (see sequence.go).
	params.NSeqMax = contextSequences
	params.KVUnified = 1
	if opts.UBatchSize > 0 {
		params.NUbatch = uint32(opts.UBatchSize)
	}
	if params.NUbatch > params.NBatch {
		params.NUbatch = params.NBatch
	}
	if opts.MoECacheMiB > 0 {
		params.MoeCacheSize = uint64(opts.MoECacheMiB) << 20
	}
	if opts.Threads > 0 {
		params.NThreads = int32(opts.Threads)
		params.NThreadsBatch = int32(opts.Threads)
	}
	if opts.ThreadsBatch > 0 {
		params.NThreadsBatch = int32(opts.ThreadsBatch)
	}
	if err := applyRopeScaling(params, opts.RopeScaling); err != nil {
		return err
	}

	// llama.cpp's C default is swa_full=true (full-size KV for every
	// sliding-window layer, kept for API compatibility upstream). llmtui
	// defaults to the window-sized SWA cache: on Gemma 4 E4B it shrinks
	// 131072-token KV from ~7.2 GiB to ~2.0 GiB, and generate.go already
	// falls back to a full re-decode whenever the SWA cache refuses a
	// partial prefix removal.
	if opts.SWAFull {
		params.SwaFull = 1
	} else {
		params.SwaFull = 0
	}
	params.TypeK = llamaKVCacheType(kvCacheK)
	params.TypeV = llamaKVCacheType(kvCacheV)
	if opts.KVCache.Offload != nil {
		if *opts.KVCache.Offload {
			params.Offload_kqv = 1
		} else {
			params.Offload_kqv = 0
		}
	}
	switch flashAttention {
	case embedded.FlashAttentionOn:
		params.FlashAttentionType = llama.FlashAttentionTypeEnabled
	case embedded.FlashAttentionOff:
		params.FlashAttentionType = llama.FlashAttentionTypeDisabled
	default:
		params.FlashAttentionType = llama.FlashAttentionTypeAuto
	}
	return nil
}

func llamaKVCacheType(value string) llama.GGMLType {
	switch value {
	case embedded.KVCacheTypeQ8_0:
		return llama.GGMLTypeQ8_0
	case embedded.KVCacheTypeQ4_0:
		return llama.GGMLTypeQ4_0
	default:
		return llama.GGMLTypeF16
	}
}

func applyRopeScaling(params *llama.ContextParams, scaling embedded.RopeScaling) error {
	switch scaling.Type {
	case embedded.RopeScalingNone:
		params.RopeScalingType = llama.RopeScalingTypeNone
	case embedded.RopeScalingLinear:
		params.RopeScalingType = llama.RopeScalingTypeLinear
	case embedded.RopeScalingYARN:
		params.RopeScalingType = llama.RopeScalingTypeYARN
	case embedded.RopeScalingLongRope:
		params.RopeScalingType = llama.RopeScalingTypeLongROPE
	case embedded.RopeScalingUnspecified:
	default:
		return fmt.Errorf("unsupported embedded rope_scaling_type %q", scaling.Type)
	}
	if value := scaling.FreqBase; value != nil {
		params.RopeFreqBase = float32(*value)
	}
	if value := scaling.FreqScale; value != nil {
		params.RopeFreqScale = float32(*value)
	}
	if value := scaling.ExtFactor; value != nil {
		params.YarnExtFactor = float32(*value)
	}
	if value := scaling.AttnFactor; value != nil {
		params.YarnAttnFactor = float32(*value)
	}
	if value := scaling.BetaFast; value != nil {
		params.YarnBetaFast = float32(*value)
	}
	if value := scaling.BetaSlow; value != nil {
		params.YarnBetaSlow = float32(*value)
	}
	if value := scaling.OrigCtx; value != nil {
		params.YarnOrigCtx = uint32(*value)
	}
	return nil
}

func uint64ToInt64(value uint64) (int64, error) {
	if value > math.MaxInt64 {
		return 0, fmt.Errorf("value %d exceeds int64", value)
	}
	return int64(value), nil
}

func emitProgress(progress func(string), message string) {
	if progress != nil {
		progress(message)
	}
}

func chatMessages(messages []provider.Message) ([]llama.ChatMessage, error) {
	result := make([]llama.ChatMessage, 0, len(messages))
	for _, message := range messages {
		if len(message.Images) > 0 {
			return nil, errors.New("embedded text inference does not support image messages")
		}
		result = append(result, llama.NewChatMessage(string(message.Role), message.Content))
	}
	if len(result) == 0 {
		return nil, errors.New("chat request has no messages")
	}
	return result, nil
}
