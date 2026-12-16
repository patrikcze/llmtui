package embedded

import (
	"fmt"
	"strings"

	"github.com/patrikcze/llmtui/internal/provider"
)

// Engine selects the native inference engine behind an embedded provider.
// The zero value is llama.cpp, so every configuration written before engines
// existed keeps its behavior.
type Engine string

const (
	// EngineLlamaCpp loads a GGUF file in-process through llama.cpp.
	EngineLlamaCpp Engine = "llama.cpp"
	// EngineMLX runs an imported MLX checkpoint in llmtui's managed worker
	// process (internal/provider/embedded/mlxrt).
	EngineMLX Engine = "mlx"
)

// ParseEngine validates a configured engine. Empty selects llama.cpp.
func ParseEngine(value string) (Engine, error) {
	switch Engine(strings.ToLower(strings.TrimSpace(value))) {
	case "", EngineLlamaCpp:
		return EngineLlamaCpp, nil
	case EngineMLX:
		return EngineMLX, nil
	default:
		return "", fmt.Errorf("unsupported embedded engine %q (supported: llama.cpp, mlx)", value)
	}
}

// IsMLX reports whether opts select the MLX engine.
func (o Options) IsMLX() bool { return o.Engine == EngineMLX }

// MLXOptions configures the managed MLX worker. Both directories are
// absolute after the factory resolves defaults.
type MLXOptions struct {
	RuntimeDir string
	StoreDir   string
}

// fingerprintContributor is implemented by runtimes whose generated output
// depends on identity the shared option hash cannot see (for MLX: the
// imported content digest, the worker build and its native libraries). Its
// fields are hashed only for non-default engines, so llama.cpp fingerprints
// stay byte-identical.
type fingerprintContributor interface {
	FingerprintFields(opts Options) []string
}

// capabilityReporter lets a runtime state its own native tool, reasoning and
// structured-output support for a model instead of the GGUF path heuristics.
type capabilityReporter interface {
	ModelCapabilities(opts Options) RuntimeCapabilities
}

// RuntimeCapabilities is what an engine verifiably supports for one model.
type RuntimeCapabilities struct {
	NativeTools      bool
	Reasoning        bool
	StructuredOutput bool
	Vision           bool
	// ContextWindow is the model's own maximum context in tokens, 0 if
	// unknown before load.
	ContextWindow int
	Architecture  string
}

// mlxCapabilities reports what the MLX engine verifiably supports for the
// selected model. Anything not verified on hardware is unsupported or
// unknown, never optimistic.
func (p *Provider) mlxCapabilities(opts Options, protocol provider.ModelProtocol) provider.Capabilities {
	p.mu.Lock()
	rt := p.rt
	p.mu.Unlock()
	var caps RuntimeCapabilities
	if r, ok := rt.(capabilityReporter); ok {
		caps = r.ModelCapabilities(opts)
	}
	ctxLen := p.effectiveContextLen()
	return provider.Capabilities{
		SupportsStreaming:     true,
		SupportsModelList:     true,
		SupportsTokenUsage:    true,
		SupportsSystemPrompt:  true,
		ModelFamily:           protocol.Family,
		TemplateOwnership:     provider.TemplateOwnershipEmbeddedRuntime,
		HarmonyProtocol:       provider.CapabilityUnsupported,
		ReasoningContinuation: provider.CapabilityUnsupported,
		StructuredReasoning:   provider.CapabilityUnsupported,
		StreamingReasoning:    provider.CapabilityUnknown,
		NativeTools:           support(caps.NativeTools),
		ParallelToolCalls:     provider.CapabilityUnknown,
		ReasoningEvents:       provider.CapabilityUnknown,
		StructuredOutput:      provider.CapabilityUnsupported,
		ContextWindowTokens:   ctxLen,
	}
}

// validateMLXRequest refuses request features the MLX engine does not
// support, before any worker is started.
func (p *Provider) validateMLXRequest(req provider.ChatRequest) error {
	switch strings.ToLower(strings.TrimSpace(req.Reasoning)) {
	case "", "auto", "on", "off":
	default:
		return fmt.Errorf("embedded provider %q: engine: mlx supports reasoning auto, on or off, not %q", p.name, req.Reasoning)
	}
	if req.ResponseConstraint != nil {
		return fmt.Errorf("embedded provider %q: engine: mlx does not support constrained (structured) output", p.name)
	}
	if len(req.Tools) > 0 {
		opts := p.activeOptions()
		if requested := expandHome(req.Model); requested != "" {
			opts.ModelPath = requested
		}
		if p.mlxCapabilities(opts, provider.ModelProtocol{}).NativeTools != provider.CapabilitySupported {
			return fmt.Errorf("embedded provider %q does not support native tool calls for MLX model %q: its prompt format and tool parser are not a verified pair — use llmtui's prompt-based tool protocol", p.name, opts.ModelPath)
		}
	}
	for _, m := range req.Messages {
		if len(m.Images) > 0 {
			return fmt.Errorf("embedded provider %q: engine: mlx does not support image input yet", p.name)
		}
	}
	return nil
}

func (p *Provider) contextNote() string {
	if p.opts.IsMLX() {
		return "managed MLX worker single-sequence context"
	}
	return "in-process llama.cpp single-sequence context"
}
