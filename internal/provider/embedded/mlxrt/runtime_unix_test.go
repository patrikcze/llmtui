//go:build !windows

// The MLX engine runs only on darwin/arm64. These tests exercise the client
// on every Unix-like platform with a fake worker; they assume Unix paths,
// file modes and symlinks, so they do not build on Windows.

package mlxrt

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/embedded"
)

const fakeModeEnv = "MLXRT_FAKE_WORKER"

// TestMain turns the test binary into a fake llmtui-mlx-worker when the
// fake-mode variable is set, so lifecycle tests run real processes and real
// pipes without MLX.
func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeModeEnv); mode != "" {
		os.Exit(fakeWorker(mode))
	}
	os.Exit(m.Run())
}

func fakeWorker(mode string) int {
	out := json.NewEncoder(os.Stdout)
	switch mode {
	case "import":
		fmt.Fprintln(os.Stderr, "importing tensors")
		_ = out.Encode(map[string]any{"event": "imported", "protocol": ProtocolVersion, "ollama": "v0.40.22", "name": "x", "manifest_digest": "sha256:fake",
			"renderer": "qwen3-vl-instruct", "parser": "qwen3", "tool_support": true, "thinking_support": false, "normalized": []string{"quantization.mode"}})
		return 0
	case "importfail":
		fmt.Fprintln(os.Stderr, "unsupported architecture FooForCausalLM")
		return 1
	case "noready":
		_, _ = bufio.NewReader(os.Stdin).ReadString(0)
		return 0
	case "badprotocol":
		_ = out.Encode(map[string]any{"event": "ready", "protocol": 99, "manifest_digest": "sha256:fake"})
		_, _ = bufio.NewReader(os.Stdin).ReadString(0)
		return 0
	case "nometal":
		_ = out.Encode(map[string]any{"event": "ready", "protocol": ProtocolVersion, "manifest_digest": "sha256:fake", "metal": false, "gpu": false})
		_, _ = bufio.NewReader(os.Stdin).ReadString(0)
		return 0
	case "v2":
		_ = out.Encode(map[string]any{"event": "ready", "protocol": 2, "manifest_digest": "sha256:fake", "context_length": 32768, "renderer": "qwen3-vl-instruct", "parser": "qwen3", "mlx_version": "0.32.5-test", "ollama": "v0.40.22"})
	default:
		_ = out.Encode(map[string]any{"event": "ready", "protocol": ProtocolVersion, "manifest_digest": "sha256:fake", "context_length": 32768, "renderer": "qwen3-vl-instruct", "parser": "qwen3", "mlx_version": "0.32.5-test", "ollama": "v0.40.22", "variant": "metal_v4", "gpu": true, "metal": true, "device": "metal"})
	}
	cancels := make(chan string, 8)
	lines := make(chan []byte)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- append([]byte(nil), sc.Bytes()...)
		}
		close(lines)
	}()
	var lastActive, lastPeak int64
	for line := range lines {
		var req struct {
			Op       string        `json:"op"`
			ID       string        `json:"id"`
			Messages []wireMessage `json:"messages"`
			Isolated bool          `json:"isolated"`
			Options  wireOptions   `json:"options"`
		}
		_ = json.Unmarshal(line, &req)
		if req.Op == "cancel" {
			cancels <- req.ID
			continue
		}
		if req.Op == "clear_cache" {
			// Real mlx.ClearCache() releases only allocator free-list cache; active stays unchanged.
			_ = out.Encode(map[string]any{"event": "cache_cleared", "id": req.ID, "memory": map[string]int64{"active": lastActive, "peak": lastPeak, "cache": 0}})
			continue
		}
		last := req.Messages[len(req.Messages)-1].Content
		cached := 4
		switch last {
		case "crash":
			fmt.Fprintln(os.Stderr, "panic: simulated MLX failure")
			return 3
		case "oomcrash":
			fmt.Fprintln(os.Stderr, "Metal error: kIOGPUCommandBufferCallbackErrorOutOfMemory")
			return 3
		case "oomerr":
			_ = out.Encode(map[string]any{"event": "error", "id": req.ID, "code": "generation_failed", "message": "out of memory allocating KV cache"})
		case "highmem":
			lastActive, lastPeak = 21<<30, 22<<30
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": "ok"})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 10, "completion_tokens": 1,
				"memory": map[string]int64{"active": lastActive, "peak": lastPeak, "cache": 1 << 30}})
		case "reclaimable":
			lastActive, lastPeak = 4<<30, 26<<30
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": "ok"})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 10, "completion_tokens": 1,
				"memory": map[string]int64{"active": lastActive, "peak": lastPeak, "cache": 22 << 30}})
		case "iso":
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": fmt.Sprintf("iso=%t", req.Isolated)})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 10, "completion_tokens": 1, "cached_prompt_tokens": 0})
		case "critmem":
			lastActive, lastPeak = 26<<30, 27<<30
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": "ok"})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 10, "completion_tokens": 1,
				"memory": map[string]int64{"active": lastActive, "peak": lastPeak, "cache": 1 << 30}})
		case "tool":
			_ = out.Encode(map[string]any{"event": "tool_call", "id": req.ID, "call": map[string]any{"function": map[string]any{"index": 0, "name": "get_weather", "arguments": map[string]any{"city": "Prague"}}}})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 20, "completion_tokens": 9, "cached_prompt_tokens": cached})
		case "unreadable":
			_ = out.Encode(map[string]any{"event": "tool_call", "id": req.ID, "call": map[string]any{"function": map[string]any{"name": ""}}})
			for l := range lines {
				var c struct{ Op, ID string }
				_ = json.Unmarshal(l, &c)
				if c.Op == "cancel" && c.ID == req.ID {
					_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "cancelled", "prompt_tokens": 5})
					break
				}
			}
		case "malformed":
			_ = out.Encode(map[string]any{"event": "error", "id": req.ID, "code": "malformed_tool_call", "message": "failed to parse JSON"})
		case "slow":
			for {
				_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": "x"})
				select {
				case id := <-cancels:
					if id == req.ID {
						_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "cancelled", "prompt_tokens": 5})
						goto next
					}
				case l, ok := <-lines:
					if !ok {
						return 0
					}
					var c struct{ Op, ID string }
					_ = json.Unmarshal(l, &c)
					if c.Op == "cancel" && c.ID == req.ID {
						_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "cancelled", "prompt_tokens": 5})
						goto next
					}
				case <-time.After(2 * time.Millisecond):
				}
			}
		case "ignorecancel":
			for i := 0; i < 1000; i++ {
				time.Sleep(5 * time.Millisecond)
			}
		default:
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "reasoning", "text": "thinking"})
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": "Hello"})
			_ = out.Encode(map[string]any{"event": "delta", "id": req.ID, "kind": "text", "text": fmt.Sprintf(" ctx=%d", req.Options.ContextLimit)})
			_ = out.Encode(map[string]any{"event": "done", "id": req.ID, "done_reason": "stop", "usage_known": true, "prompt_tokens": 12, "completion_tokens": 3, "cached_prompt_tokens": cached,
				"memory": map[string]int64{"active": 2 << 30, "peak": 3 << 30, "cache": 1 << 20}})
		}
	next:
	}
	return 0
}

type fixture struct {
	opts    embedded.Options
	source  string
	runtime string
}

// newFixture builds a verified runtime directory, a source checkpoint and
// a matching import record, and points the worker command at the fake.
func newFixture(t *testing.T, mode string) fixture {
	t.Helper()
	oldCmd, oldSupported, oldSysMem, oldNow := workerCommand, supportedPlatform, readSystemMemory, nowFunc
	t.Cleanup(func() {
		workerCommand, supportedPlatform, readSystemMemory, nowFunc = oldCmd, oldSupported, oldSysMem, oldNow
	})
	supportedPlatform = func() bool { return true }
	readSystemMemory = func() systemMemorySnapshot {
		return systemMemorySnapshot{TotalBytes: 32 << 30, PressureLevel: vmPressureNormal}
	}
	nowFunc = time.Now
	workerCommand = func(dir string, args ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = []string{fakeModeEnv + "=" + mode}
		return cmd
	}

	root := t.TempDir()
	rt := filepath.Join(root, "runtime")
	store := filepath.Join(root, "store")
	source := filepath.Join(root, "model")
	for _, d := range []string{filepath.Join(rt, "lib"), store, source} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(rt, WorkerName), "fake worker")
	write(filepath.Join(rt, "lib", "libmlxc.dylib"), "fake lib")
	writeSums(t, rt)
	write(filepath.Join(source, "config.json"), `{"architectures":["Qwen3ForCausalLM"],"max_position_embeddings":32768}`)
	write(filepath.Join(source, "model.safetensors"), "weights")

	sums, err := VerifyRuntime(rt)
	if err != nil {
		t.Fatal(err)
	}
	files, err := SnapshotSource(source)
	if err != nil {
		t.Fatal(err)
	}
	side := Sidecar{Version: SidecarVersion, Name: ImportName(source), Source: source, Files: files,
		ManifestDigest: "sha256:fake", Renderer: "qwen3-vl-instruct", Parser: "qwen3", Architecture: "Qwen3ForCausalLM",
		ContextLength: 32768, ToolSupport: true, Thinking: false, OllamaVersion: "v0.40.22", ProtocolVersion: ProtocolVersion, WorkerSums: sums}
	if err := WriteSidecar(store, side); err != nil {
		t.Fatal(err)
	}
	return fixture{
		opts:    embedded.Options{Engine: embedded.EngineMLX, ModelPath: source, ContextSize: 4096, MLX: embedded.MLXOptions{RuntimeDir: rt, StoreDir: store}},
		source:  source,
		runtime: rt,
	}
}

func writeSums(t *testing.T, dir string) {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == SumsName {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintf(&b, "%s  ./%s\n", hex.EncodeToString(sum[:]), rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SumsName), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func userMessage(text string) embedded.GenRequest {
	return embedded.GenRequest{Messages: []provider.Message{{Role: provider.RoleUser, Content: text}}, Temperature: 0, MaxTokens: 64}
}

func loaded(t *testing.T, mode string) (*Runtime, fixture) {
	t.Helper()
	f := newFixture(t, mode)
	r := New().(*Runtime)
	t.Cleanup(func() { _ = r.Close() })
	meta, err := r.Load(context.Background(), f.opts, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if meta.NCtxTrain != 32768 || meta.ContextSize != 4096 || meta.Architecture != "Qwen3ForCausalLM" {
		t.Fatalf("unexpected meta %+v", meta)
	}
	return r, f
}

func TestGenerateStreamsTextReasoningAndUsage(t *testing.T) {
	r, _ := loaded(t, "normal")
	var text, reasoning strings.Builder
	res, err := r.Generate(context.Background(), userMessage("hi"), func(d embedded.GenDelta) {
		if d.Kind == embedded.DeltaReasoning {
			reasoning.WriteString(d.Text)
		} else {
			text.WriteString(d.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello ctx=4096" || reasoning.String() != "thinking" {
		t.Fatalf("text %q reasoning %q", text.String(), reasoning.String())
	}
	if res.PromptTokens != 12 || res.CompletionTokens != 3 || !res.CachedPromptKnown || res.CachedPromptTokens != 4 || res.Truncated {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestGenerateMapsToolCalls(t *testing.T) {
	r, _ := loaded(t, "normal")
	res, err := r.Generate(context.Background(), userMessage("tool"), func(embedded.GenDelta) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("calls = %+v", res.ToolCalls)
	}
	c := res.ToolCalls[0]
	// The worker sent no ID, so none is invented: the TUI assigns
	// session-unique IDs to calls without one.
	if c.Name != "get_weather" || c.Arguments != `{"city":"Prague"}` || c.ID != "" {
		t.Fatalf("call = %+v", c)
	}
}

func TestGenerateReportsMalformedToolCall(t *testing.T) {
	r, _ := loaded(t, "normal")
	_, err := r.Generate(context.Background(), userMessage("malformed"), func(embedded.GenDelta) {})
	var malformed *embedded.MalformedToolCallError
	if !errors.As(err, &malformed) {
		t.Fatalf("err = %v, want MalformedToolCallError", err)
	}
	// The engine stays usable after a malformed call.
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("generate after malformed: %v", err)
	}
}

func TestCancelThenReuse(t *testing.T) {
	r, _ := loaded(t, "normal")
	ctx, cancel := context.WithCancel(context.Background())
	deltas := 0
	_, err := r.Generate(ctx, userMessage("slow"), func(embedded.GenDelta) {
		deltas++
		if deltas == 3 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var text strings.Builder
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(d embedded.GenDelta) {
		if d.Kind == embedded.DeltaText {
			text.WriteString(d.Text)
		}
	}); err != nil || text.String() != "Hello ctx=4096" {
		t.Fatalf("second generation: %q, %v", text.String(), err)
	}
}

func TestUnresponsiveCancelKillsWorker(t *testing.T) {
	old := cancelTimeout
	cancelTimeout = 100 * time.Millisecond
	t.Cleanup(func() { cancelTimeout = old })
	r, _ := loaded(t, "normal")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := r.Generate(ctx, userMessage("ignorecancel"), func(embedded.GenDelta) {})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if r.proc.alive() {
		t.Fatal("worker that ignored cancel is still running")
	}
	// The next request restarts it.
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("generate after kill: %v", err)
	}
}

func TestWorkerCrashIsReportedAndRestarted(t *testing.T) {
	r, _ := loaded(t, "normal")
	_, err := r.Generate(context.Background(), userMessage("crash"), func(embedded.GenDelta) {})
	if err == nil || !strings.Contains(err.Error(), "exited unexpectedly") || !strings.Contains(err.Error(), "simulated MLX failure") {
		t.Fatalf("err = %v", err)
	}
	var progress []string
	req := userMessage("hi")
	req.Progress = func(s string) { progress = append(progress, s) }
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("generate after crash: %v", err)
	}
	if len(progress) == 0 || !strings.Contains(progress[0], "restarting") {
		t.Fatalf("progress = %v", progress)
	}
}

func TestCloseStopsWorker(t *testing.T) {
	r, _ := loaded(t, "normal")
	proc := r.proc
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if proc.alive() {
		t.Fatal("worker still running after Close")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestLoadFailures(t *testing.T) {
	t.Run("ready timeout", func(t *testing.T) {
		old := readyTimeout
		readyTimeout = 100 * time.Millisecond
		t.Cleanup(func() { readyTimeout = old })
		f := newFixture(t, "noready")
		_, err := New().Load(context.Background(), f.opts, nil)
		if err == nil || !strings.Contains(err.Error(), "did not become ready") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("load cancellation", func(t *testing.T) {
		f := newFixture(t, "noready")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := New().Load(ctx, f.opts, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("protocol mismatch", func(t *testing.T) {
		f := newFixture(t, "badprotocol")
		_, err := New().Load(context.Background(), f.opts, nil)
		if err == nil || !strings.Contains(err.Error(), "protocol 99") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("tampered runtime", func(t *testing.T) {
		f := newFixture(t, "normal")
		if err := os.WriteFile(filepath.Join(f.runtime, "lib", "libmlxc.dylib"), []byte("evil"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := New().Load(context.Background(), f.opts, nil)
		if err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("worker rebuilt after import", func(t *testing.T) {
		f := newFixture(t, "normal")
		if err := os.WriteFile(filepath.Join(f.runtime, WorkerName), []byte("rebuilt"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeSums(t, f.runtime)
		_, err := New().Load(context.Background(), f.opts, nil)
		if err == nil || !strings.Contains(err.Error(), "different worker build") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unsupported platform", func(t *testing.T) {
		f := newFixture(t, "normal")
		supportedPlatform = func() bool { return false }
		if _, err := New().Load(context.Background(), f.opts, nil); !errors.Is(err, ErrUnsupportedPlatform) {
			t.Fatalf("Load err = %v", err)
		}
		if err := New().Probe(f.opts); !errors.Is(err, ErrUnsupportedPlatform) {
			t.Fatalf("Probe err = %v", err)
		}
	})
}

func TestProbeImportState(t *testing.T) {
	f := newFixture(t, "normal")
	if err := New().Probe(f.opts); err != nil {
		t.Fatalf("fresh import: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.source, "tokenizer.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Probe(f.opts); !errors.Is(err, ErrStale) || !strings.Contains(err.Error(), "llmtui mlx import") {
		t.Fatalf("stale import: %v", err)
	}
	other := f.opts
	other.ModelPath = t.TempDir()
	if err := New().Probe(other); !errors.Is(err, ErrNotImported) {
		t.Fatalf("missing import: %v", err)
	}
}

func TestVerifyRuntimeRejects(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, dir string)
		wantErr string
	}{
		{"unlisted file", func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "lib", "libmlx_extra.dylib"), []byte("x"), 0o600)
		}, "unlisted file"},
		{"symlink", func(t *testing.T, dir string) {
			_ = os.Symlink("/usr/lib/libSystem.B.dylib", filepath.Join(dir, "lib", "link.dylib"))
		}, "symlink"},
		{"missing listed file", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, "lib", "libmlxc.dylib"))
		}, "missing"},
		{"path traversal", func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, SumsName), []byte(strings.Repeat("a", 64)+"  ./../outside\n"), 0o600)
		}, "outside the runtime"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "normal")
			tc.mutate(t, f.runtime)
			if _, err := VerifyRuntime(f.runtime); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestBuildRequest(t *testing.T) {
	opts := embedded.Options{Sampling: embedded.Sampling{TopK: 20, MinP: 0.05, Seed: 7, Stop: []string{"END"}}}
	req := embedded.GenRequest{
		Messages: []provider.Message{
			{Role: provider.RoleUser, Content: "weather?"},
			{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: "c1", Name: "get_weather", Arguments: `{"city":"Prague"}`}}},
			{Role: provider.RoleTool, ToolCallID: "c1", ToolName: "get_weather", Content: "3C"},
		},
		Tools:       []provider.ToolSpec{{Name: "get_weather", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Reasoning:   "off",
		Temperature: 0.2,
		MaxTokens:   99,
	}
	w, err := buildRequest("g1", opts, 2048, req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(w)
	for _, want := range []string{`"think":false`, `"top_k":20`, `"seed":7`, `"stop":["END"]`, `"num_predict":99`, `"context_limit":2048`,
		`"arguments":{"city":"Prague"}`, `"tool_call_id":"c1"`, `"tool_name":"get_weather"`, `"parameters":{"type":"object"}`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("request %s lacks %s", data, want)
		}
	}
	req.Reasoning = "auto"
	w, _ = buildRequest("g2", opts, 2048, req)
	if w.Think != nil {
		t.Fatal("auto reasoning must leave think unset")
	}
	req.Messages[0].Images = []provider.Image{{Data: []byte{1}}}
	if _, err := buildRequest("g3", opts, 2048, req); err == nil {
		t.Fatal("images must be refused")
	}
	req.Messages[0].Images = nil
	req.Messages[1].ToolCalls[0].Arguments = "{not json"
	if _, err := buildRequest("g4", opts, 2048, req); err == nil {
		t.Fatal("invalid tool arguments must be refused")
	}
}

func TestGenerateRefusesGrammar(t *testing.T) {
	r, _ := loaded(t, "normal")
	req := userMessage("hi")
	req.Grammar = "root ::= \"x\""
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err == nil || !strings.Contains(err.Error(), "GBNF") {
		t.Fatalf("err = %v", err)
	}
}

func TestEffectiveContext(t *testing.T) {
	for _, tc := range []struct{ configured, max, want int }{
		{0, 262144, 8192}, {0, 4096, 4096}, {65536, 262144, 65536}, {300000, 262144, 262144}, {4096, 0, 4096}, {0, 0, 8192},
	} {
		if got := effectiveContext(tc.configured, tc.max); got != tc.want {
			t.Errorf("effectiveContext(%d, %d) = %d, want %d", tc.configured, tc.max, got, tc.want)
		}
	}
}

func TestCapabilitiesAndFingerprint(t *testing.T) {
	f := newFixture(t, "normal")
	r := New().(*Runtime)
	caps := r.ModelCapabilities(f.opts)
	if !caps.NativeTools || caps.Reasoning || caps.StructuredOutput || caps.Vision || caps.ContextWindow != 32768 {
		t.Fatalf("caps = %+v", caps)
	}
	fp := r.FingerprintFields(f.opts)
	if len(fp) != 5 || fp[0] != "mlx" || fp[1] != "sha256:fake" {
		t.Fatalf("fingerprint fields = %v", fp)
	}
	// An unverified renderer/parser pair falls back to prompt-based tools.
	side, _ := ReadSidecar(f.opts.MLX.StoreDir, f.source)
	side.Renderer = "qwen3-coder"
	if err := WriteSidecar(f.opts.MLX.StoreDir, side); err != nil {
		t.Fatal(err)
	}
	if New().(*Runtime).ModelCapabilities(f.opts).NativeTools {
		t.Fatal("unverified tool pair must not report native tools")
	}
	// The record is cached briefly, so per-frame lookups do no file I/O.
	if !r.ModelCapabilities(f.opts).NativeTools {
		t.Fatal("a cached record should be reused within its TTL")
	}
}

func TestImportWritesSidecarAndKeepsSourceUnchanged(t *testing.T) {
	f := newFixture(t, "import")
	store := t.TempDir()
	before, _ := SnapshotSource(f.source)
	var progress strings.Builder
	res, err := Import(context.Background(), ImportOptions{Source: f.source, RuntimeDir: f.runtime, StoreDir: store, Renderer: "qwen3-vl-instruct", Progress: &progress})
	if err != nil {
		t.Fatal(err)
	}
	if res.ManifestDigest != "sha256:fake" || res.Architecture != "Qwen3ForCausalLM" || res.ContextLength != 32768 || !NativeToolsVerified(res) {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(progress.String(), "importing tensors") {
		t.Fatalf("progress = %q", progress.String())
	}
	after, _ := SnapshotSource(f.source)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("import changed the source directory")
	}
	side, err := ReadSidecar(store, f.source)
	if err != nil || side.Name != ImportName(f.source) {
		t.Fatalf("sidecar = %+v, %v", side, err)
	}
	info, err := os.Stat(filepath.Join(store, importsDir, side.Name+".json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("sidecar mode = %v, %v", info, err)
	}
}

func TestImportFailureReportsWorkerDiagnostics(t *testing.T) {
	f := newFixture(t, "importfail")
	_, err := Import(context.Background(), ImportOptions{Source: f.source, RuntimeDir: f.runtime, StoreDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
		t.Fatalf("err = %v", err)
	}
}

func TestImportRefusesNonDirectory(t *testing.T) {
	f := newFixture(t, "import")
	_, err := Import(context.Background(), ImportOptions{Source: filepath.Join(f.source, "config.json"), RuntimeDir: f.runtime, StoreDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnreadableToolCallCancelsWorkerGeneration(t *testing.T) {
	r, _ := loaded(t, "normal")
	_, err := r.Generate(context.Background(), userMessage("unreadable"), func(embedded.GenDelta) {})
	var malformed *embedded.MalformedToolCallError
	if !errors.As(err, &malformed) {
		t.Fatalf("err = %v, want MalformedToolCallError", err)
	}
	// The worker was told to stop, so it is free for the next request.
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("next request: %v", err)
	}
}

func TestMemoryPressureWarnsAndUpdatesDiagnostics(t *testing.T) {
	r, _ := loaded(t, "normal")
	var progress []string
	req := userMessage("highmem")
	req.Progress = func(s string) { progress = append(progress, s) }
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(progress) == 0 || !strings.Contains(progress[0], "MLX memory high") {
		t.Fatalf("progress = %v, want high memory warning", progress)
	}
	if r.proc == nil || !r.proc.alive() {
		t.Fatal("warn-level memory pressure must keep the worker alive")
	}
	diag := r.NativeDiagnostics()
	if !diag.Loaded || diag.Engine != embedded.EngineMLX || diag.MLXVersion != "0.32.5-test" || diag.OllamaVersion != "v0.40.22" {
		t.Fatalf("diag = %+v", diag)
	}
	if diag.ActiveMemoryBytes != 21<<30 || diag.PeakMemoryBytes != 22<<30 || diag.CacheMemoryBytes != 0 {
		t.Fatalf("diag memory = %+v (want cache cleared to 0)", diag)
	}
	if !strings.Contains(diag.MemoryPressureNote, "MLX memory high") {
		t.Fatalf("diag pressure note = %q", diag.MemoryPressureNote)
	}
}

func TestMemoryPressureRecyclesWorkerAndRestartsNextTurn(t *testing.T) {
	r, _ := loaded(t, "normal")
	firstProc := r.proc
	var progress []string
	req := userMessage("critmem")
	req.Progress = func(s string) { progress = append(progress, s) }
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(progress) == 0 || !strings.Contains(progress[0], "stopping MLX worker") {
		t.Fatalf("progress = %v, want recycle warning", progress)
	}
	if firstProc.alive() || r.proc != nil {
		t.Fatal("critical memory pressure must stop the worker immediately")
	}
	diag := r.NativeDiagnostics()
	if diag.Loaded || !strings.Contains(diag.MemoryPressureNote, "stopping MLX worker") {
		t.Fatalf("diag after recycle = %+v", diag)
	}

	// Next turn transparently restarts a fresh worker and succeeds.
	var restartProgress []string
	next := userMessage("hi")
	next.Progress = func(s string) { restartProgress = append(restartProgress, s) }
	if _, err := r.Generate(context.Background(), next, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("Generate after recycle: %v", err)
	}
	if len(restartProgress) == 0 || !strings.Contains(restartProgress[0], "restarting MLX worker") {
		t.Fatalf("restartProgress = %v", restartProgress)
	}
	if !r.NativeDiagnostics().Loaded || r.NativeDiagnostics().MemoryPressureNote != "" {
		t.Fatalf("diag after restart = %+v", r.NativeDiagnostics())
	}
}

func TestCriticalOSMemoryPressureWarnsAndRecycles(t *testing.T) {
	r, _ := loaded(t, "normal")
	readSystemMemory = func() systemMemorySnapshot {
		return systemMemorySnapshot{TotalBytes: 32 << 30, PressureLevel: vmPressureCritical}
	}
	var progress []string
	req := userMessage("hi")
	req.Progress = func(s string) { progress = append(progress, s) }
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	joined := strings.Join(progress, "\n")
	if !strings.Contains(joined, "will reclaim GPU memory") || !strings.Contains(joined, "stopping MLX worker") {
		t.Fatalf("progress = %q", joined)
	}
	if r.proc != nil {
		t.Fatal("worker should be stopped after critical OS pressure")
	}
}

func TestOOMFailuresIncludeActionableHint(t *testing.T) {
	t.Run("worker crash", func(t *testing.T) {
		r, _ := loaded(t, "normal")
		_, err := r.Generate(context.Background(), userMessage("oomcrash"), func(embedded.GenDelta) {})
		if err == nil || !strings.Contains(err.Error(), "smaller context_size") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("worker error event", func(t *testing.T) {
		r, _ := loaded(t, "normal")
		_, err := r.Generate(context.Background(), userMessage("oomerr"), func(embedded.GenDelta) {})
		if err == nil || !strings.Contains(err.Error(), "smaller context_size") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestSustainedOSCriticalPressureUsesCooldownAndRecovers(t *testing.T) {
	r, _ := loaded(t, "normal")
	clock := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return clock }
	readSystemMemory = func() systemMemorySnapshot {
		return systemMemorySnapshot{TotalBytes: 32 << 30, PressureLevel: vmPressureCritical}
	}

	// First turn under OS-wide critical pressure recycles the worker.
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if r.proc != nil {
		t.Fatal("turn 1 should recycle under OS critical pressure")
	}

	// Second turn 10s later (within cooldown) restarts once and stays warm
	// instead of oscillating in a kill/reload loop.
	clock = clock.Add(10 * time.Second)
	var progress []string
	req := userMessage("hi")
	req.Progress = func(s string) { progress = append(progress, s) }
	if _, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if r.proc == nil || !r.proc.alive() {
		t.Fatal("turn 2 within cooldown must keep freshly restarted worker warm")
	}
	if !strings.Contains(strings.Join(progress, "\n"), "avoid reload thrashing") {
		t.Fatalf("progress = %v, want cooldown note", progress)
	}

	// Even during OS cooldown, self-critical MLX allocation (>=80% RAM) MUST
	// still recycle immediately.
	if _, err := r.Generate(context.Background(), userMessage("critmem"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("turn 3 self-critical: %v", err)
	}
	if r.proc != nil {
		t.Fatal("self-critical MLX allocation must never be suppressed by OS cooldown")
	}

	// Once OS pressure drops to normal, cooldown resets so a future critical
	// spike recycles normally again.
	readSystemMemory = func() systemMemorySnapshot {
		return systemMemorySnapshot{TotalBytes: 32 << 30, PressureLevel: vmPressureNormal}
	}
	if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("turn 4 normal: %v", err)
	}
	if !r.lastOSCriticalRecycle.IsZero() {
		t.Fatal("cooldown should reset after OS pressure normalizes")
	}
}

func TestClearAllocatorCacheAvoidsUnnecessaryRecycle(t *testing.T) {
	r, _ := loaded(t, "normal")
	firstProc := r.proc
	// Active 4 GiB + Cache 22 GiB = 26 GiB (>=80% of 32 GiB), but clear_cache
	// drops Cache to 0 leaving only 4 GiB active, so no recycle is needed.
	if _, err := r.Generate(context.Background(), userMessage("reclaimable"), func(embedded.GenDelta) {}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if r.proc != firstProc || !firstProc.alive() {
		t.Fatal("reclaiming allocator cache should have kept the worker alive")
	}
	diag := r.NativeDiagnostics()
	if diag.CacheMemoryBytes != 0 || diag.MemoryPressureNote != "" {
		t.Fatalf("diag after cache clear = %+v", diag)
	}
}

func TestIsolatedRequestForwardedAndRefusedOnProtocolV2(t *testing.T) {
	t.Run("protocol v3 forwards isolated flag", func(t *testing.T) {
		r, _ := loaded(t, "normal")
		req := userMessage("iso")
		req.Isolated = true
		var text strings.Builder
		if _, err := r.Generate(context.Background(), req, func(d embedded.GenDelta) {
			if d.Kind == embedded.DeltaText {
				text.WriteString(d.Text)
			}
		}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if text.String() != "iso=true" {
			t.Fatalf("text = %q, want iso=true", text.String())
		}
	})

	t.Run("protocol v2 refuses isolated requests loudly", func(t *testing.T) {
		r, _ := loaded(t, "v2")
		req := userMessage("iso")
		req.Isolated = true
		_, err := r.Generate(context.Background(), req, func(embedded.GenDelta) {})
		if err == nil || !strings.Contains(err.Error(), "require worker protocol 3") {
			t.Fatalf("err = %v, want protocol 3 requirement error", err)
		}
		// Non-isolated turns still work on protocol v2.
		if _, err := r.Generate(context.Background(), userMessage("hi"), func(embedded.GenDelta) {}); err != nil {
			t.Fatalf("non-isolated v2 request failed: %v", err)
		}
	})
}

func TestLoadRefusesProtocolV3WithoutMetalConfirmation(t *testing.T) {
	f := newFixture(t, "nometal")
	_, err := New().Load(context.Background(), f.opts, nil)
	if err == nil || !strings.Contains(err.Error(), "Metal GPU") {
		t.Fatalf("err = %v, want Metal confirmation error", err)
	}
}

func TestNativeToolsVerifiedModelSpecificity(t *testing.T) {
	base := Sidecar{
		Architecture:    "Qwen3ForCausalLM",
		Renderer:        "qwen3-vl-instruct",
		Parser:          "qwen3",
		ToolSupport:     true,
		Thinking:        false,
		OllamaVersion:   "v0.40.22",
		ProtocolVersion: ProtocolVersion,
	}
	if !NativeToolsVerified(base) {
		t.Fatal("verified Qwen3 Instruct profile must return true")
	}
	legacy := base
	legacy.OllamaVersion = ""
	legacy.ProtocolVersion = 0
	if !NativeToolsVerified(legacy) {
		t.Fatal("legacy v1 sidecar for verified Qwen3 Instruct must remain accepted")
	}

	rejectCases := []struct {
		name   string
		mutate func(*Sidecar)
	}{
		{"different architecture", func(s *Sidecar) { s.Architecture = "LlamaForCausalLM" }},
		{"thinking checkpoint", func(s *Sidecar) { s.Thinking = true }},
		{"different renderer", func(s *Sidecar) { s.Renderer = "qwen3-coder" }},
		{"different parser", func(s *Sidecar) { s.Parser = "gemma4" }},
		{"upgraded ollama version", func(s *Sidecar) { s.OllamaVersion = "v0.41.0" }},
		{"tool_support false", func(s *Sidecar) { s.ToolSupport = false }},
		{"v3 sidecar missing ollama version", func(s *Sidecar) { s.OllamaVersion = "" }},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.mutate(&s)
			if NativeToolsVerified(s) {
				t.Fatalf("%s unexpectedly reported NativeToolsVerified=true", tc.name)
			}
		})
	}
}
