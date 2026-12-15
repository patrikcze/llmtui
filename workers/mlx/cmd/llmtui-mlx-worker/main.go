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
)

// ProtocolVersion is bumped on any incompatible change to the stdio messages.
const ProtocolVersion = 1

// ollamaVersion is the pinned upstream module version, set by build.sh.
var ollamaVersion = "unknown"

var protoOut *os.File

func main() {
	// Keep a private copy of stdout for the protocol, then point fd 1 at
	// stderr for everything else.
	fd, err := syscall.Dup(1)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dup stdout:", err)
		os.Exit(2)
	}
	protoOut = os.NewFile(uintptr(fd), "protocol")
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
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		return
	}
	_, _ = protoOut.Write(append(data, '\n'))
}

func probe() error {
	if err := mlx.CheckInit(); err != nil {
		return err
	}
	path, _ := mlx.LoadedLibraryPath()
	writeJSON(map[string]any{
		"protocol":    ProtocolVersion,
		"ollama":      ollamaVersion,
		"mlx_version": mlx.Version(),
		"library":     path,
		"gpu":         mlx.GPUIsAvailable(),
		"metal":       mlx.MetalIsAvailable(),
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
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := requireStore(); err != nil {
		return err
	}
	if !filepath.IsAbs(*source) || *name == "" {
		return errors.New("import needs an absolute --source and a --name")
	}
	if !create.IsSafetensorsModelDir(*source) {
		return fmt.Errorf("%s is not a supported safetensors model directory (needs config.json + *.safetensors)", *source)
	}
	if err := checkUniformQuantization(*source); err != nil {
		return err
	}
	started := time.Now()
	err := create.Create(context.Background(), *name, *source,
		create.PipelineOptions{Validation: create.MLXValidationOptions{Warning: func(m string) { fmt.Fprintln(os.Stderr, "warning:", m) }}},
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
	writeJSON(map[string]any{
		"event": "imported", "name": *name, "manifest_digest": digest,
		"architecture": cfg.ModelFamily, "renderer": cfg.Renderer, "parser": cfg.Parser,
		"seconds": time.Since(started).Seconds(),
	})
	return nil
}

// checkUniformQuantization refuses mlx-lm mixed-precision checkpoints. Their
// config.json "quantization" block carries per-module overrides (for example
// 8-bit MLP projections in a 4-bit model). The pinned Ollama import reads only
// the global bits/group_size and labels every tensor with it, so such a model
// imports cleanly and then fails inside MLX at load
// ("[quantized_matmul] The shapes of the weight and scales are incompatible").
func checkUniformQuantization(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return err
	}
	var cfg struct {
		Quantization       map[string]json.RawMessage `json:"quantization"`
		QuantizationConfig map[string]json.RawMessage `json:"quantization_config"`
		TextConfig         struct {
			Quantization map[string]json.RawMessage `json:"quantization"`
		} `json:"text_config"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config.json: %w", err)
	}
	for _, block := range []map[string]json.RawMessage{cfg.Quantization, cfg.QuantizationConfig, cfg.TextConfig.Quantization} {
		var global struct {
			Bits      int `json:"bits"`
			GroupSize int `json:"group_size"`
		}
		if b, ok := block["bits"]; ok {
			_ = json.Unmarshal(b, &global.Bits)
		}
		if g, ok := block["group_size"]; ok {
			_ = json.Unmarshal(g, &global.GroupSize)
		}
		mixed, example := 0, ""
		for key, raw := range block {
			var override struct {
				Bits      *int `json:"bits"`
				GroupSize *int `json:"group_size"`
			}
			if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &override) != nil {
				continue
			}
			if (override.Bits != nil && *override.Bits != global.Bits) ||
				(override.GroupSize != nil && *override.GroupSize != global.GroupSize) {
				mixed++
				if example == "" || key < example {
					example = key
				}
			}
		}
		if mixed > 0 {
			return fmt.Errorf("unsupported mixed-precision checkpoint: %d modules override the global %d-bit/group %d quantization (for example %q); the pinned MLX runtime supports only uniformly quantized MLX checkpoints",
				mixed, global.Bits, global.GroupSize, example)
		}
	}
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
}

type inbound struct {
	Op       string          `json:"op"`
	ID       string          `json:"id"`
	Messages []api.Message   `json:"messages,omitempty"`
	Tools    []api.Tool      `json:"tools,omitempty"`
	Think    *api.ThinkValue `json:"think,omitempty"`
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
	LoadMillis     int64  `json:"load_ms"`
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	name := fs.String("model", "", "imported model name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := requireStore(); err != nil {
		return err
	}
	cfg, digest, err := readConfig(*name)
	if err != nil {
		return fmt.Errorf("model %q is not imported: %w", *name, err)
	}
	if cfg.Renderer == "" {
		return fmt.Errorf("model %q has no built-in renderer; llmtui does not execute checkpoint templates in the MLX worker", *name)
	}

	started := time.Now()
	session, err := mlxrunner.LLMTUIOpen(context.Background(), *name, 0)
	if err != nil {
		return err
	}
	writeJSON(readyEvent{
		Event: "ready", Protocol: ProtocolVersion, Model: *name, ManifestDigest: digest,
		Family: cfg.ModelFamily, Renderer: cfg.Renderer, Parser: cfg.Parser,
		ContextLength: session.ContextLength(), MLXVersion: mlx.Version(), Ollama: ollamaVersion,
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
				generate(ctx, session, cfg, msg)
				c()
				mu.Lock()
				active, cancel = "", nil
				mu.Unlock()
			}()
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

func generate(ctx context.Context, session *mlxrunner.LLMTUISession, cfg model.ConfigV2, msg inbound) {
	fail := func(code string, err error) {
		writeJSON(outbound{Event: "error", ID: msg.ID, Code: code, Message: err.Error()})
	}
	var parser parsers.Parser
	tools := msg.Tools
	if cfg.Parser != "" {
		parser = parsers.ParserForName(cfg.Parser)
		if parser == nil {
			fail("unsupported_model", fmt.Errorf("unknown parser %q", cfg.Parser))
			return
		}
		var last *api.Message
		if len(msg.Messages) > 0 {
			last = &msg.Messages[len(msg.Messages)-1]
		}
		tools = parser.Init(msg.Tools, last, msg.Think)
	} else if len(msg.Tools) > 0 {
		fail("unsupported_tools", errors.New("this model has no built-in tool-call parser"))
		return
	}
	prompt, err := renderers.RenderWithRenderer(cfg.Renderer, msg.Messages, tools, msg.Think)
	if err != nil {
		fail("render_failed", err)
		return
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
	opts.Stop = msg.Options.Stop
	if v := msg.Options.Seed; v != nil {
		opts.Seed = *v
	}

	started := time.Now()
	var firstToken time.Duration
	var final mlxrunner.CompletionResponse
	parseFailed := false
	err = session.Complete(ctx, mlxrunner.CompletionRequest{Prompt: prompt, Options: opts}, func(r mlxrunner.CompletionResponse) {
		if r.Content != "" && firstToken == 0 {
			firstToken = time.Since(started)
		}
		if r.Done {
			final = r
		}
		if parseFailed {
			return
		}
		if parser == nil {
			if r.Content != "" {
				writeJSON(outbound{Event: "delta", ID: msg.ID, Kind: "text", Text: r.Content})
			}
			return
		}
		content, thinking, calls, perr := parser.Add(r.Content, r.Done)
		if perr != nil {
			parseFailed = true
			fail("malformed_tool_call", perr)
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
	})
	if parseFailed {
		return
	}
	reason := "stop"
	switch {
	case ctx.Err() != nil:
		reason = "cancelled"
	case err != nil:
		fail("generation_failed", err)
		return
	case final.DoneReason != 0:
		reason = "length"
	}
	memCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	mem, memErr := session.Memory(memCtx)
	out := outbound{
		Event: "done", ID: msg.ID, DoneReason: reason,
		PromptTokens: final.PromptEvalCount, CachedPromptTokens: final.PromptEvalCachedCount,
		CompletionTokens: final.EvalCount,
		PromptMillis:     float64(final.PromptEvalDuration) / float64(time.Millisecond),
		EvalMillis:       float64(final.EvalDuration) / float64(time.Millisecond),
		FirstTokenMillis: float64(firstToken) / float64(time.Millisecond),
	}
	if memErr == nil {
		out.Memory = &mem
	}
	writeJSON(out)
}
