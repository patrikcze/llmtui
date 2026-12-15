//go:build llmtui_mlx_shim

// Command llmtui-mlx-worker is llmtui's managed MLX inference worker. It is
// built only by workers/mlx/build.sh (darwin/arm64, cgo) against a pinned
// Ollama release plus the overlay shim in workers/mlx/shim.
//
// The worker performs inference only. It never executes tools: parsed tool
// calls are reported to the parent as data.
//
// Subcommands:
//
//	probe                          report the loaded MLX runtime
//	import --source DIR --name N   explicit import of an MLX/SafeTensors
//	                               directory into the store at $OLLAMA_MODELS
//	serve  --model N               JSON lines over stdin/stdout until stdin closes
//
// stdout carries protocol messages only. The process's file descriptor 1 is
// redirected to stderr at startup, so native or library prints cannot corrupt
// the protocol stream.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ollama/ollama/api"
	"github.com/ollama/ollama/create"
	"github.com/ollama/ollama/manifest"
	"github.com/ollama/ollama/mlx"
	"github.com/ollama/ollama/mlxrunner"
	_ "github.com/ollama/ollama/mlxrunner/model/architectures"
	"github.com/ollama/ollama/model/parsers"
	"github.com/ollama/ollama/model/renderers"
	"github.com/ollama/ollama/types/model"

	"github.com/patrikcze/llmtui/workers/mlx/internal/checkpoint"
	"github.com/patrikcze/llmtui/workers/mlx/internal/libguard"
	"github.com/patrikcze/llmtui/workers/mlx/internal/proto"
	"github.com/patrikcze/llmtui/workers/mlx/internal/stopscan"
)

// ProtocolVersion is bumped on any incompatible change to the stdio messages.
// ProtocolVersion 2 added options.context_limit, completion_estimated and
// the import event's capability fields.
// ProtocolVersion 3 added isolated request evaluation, clear_cache op,
// explicit Metal/device/variant reporting in ready, and ollama version in
// imported events.
const ProtocolVersion = 3

// Build metadata injected by workers/mlx/build.sh.
var (
	ollamaVersion  = "unknown"
	runtimeVariant = "unknown"
	patchSHA256    = ""
)

var protoWriter *proto.Writer

func main() {
	// Keep a private copy of stdout for the protocol, then point fd 1 at
	// stderr for everything else.
	fd, err := syscall.Dup(1)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dup stdout:", err)
		os.Exit(2)
	}
	protoWriter = proto.NewWriter(os.NewFile(uintptr(fd), "protocol"), os.Stderr)
	if err := syscall.Dup2(2, 1); err != nil {
		fmt.Fprintln(os.Stderr, "redirect stdout:", err)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	if len(os.Args) < 2 {
		fatal(errors.New("usage: llmtui-mlx-worker probe|import|serve"))
	}
	switch os.Args[1] {
	case "probe":
		err = probe()
	case "import":
		err = runImport(os.Args[2:])
	case "serve":
		err = serve(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "llmtui-mlx-worker:", err)
	os.Exit(1)
}

func writeJSON(v any) {
	_ = protoWriter.WriteEvent(v)
}

// verifyLoadedLibrary checks as defense-in-depth (in addition to the
// pre-dlopen patch in mlx/dynamic.go) that libmlxc.dylib loaded strictly from
// this worker's colocated lib/ollama/mlx_metal_v<N>/ directory (Audit F-03).
func verifyLoadedLibrary() (string, string, error) {
	if err := mlx.CheckInit(); err != nil {
		return "", "", err
	}
	path, err := mlx.LoadedLibraryPath()
	if err != nil {
		return "", "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "", fmt.Errorf("resolve worker executable: %w", err)
	}
	variant, err := libguard.ValidateLoadedLibrary(exe, path)
	if err != nil {
		return "", "", err
	}
	return path, variant, nil
}

func probe() error {
	path, variant, err := verifyLoadedLibrary()
	if err != nil {
		return err
	}
	writeJSON(map[string]any{
		"protocol":     ProtocolVersion,
		"ollama":       ollamaVersion,
		"variant":      variant,
		"patch_sha256": patchSHA256,
		"mlx_version":  mlx.Version(),
		"library":      path,
		"gpu":          mlx.GPUIsAvailable(),
		"metal":        mlx.MetalIsAvailable(),
	})
	return nil
}

func requireStore() (string, error) {
	store := os.Getenv("OLLAMA_MODELS")
	if store == "" || !filepath.IsAbs(store) {
		return "", errors.New("OLLAMA_MODELS must name the llmtui-private model store as an absolute path")
	}
	if info, err := os.Stat(store); err != nil || !info.IsDir() {
		return "", fmt.Errorf("model store %q does not exist", store)
	}
	return store, nil
}

func runImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	source := fs.String("source", "", "MLX/SafeTensors model directory (read only)")
	name := fs.String("name", "", "store name for the imported model")
	rendererName := fs.String("renderer", "", "override the inferred built-in renderer")
	parserName := fs.String("parser", "", "override the inferred built-in parser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := requireStore()
	if err != nil {
		return err
	}
	if _, _, err := verifyLoadedLibrary(); err != nil {
		return err
	}
	if !filepath.IsAbs(*source) || *name == "" {
		return errors.New("import needs an absolute --source and a --name")
	}
	if !create.IsSafetensorsModelDir(*source) {
		return fmt.Errorf("%s is not a supported safetensors model directory (needs config.json + *.safetensors)", *source)
	}
	if err := checkpoint.CheckUniformQuantization(*source); err != nil {
		return err
	}
	if *rendererName != "" {
		if _, err := renderers.RenderWithRenderer(*rendererName, nil, nil, nil); err != nil && strings.Contains(err.Error(), "unknown renderer") {
			return err
		}
	}
	if *parserName != "" && parsers.ParserForName(*parserName) == nil {
		return fmt.Errorf("unknown parser %q", *parserName)
	}
	importDir, normalized, cleanup, err := checkpoint.NormalizeAffineMode(store, *source)
	if err != nil {
		return err
	}
	defer cleanup()
	started := time.Now()
	err = create.Create(context.Background(), *name, importDir,
		create.PipelineOptions{Renderer: *rendererName, Parser: *parserName, Validation: create.MLXValidationOptions{Warning: func(m string) { fmt.Fprintln(os.Stderr, "warning:", m) }}},
		create.ManifestBlobStore{},
		create.NewSafetensorsManifestWriter(create.SafetensorsManifestOptions{MinVersion: create.SafetensorsMinOllamaVersion}),
		func(status string) { fmt.Fprintln(os.Stderr, status) })
	if err != nil {
		return err
	}
	cfg, digest, err := readConfig(*name)
	if err != nil {
		return err
	}
	toolSupport, thinkingSupport := false, false
	if p := parsers.ParserForName(cfg.Parser); cfg.Parser != "" && p != nil {
		toolSupport, thinkingSupport = p.HasToolSupport(), p.HasThinkingSupport()
	}
	writeJSON(map[string]any{
		"event": "imported", "protocol": ProtocolVersion, "ollama": ollamaVersion, "variant": runtimeVariant,
		"name": *name, "manifest_digest": digest,
		"family": cfg.ModelFamily, "renderer": cfg.Renderer, "parser": cfg.Parser,
		"tool_support": toolSupport, "thinking_support": thinkingSupport,
		"seconds": time.Since(started).Seconds(), "normalized": normalized,
	})
	return nil
}

func readConfig(name string) (model.ConfigV2, string, error) {
	var cfg model.ConfigV2
	m, err := manifest.ParseNamedManifest(model.ParseName(name))
	if err != nil {
		return cfg, "", err
	}
	f, err := m.Config.Open()
	if err != nil {
		return cfg, "", err
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return cfg, "", err
	}
	return cfg, m.Digest(), nil
}

// Protocol messages.

type genOptions struct {
	Temperature *float32 `json:"temperature,omitempty"`
	TopP        *float32 `json:"top_p,omitempty"`
	TopK        *int     `json:"top_k,omitempty"`
	MinP        *float32 `json:"min_p,omitempty"`
	NumPredict  int      `json:"num_predict,omitempty"`
	Stop        []string `json:"stop,omitempty"`
	Seed        *int     `json:"seed,omitempty"`
	// ContextLimit is llmtui's configured context in tokens. The pinned
	// runner treats its own context size as a sizing hint only, so the
	// worker enforces this limit: an oversized prompt is refused and
	// generation is capped to the remaining room.
	ContextLimit int `json:"context_limit,omitempty"`
}

type inbound struct {
	Op       string          `json:"op"`
	ID       string          `json:"id"`
	Messages []api.Message   `json:"messages,omitempty"`
	Tools    []api.Tool      `json:"tools,omitempty"`
	Think    *api.ThinkValue `json:"think,omitempty"`
	Isolated bool            `json:"isolated,omitempty"`
	Options  genOptions      `json:"options"`
}

type outbound struct {
	Event              string                  `json:"event"`
	ID                 string                  `json:"id,omitempty"`
	Kind               string                  `json:"kind,omitempty"`
	Text               string                  `json:"text,omitempty"`
	Call               *api.ToolCall           `json:"call,omitempty"`
	PromptTokens       int                     `json:"prompt_tokens,omitempty"`
	CachedPromptTokens *int                    `json:"cached_prompt_tokens,omitempty"`
	CompletionTokens   int                     `json:"completion_tokens,omitempty"`
	DoneReason         string                  `json:"done_reason,omitempty"`
	PromptMillis       float64                 `json:"prompt_ms,omitempty"`
	EvalMillis         float64                 `json:"eval_ms,omitempty"`
	FirstTokenMillis   float64                 `json:"first_token_ms,omitempty"`
	Memory             *mlxrunner.LLMTUIMemory `json:"memory,omitempty"`
	UsageKnown         bool                    `json:"usage_known,omitempty"`
	CompletionEstimate bool                    `json:"completion_estimated,omitempty"`
	Code               string                  `json:"code,omitempty"`
	Message            string                  `json:"message,omitempty"`
}

type readyEvent struct {
	Event          string `json:"event"`
	Protocol       int    `json:"protocol"`
	Model          string `json:"model"`
	ManifestDigest string `json:"manifest_digest"`
	Family         string `json:"family"`
	Renderer       string `json:"renderer"`
	Parser         string `json:"parser"`
	ContextLength  int    `json:"context_length"`
	MLXVersion     string `json:"mlx_version"`
	Ollama         string `json:"ollama"`
	Variant        string `json:"variant,omitempty"`
	PatchSHA256    string `json:"patch_sha256,omitempty"`
	GPU            bool   `json:"gpu"`
	Metal          bool   `json:"metal"`
	Device         string `json:"device,omitempty"`
	LoadMillis     int64  `json:"load_ms"`
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	name := fs.String("model", "", "imported model name")
	contextHint := fs.Int("context", 0, "configured context, used to size MLX caches")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := requireStore(); err != nil {
		return err
	}
	_, loadedVariant, err := verifyLoadedLibrary()
	if err != nil {
		return err
	}
	cfg, digest, err := readConfig(*name)
	if err != nil {
		return fmt.Errorf("model %q is not imported: %w", *name, err)
	}
	if cfg.Renderer == "" {
		return fmt.Errorf("model %q has no built-in renderer; llmtui does not execute checkpoint templates in the MLX worker", *name)
	}

	// Ollama >= 0.40.22 persists prompt-derived KV caches to the user cache
	// directory by default. llmtui keeps no hidden conversation state on
	// disk, so the worker always disables it.
	if err := os.Setenv("OLLAMA_KV_CACHE_DISK_SIZE", "0"); err != nil {
		return err
	}
	started := time.Now()
	session, err := mlxrunner.LLMTUIOpen(context.Background(), *name, *contextHint)
	if err != nil {
		return err
	}
	writeJSON(readyEvent{
		Event: "ready", Protocol: ProtocolVersion, Model: *name, ManifestDigest: digest,
		Family: cfg.ModelFamily, Renderer: cfg.Renderer, Parser: cfg.Parser,
		ContextLength: session.ContextLength(), MLXVersion: mlx.Version(), Ollama: ollamaVersion,
		Variant: loadedVariant, PatchSHA256: patchSHA256,
		GPU: session.MetalActive(), Metal: session.MetalActive(), Device: session.Device(),
		LoadMillis: time.Since(started).Milliseconds(),
	})

	var (
		mu      sync.Mutex
		active  string
		cancel  context.CancelFunc
		running sync.WaitGroup
	)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		var msg inbound
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			writeJSON(outbound{Event: "error", Code: "bad_request", Message: err.Error()})
			continue
		}
		switch msg.Op {
		case "cancel":
			mu.Lock()
			if active == msg.ID && cancel != nil {
				cancel()
			}
			mu.Unlock()
		case "generate":
			mu.Lock()
			if active != "" {
				mu.Unlock()
				writeJSON(outbound{Event: "error", ID: msg.ID, Code: "busy", Message: "a generation is already running"})
				continue
			}
			ctx, c := context.WithCancel(context.Background())
			active, cancel = msg.ID, c
			mu.Unlock()
			running.Add(1)
			go func() {
				defer running.Done()
				terminal := generate(ctx, session, cfg, msg)
				c()
				mu.Lock()
				active, cancel = "", nil
				mu.Unlock()
				writeJSON(terminal)
			}()
		case "clear_cache":
			mu.Lock()
			busy := active != ""
			mu.Unlock()
			if busy {
				writeJSON(outbound{Event: "error", ID: msg.ID, Code: "busy", Message: "cannot clear allocator cache while a generation is running"})
				continue
			}
			clearCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
			mem, err := session.ClearCache(clearCtx)
			done()
			if err != nil {
				writeJSON(outbound{Event: "error", ID: msg.ID, Code: "clear_cache_failed", Message: err.Error()})
				continue
			}
			writeJSON(outbound{Event: "cache_cleared", ID: msg.ID, Memory: &mem})
		case "render":
			// Template-fidelity tests: return the exact prompt a generate
			// request would send to the model, without generating.
			prompt, _, err := renderPrompt(cfg, msg)
			if err != nil {
				writeJSON(outbound{Event: "error", ID: msg.ID, Code: "render_failed", Message: err.Error()})
				continue
			}
			writeJSON(outbound{Event: "rendered", ID: msg.ID, Text: prompt})
		default:
			writeJSON(outbound{Event: "error", ID: msg.ID, Code: "bad_request", Message: "unknown op " + msg.Op})
		}
	}
	// stdin closed (or broken): the parent is gone or asked us to stop.
	mu.Lock()
	if cancel != nil {
		cancel()
	}
	mu.Unlock()
	running.Wait()
	closeCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	if err := session.Close(closeCtx); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// generate runs one request and returns its terminal event (done or error).
// The caller releases the generation slot before writing it, so a client that
// reacts to the terminal event can never be answered "busy".
func generate(ctx context.Context, session *mlxrunner.LLMTUISession, cfg model.ConfigV2, msg inbound) outbound {
	fail := func(code string, err error) outbound {
		return outbound{Event: "error", ID: msg.ID, Code: code, Message: err.Error()}
	}
	prompt, parser, err := renderPrompt(cfg, msg)
	if err != nil {
		var re *renderError
		if errors.As(err, &re) {
			return fail(re.code, re.err)
		}
		return fail("render_failed", err)
	}

	opts := api.DefaultOptions()
	if v := msg.Options.Temperature; v != nil {
		opts.Temperature = *v
	}
	if v := msg.Options.TopP; v != nil {
		opts.TopP = *v
	}
	if v := msg.Options.TopK; v != nil {
		opts.TopK = *v
	}
	if v := msg.Options.MinP; v != nil {
		opts.MinP = *v
	}
	if msg.Options.NumPredict > 0 {
		opts.NumPredict = msg.Options.NumPredict
	}
	if v := msg.Options.Seed; v != nil {
		opts.Seed = *v
	}
	promptTokens := session.CountTokens(prompt)
	if limit := msg.Options.ContextLimit; limit > 0 {
		if promptTokens >= limit {
			return fail("context_exceeded", fmt.Errorf("the prompt is %d tokens and the context limit is %d", promptTokens, limit))
		}
		if room := limit - promptTokens; opts.NumPredict <= 0 || opts.NumPredict > room {
			opts.NumPredict = room
		}
	}
	// The pinned runner does not apply stop strings (Ollama's server does), so
	// the worker scans the raw model text before the parser sees it, as
	// llmtui's llama.cpp runtime does, and stops generation on a match.
	stops := stopscan.New(msg.Options.Stop)

	genCtx, stopGen := context.WithCancel(ctx)
	defer stopGen()

	started := time.Now()
	var firstToken time.Duration
	var final mlxrunner.CompletionResponse
	var parseErr error
	stopHit := false
	streamed := 0
	emit := func(raw string, done bool) {
		if parseErr != nil {
			return
		}
		if parser == nil {
			if raw != "" {
				writeJSON(outbound{Event: "delta", ID: msg.ID, Kind: "text", Text: raw})
			}
			return
		}
		content, thinking, calls, perr := parser.Add(raw, done)
		if perr != nil {
			// A recognizable but unparseable tool-call attempt: stop
			// generating and report it as the terminal event.
			parseErr = perr
			stopGen()
			return
		}
		if thinking != "" {
			writeJSON(outbound{Event: "delta", ID: msg.ID, Kind: "reasoning", Text: thinking})
		}
		if content != "" {
			writeJSON(outbound{Event: "delta", ID: msg.ID, Kind: "text", Text: content})
		}
		for i := range calls {
			writeJSON(outbound{Event: "tool_call", ID: msg.ID, Call: &calls[i]})
		}
	}
	completeFn := session.Complete
	if msg.Isolated {
		completeFn = session.CompleteIsolated
	}
	err = completeFn(genCtx, mlxrunner.CompletionRequest{Prompt: prompt, Options: opts}, func(r mlxrunner.CompletionResponse) {
		if r.Content != "" && firstToken == 0 {
			firstToken = time.Since(started)
		}
		if r.Done {
			final = r
		} else if r.Content != "" {
			streamed++
		}
		if stopHit {
			return
		}
		text, hit := stops.Push(r.Content)
		if hit {
			stopHit = true
			emit(text, true)
			stopGen()
			return
		}
		if r.Done {
			text += stops.Flush()
		}
		emit(text, r.Done)
	})
	if parseErr != nil {
		return fail("malformed_tool_call", parseErr)
	}

	out := outbound{
		Event: "done", ID: msg.ID,
		FirstTokenMillis: float64(firstToken) / float64(time.Millisecond),
	}
	switch {
	case stopHit:
		out.DoneReason = "stop"
	case ctx.Err() != nil:
		out.DoneReason = "cancelled"
	case err != nil && strings.Contains(err.Error(), "exceeds the model's maximum context length"):
		return fail("context_exceeded", err)
	case err != nil:
		return fail("generation_failed", err)
	case final.DoneReason != 0:
		out.DoneReason = "length"
	default:
		out.DoneReason = "stop"
	}
	if final.Done {
		out.UsageKnown = true
		out.PromptTokens = final.PromptEvalCount
		out.CachedPromptTokens = final.PromptEvalCachedCount
		out.CompletionTokens = final.EvalCount
		out.PromptMillis = float64(final.PromptEvalDuration) / float64(time.Millisecond)
		out.EvalMillis = float64(final.EvalDuration) / float64(time.Millisecond)
	} else {
		// Stopped early: the runner sends no final counts. The prompt size
		// is still exact; the completion count is the number of streamed
		// token pieces, reported as an estimate.
		out.PromptTokens = promptTokens
		out.CompletionTokens = streamed
		out.CompletionEstimate = true
	}
	memCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if mem, err := session.Memory(memCtx); err == nil {
		out.Memory = &mem
	}
	return out
}

type renderError struct {
	code string
	err  error
}

func (e *renderError) Error() string { return e.err.Error() }

// renderPrompt applies the imported model's built-in renderer and prepares
// its parser exactly as Ollama's chat handler does: parser.Init first (it may
// rewrite the tool list), then render with the processed tools.
func renderPrompt(cfg model.ConfigV2, msg inbound) (string, parsers.Parser, error) {
	var parser parsers.Parser
	tools := msg.Tools
	if cfg.Parser != "" {
		parser = parsers.ParserForName(cfg.Parser)
		if parser == nil {
			return "", nil, &renderError{"unsupported_model", fmt.Errorf("unknown parser %q", cfg.Parser)}
		}
		var last *api.Message
		if len(msg.Messages) > 0 {
			last = &msg.Messages[len(msg.Messages)-1]
		}
		tools = parser.Init(msg.Tools, last, msg.Think)
	} else if len(msg.Tools) > 0 {
		return "", nil, &renderError{"unsupported_tools", errors.New("this model has no built-in tool-call parser")}
	}
	prompt, err := renderers.RenderWithRenderer(cfg.Renderer, msg.Messages, tools, msg.Think)
	if err != nil {
		return "", nil, &renderError{"render_failed", err}
	}
	return prompt, parser, nil
}
