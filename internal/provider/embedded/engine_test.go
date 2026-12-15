package embedded

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
)

func TestParseEngine(t *testing.T) {
	cases := []struct {
		in      string
		want    Engine
		wantErr bool
	}{
		{"", EngineLlamaCpp, false},
		{"llama.cpp", EngineLlamaCpp, false},
		{" MLX ", EngineMLX, false},
		{"mlx", EngineMLX, false},
		{"llamacpp", "", true},
		{"cuda", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseEngine(tc.in)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("ParseEngine(%q) = %q, %v", tc.in, got, err)
			}
		})
	}
}

// goldenLlamaFingerprint was computed by the same options at 0b94049, the
// last commit before engine selection existed. llama.cpp response-cache keys
// must not change because of the engine work.
const goldenLlamaFingerprint = "a8fd34c6e81a3d08b89dbedab881781caa16f57a481bf80a602706981777bb69"

func TestLlamaFingerprintUnchangedByEngineSelection(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the golden value hashes a Unix-style cleaned path")
	}
	base := Options{ModelPath: "/nonexistent/llmtui-golden/model.gguf", ContextSize: 4096, GPULayers: -1,
		Sampling: Sampling{TopK: 40, MinP: 0.05, Stop: []string{"END"}}}
	for _, engine := range []Engine{"", EngineLlamaCpp} {
		opts := base
		opts.Engine = engine
		if got := New("e", opts, fixedRuntime(&scriptedRuntime{})).RuntimeFingerprint(); got != goldenLlamaFingerprint {
			t.Fatalf("engine %q fingerprint = %s, want pre-engine golden %s", engine, got, goldenLlamaFingerprint)
		}
	}
}

// mlxFakeRuntime is a scripted runtime that also implements the optional
// MLX engine interfaces.
type mlxFakeRuntime struct {
	scriptedRuntime
	caps        RuntimeCapabilities
	fingerprint []string
}

func (r *mlxFakeRuntime) ModelCapabilities(Options) RuntimeCapabilities {
	return r.caps
}
func (r *mlxFakeRuntime) FingerprintFields(Options) []string { return r.fingerprint }

func mlxProvider(t *testing.T, rt *mlxFakeRuntime) (*Provider, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "gpt-oss-20b-MLX")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := Options{Engine: EngineMLX, ModelPath: dir, ContextSize: 4096}
	return New("local-mlx", opts, fixedRuntime(rt)), dir
}

func TestMLXHealthCheckNeedsDirectory(t *testing.T) {
	p, dir := mlxProvider(t, &mlxFakeRuntime{})
	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("directory: %v", err)
	}
	file := writeFakeModel(t, t.TempDir(), "model.gguf")
	p2 := New("local-mlx", Options{Engine: EngineMLX, ModelPath: file}, fixedRuntime(&mlxFakeRuntime{}))
	if err := p2.HealthCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "checkpoint directory") {
		t.Fatalf("file: %v", err)
	}
	// llama.cpp still refuses a directory exactly as before.
	p3 := New("embedded", Options{ModelPath: dir}, fixedRuntime(&scriptedRuntime{}))
	if err := p3.HealthCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "single .gguf model file is required") {
		t.Fatalf("llama directory: %v", err)
	}
}

func TestMLXListModelsDoesNotEnumerateGGUF(t *testing.T) {
	p, dir := mlxProvider(t, &mlxFakeRuntime{})
	writeFakeModel(t, filepath.Dir(dir), "sibling.gguf")
	models, err := p.ListModels(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != dir {
		t.Fatalf("models = %+v, %v", models, err)
	}
}

func TestMLXCapabilitiesAreTruthful(t *testing.T) {
	rt := &mlxFakeRuntime{}
	p, _ := mlxProvider(t, rt)
	caps := p.Capabilities()
	// The directory name says gpt-oss, but MLX must not claim Harmony or
	// any llama.cpp protocol machinery.
	if caps.HarmonyProtocol != provider.CapabilityUnsupported || caps.ReasoningContinuation != provider.CapabilityUnsupported {
		t.Fatalf("protocol caps = %+v", caps)
	}
	if caps.StructuredOutput != provider.CapabilityUnsupported || caps.NativeTools != provider.CapabilityUnsupported {
		t.Fatalf("caps = %+v", caps)
	}
	if caps.ReasoningEvents != provider.CapabilityUnknown {
		t.Fatalf("reasoning events = %v, want unknown until verified", caps.ReasoningEvents)
	}
	rt.caps.NativeTools = true
	if p.Capabilities().NativeTools != provider.CapabilitySupported {
		t.Fatal("verified tool pair must report native tools")
	}
}

func TestMLXChatRefusesUnsupportedFeatures(t *testing.T) {
	p, _ := mlxProvider(t, &mlxFakeRuntime{})
	msgs := []provider.Message{{Role: provider.RoleUser, Content: "hi"}}
	cases := []struct {
		name string
		req  provider.ChatRequest
		want string
	}{
		{"grammar", provider.ChatRequest{Messages: msgs, ResponseConstraint: &provider.ResponseConstraint{Grammar: "root ::= \"x\""}}, "structured"},
		{"reasoning effort", provider.ChatRequest{Messages: msgs, Reasoning: "high"}, "auto, on or off"},
		{"unverified tools", provider.ChatRequest{Messages: msgs, Tools: []provider.ToolSpec{{Name: "read_file"}}}, "does not support native tool calls"},
		{"images", provider.ChatRequest{Messages: []provider.Message{{Role: provider.RoleUser, Content: "x", Images: []provider.Image{{Data: []byte{1}}}}}}, "image input"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Chat(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMLXChatStreamsAndReportsEstimatedUsage(t *testing.T) {
	rt := &mlxFakeRuntime{caps: RuntimeCapabilities{NativeTools: true}}
	rt.genPieces = []string{"Hel", "lo"}
	rt.genResult = GenResult{PromptTokens: 10, CompletionTokens: 2, CompletionEstimated: true}
	p, _ := mlxProvider(t, rt)
	events, err := p.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
		Tools:    []provider.ToolSpec{{Name: "read_file"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var done *provider.ChatEvent
	for _, ev := range drain(events) {
		switch ev.Type {
		case provider.EventDelta:
			text.WriteString(ev.Delta)
		case provider.EventDone:
			ev := ev
			done = &ev
		case provider.EventError:
			t.Fatalf("error event: %v", ev.Err)
		}
	}
	if text.String() != "Hello" || done == nil || done.Usage == nil || !done.Usage.Estimated {
		t.Fatalf("text %q done %+v", text.String(), done)
	}
}

func TestMLXFingerprintIsEngineSpecific(t *testing.T) {
	rt := &mlxFakeRuntime{fingerprint: []string{"mlx", "sha256:one", "qwen3-vl-instruct", "qwen3", "sums"}}
	p, dir := mlxProvider(t, rt)
	mlxFP := p.RuntimeFingerprint()
	llama := New("local-mlx", Options{ModelPath: dir, ContextSize: 4096}, fixedRuntime(&scriptedRuntime{}))
	if mlxFP == llama.RuntimeFingerprint() {
		t.Fatal("MLX and llama.cpp responses for the same path must not share a cache key")
	}
	rt.fingerprint[1] = "sha256:two"
	if p.RuntimeFingerprint() == mlxFP {
		t.Fatal("a different imported content digest must change the fingerprint")
	}
}

func TestMLXSwitchRequiresDirectory(t *testing.T) {
	rt := &mlxFakeRuntime{}
	p, _ := mlxProvider(t, rt)
	file := writeFakeModel(t, t.TempDir(), "model.gguf")
	events, err := p.Chat(context.Background(), provider.ChatRequest{Model: file, Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for _, ev := range drain(events) {
		if ev.Type == provider.EventError {
			gotErr = ev.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "not an MLX checkpoint directory") {
		t.Fatalf("switch to file: %v", gotErr)
	}
}

func TestContextNoteNamesEngine(t *testing.T) {
	p, _ := mlxProvider(t, &mlxFakeRuntime{})
	capacity, _ := p.ProbeContextCapacity(context.Background(), "")
	if !strings.Contains(capacity.Note, "MLX") {
		t.Fatalf("note = %q", capacity.Note)
	}
	llama := New("embedded", Options{ModelPath: "/x.gguf"}, fixedRuntime(&scriptedRuntime{}))
	capacity, _ = llama.ProbeContextCapacity(context.Background(), "")
	if capacity.Note != "in-process llama.cpp single-sequence context" {
		t.Fatalf("llama note changed: %q", capacity.Note)
	}
}
