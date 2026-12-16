// Package config loads llmtui configuration with the precedence
// CLI flags > environment variables > YAML config file > built-in defaults.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"

	"github.com/patrikcze/llmtui/internal/atomicfile"
	"github.com/patrikcze/llmtui/internal/isolation"
)

// EnvPrefix is the prefix for all llmtui environment variables.
const EnvPrefix = "LLMTUI"

// ProviderConfig describes one configured backend.
type ProviderConfig struct {
	Type         string `mapstructure:"type" yaml:"type"`
	BaseURL      string `mapstructure:"base_url" yaml:"base_url"`
	APIKey       string `mapstructure:"api_key" yaml:"api_key"`
	APIKeyEnv    string `mapstructure:"api_key_env" yaml:"api_key_env"`
	DefaultModel string `mapstructure:"default_model" yaml:"default_model"`
	// Capabilities overrides backend/model discovery. Pointer booleans keep
	// omitted (auto/unknown) distinct from an explicit false.
	Capabilities ProviderCapabilitiesConfig `mapstructure:"capabilities" yaml:"capabilities,omitempty"`

	// The fields below configure the embedded (in-process) provider only;
	// other provider types ignore them.

	// Engine selects the embedded inference engine. Empty or "llama.cpp"
	// (the default) loads a GGUF file in-process; "mlx" runs a local MLX
	// checkpoint directory in llmtui's managed MLX worker (macOS on Apple
	// Silicon only). The engine is never inferred from model_path.
	Engine string `mapstructure:"engine" yaml:"engine,omitempty"`
	// MLX configures engine: mlx only.
	MLX *EmbeddedMLXConfig `mapstructure:"mlx" yaml:"mlx,omitempty"`
	// ModelPath is the path to a local .gguf model file, or for engine: mlx
	// an MLX checkpoint directory imported with `llmtui mlx import`.
	ModelPath string `mapstructure:"model_path" yaml:"model_path,omitempty"`
	// MMProjPath is the optional vision projector GGUF paired with ModelPath.
	MMProjPath string `mapstructure:"mmproj_path" yaml:"mmproj_path,omitempty"`
	// LibraryPath is the directory containing llama.cpp dynamic libraries.
	// Empty defers to the YZMA_LIB environment variable.
	LibraryPath string `mapstructure:"library_path" yaml:"library_path,omitempty"`
	// ContextSize is the requested context window in tokens. 0 selects the
	// bounded automatic default (min of the model's trained context and
	// 8192); explicit positive values are capped by the trained context unless
	// an extrapolating rope_scaling_type is explicitly selected.
	ContextSize int `mapstructure:"context_size" yaml:"context_size,omitempty"`
	// GPULayers is the number of layers to offload to the GPU. nil means
	// "auto/all"; the distinction from an explicit 0 (CPU-only) matters, so
	// this is a pointer.
	GPULayers *int `mapstructure:"gpu_layers" yaml:"gpu_layers,omitempty"`
	// Threads is the CPU thread count (0 = auto).
	Threads int `mapstructure:"threads" yaml:"threads,omitempty"`
	// ThreadsBatch overrides the CPU thread count for prompt and batch
	// processing. Zero preserves the existing Threads behavior.
	ThreadsBatch int `mapstructure:"threads_batch" yaml:"threads_batch,omitempty"`
	// BatchSize is the native decode batch size (0 = runtime default).
	BatchSize int `mapstructure:"batch_size" yaml:"batch_size,omitempty"`
	// UBatchSize is the native physical micro-batch size. Zero preserves the
	// llama.cpp/Yzma default used before this setting existed.
	UBatchSize int `mapstructure:"ubatch_size" yaml:"ubatch_size,omitempty"`
	// MoECacheMiB sizes llama.cpp's experimental GPU LRU cache for MoE
	// experts kept in host memory, in MiB. Zero (the default) disables it.
	MoECacheMiB int `mapstructure:"moe_cache_mib" yaml:"moe_cache_mib,omitempty"`
	// ChatTemplate overrides the model's GGUF chat-template metadata.
	ChatTemplate string `mapstructure:"chat_template" yaml:"chat_template,omitempty"`
	// ToolFormat selects the embedded llama.cpp tool-call grammar.
	ToolFormat string `mapstructure:"tool_format" yaml:"tool_format,omitempty"`
	// SWAFull requests full-size KV caches for sliding-window-attention
	// layers. false (the default) allocates window-sized SWA caches, which
	// dramatically lowers memory for Gemma-style models at large context
	// sizes; true restores llama.cpp's conservative C default.
	SWAFull bool `mapstructure:"swa_full" yaml:"swa_full,omitempty"`
	// KVCacheType selects the native K/V cache element type: "f16" (default)
	// or "q8_0" (about half the KV memory, small quality cost).
	KVCacheType string `mapstructure:"kv_cache_type" yaml:"kv_cache_type,omitempty"`
	// KVCache provides separate K/V cache types and an optional K/Q/V offload
	// override. Its type fields take precedence over KVCacheType.
	KVCache *EmbeddedKVCacheConfig `mapstructure:"kv_cache" yaml:"kv_cache,omitempty"`
	// FlashAttention selects the flash-attention mode: "auto" (default),
	// "on", or "off".
	FlashAttention string `mapstructure:"flash_attention" yaml:"flash_attention,omitempty"`
	// Reasoning configures optional embedded template controls. chat.reasoning
	// remains the per-request reasoning-mode selector.
	Reasoning *EmbeddedReasoningConfig `mapstructure:"reasoning" yaml:"reasoning,omitempty"`
	// Speculative is opt-in experimental embedded speculative decoding.
	Speculative *EmbeddedSpeculativeConfig `mapstructure:"speculative" yaml:"speculative,omitempty"`
	// RopeScalingType overrides the model's RoPE scaling mode. Empty keeps
	// the model metadata/runtime default.
	RopeScalingType string   `mapstructure:"rope_scaling_type" yaml:"rope_scaling_type,omitempty"`
	RopeFreqBase    *float64 `mapstructure:"rope_freq_base" yaml:"rope_freq_base,omitempty"`
	RopeFreqScale   *float64 `mapstructure:"rope_freq_scale" yaml:"rope_freq_scale,omitempty"`
	YarnExtFactor   *float64 `mapstructure:"yarn_ext_factor" yaml:"yarn_ext_factor,omitempty"`
	YarnAttnFactor  *float64 `mapstructure:"yarn_attn_factor" yaml:"yarn_attn_factor,omitempty"`
	YarnBetaFast    *float64 `mapstructure:"yarn_beta_fast" yaml:"yarn_beta_fast,omitempty"`
	YarnBetaSlow    *float64 `mapstructure:"yarn_beta_slow" yaml:"yarn_beta_slow,omitempty"`
	YarnOrigCtx     *int     `mapstructure:"yarn_orig_ctx" yaml:"yarn_orig_ctx,omitempty"`
	// Sampling configures the native token sampler chain.
	Sampling *SamplingConfig `mapstructure:"sampling" yaml:"sampling,omitempty"`
}

// ProviderCapabilitiesConfig supplies authoritative capability overrides for
// backends that cannot advertise them reliably. Omitted fields remain auto.
type ProviderCapabilitiesConfig struct {
	NativeTools         *bool `mapstructure:"native_tools" yaml:"native_tools,omitempty"`
	ParallelToolCalls   *bool `mapstructure:"parallel_tool_calls" yaml:"parallel_tool_calls,omitempty"`
	ReasoningEvents     *bool `mapstructure:"reasoning_events" yaml:"reasoning_events,omitempty"`
	StructuredOutput    *bool `mapstructure:"structured_output" yaml:"structured_output,omitempty"`
	ContextWindowTokens *int  `mapstructure:"context_window_tokens" yaml:"context_window_tokens,omitempty"`
}

// SamplingConfig configures the embedded provider's native sampler chain.
//
// TopK and MinP are pointers so an explicit zero (top_k: 0 disables top-k
// filtering; min_p: 0.0 disables min-p filtering — both are legitimate
// llama.cpp sampler states, e.g. recommended by some model cards) is
// distinguishable from the field being absent, which falls back to the ADR
// defaults in internal/app/factory.go. RepeatPenalty and PresencePenalty
// don't need this: 0 already means "no penalty" under both "unset" and
// "explicitly disabled," so a plain float64 has no ambiguous case.
type SamplingConfig struct {
	TopK                *int     `mapstructure:"top_k" yaml:"top_k,omitempty"`
	MinP                *float64 `mapstructure:"min_p" yaml:"min_p,omitempty"`
	RepeatPenalty       float64  `mapstructure:"repeat_penalty" yaml:"repeat_penalty,omitempty"`
	RepeatLastN         int      `mapstructure:"repeat_last_n" yaml:"repeat_last_n,omitempty"`
	PresencePenalty     float64  `mapstructure:"presence_penalty" yaml:"presence_penalty,omitempty"`
	DRYMultiplier       float64  `mapstructure:"dry_multiplier" yaml:"dry_multiplier,omitempty"`
	DRYBase             *float64 `mapstructure:"dry_base" yaml:"dry_base,omitempty"`
	DRYAllowedLength    *int     `mapstructure:"dry_allowed_length" yaml:"dry_allowed_length,omitempty"`
	DRYPenaltyLastN     *int     `mapstructure:"dry_penalty_last_n" yaml:"dry_penalty_last_n,omitempty"`
	DRYSequenceBreakers []string `mapstructure:"dry_sequence_breakers" yaml:"dry_sequence_breakers,omitempty"`
	Seed                uint32   `mapstructure:"seed" yaml:"seed,omitempty"`
	Stop                []string `mapstructure:"stop" yaml:"stop,omitempty"`
}

// ResolveAPIKey returns the API key, preferring an env var reference so
// secrets never have to live in the YAML file.
func (p ProviderConfig) ResolveAPIKey() string {
	if p.APIKeyEnv != "" {
		if v := os.Getenv(p.APIKeyEnv); v != "" {
			return v
		}
	}
	return p.APIKey
}

// ChatConfig holds generation and history settings.
type ChatConfig struct {
	SystemPrompt string  `mapstructure:"system_prompt" yaml:"system_prompt"`
	Temperature  float64 `mapstructure:"temperature" yaml:"temperature"`
	TopP         float64 `mapstructure:"top_p" yaml:"top_p"`
	MaxTokens    int     `mapstructure:"max_tokens" yaml:"max_tokens"`
	Stream       bool    `mapstructure:"stream" yaml:"stream"`
	SaveHistory  bool    `mapstructure:"save_history" yaml:"save_history"`
	HistoryDir   string  `mapstructure:"history_dir" yaml:"history_dir"`
	// ForceVision allows image attachments even when the model ID is not
	// recognized as a vision model by the built-in heuristic.
	ForceVision bool `mapstructure:"force_vision" yaml:"force_vision"`
	// ModelProfile pins a model profile ("auto" matches by model ID).
	ModelProfile string `mapstructure:"model_profile" yaml:"model_profile"`
	// StripLeakedThinking reroutes a leading <think>…</think> block that a
	// misconfigured backend leaks into content, so reasoning is never stored
	// in history, re-sent, or cached. Safe for non-reasoning models: it only
	// triggers on a literal <think> opening the reply.
	StripLeakedThinking bool `mapstructure:"strip_leaked_thinking" yaml:"strip_leaked_thinking"`
	// Reasoning controls the thinking mode of reasoning models (Qwen,
	// DeepSeek-R1, …): "auto" sends nothing and leaves it to the backend;
	// "on"/"off" request or suppress thinking explicitly (OpenAI-compatible
	// chat_template_kwargs.enable_thinking, Ollama think). GPT-OSS additionally
	// accepts "low", "medium", and "high" effort; auto defaults to medium.
	// Qwen 3.8 also accepts them, with "high" sent as its template's "xhigh".
	Reasoning string `mapstructure:"reasoning" yaml:"reasoning"`
}

// UIConfig holds appearance settings.
type UIConfig struct {
	Theme          string `mapstructure:"theme" yaml:"theme"`
	UseNerdFont    string `mapstructure:"use_nerd_font" yaml:"use_nerd_font"`
	Animations     bool   `mapstructure:"animations" yaml:"animations"`
	ShowUsageChart bool   `mapstructure:"show_usage_chart" yaml:"show_usage_chart"`
	ShowTokenStats bool   `mapstructure:"show_token_stats" yaml:"show_token_stats"`
	ShowReasoning  bool   `mapstructure:"show_reasoning" yaml:"show_reasoning"`
	Markdown       bool   `mapstructure:"markdown" yaml:"markdown"`
	CompactMode    bool   `mapstructure:"compact_mode" yaml:"compact_mode"`
	// ProviderProbe lets the /providers dialog check each configured
	// provider (health and model list) while it is open. Only configured
	// endpoints are contacted, never at startup; embedded checks are
	// stat-only. false shows the dialog without contacting anything.
	ProviderProbe bool `mapstructure:"provider_probe" yaml:"provider_probe"`

	Math MathConfig `mapstructure:"math" yaml:"math"`
}

// MathConfig controls terminal rendering of LaTeX-style mathematics found in
// Markdown responses. Opt-in: when disabled, Markdown renders exactly as it
// did before the feature existed. Has no effect unless ui.markdown is also on.
type MathConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
}

// PrivacyConfig holds local-first privacy settings. LocalFirst and
// RedactAPIKeysInLogs are declarative only: the behaviors they name
// (no network call the user did not configure; secrets never appear in
// logs, cache keys, command env, or --debug output) are hardcoded
// elsewhere in the codebase and enforced unconditionally, not gated by
// these fields — see docs/security.md. They exist so a user's config.yaml
// states the guarantee explicitly; setting either to false has no effect.
// StorePrompts is the one field in this struct that actually gates
// behavior (agent-run persistence — see docs/configuration.md).
type PrivacyConfig struct {
	LocalFirst          bool `mapstructure:"local_first" yaml:"local_first"`
	RedactAPIKeysInLogs bool `mapstructure:"redact_api_keys_in_logs" yaml:"redact_api_keys_in_logs"`
	StorePrompts        bool `mapstructure:"store_prompts" yaml:"store_prompts"`
}

// CacheConfig configures the local response cache.
type CacheConfig struct {
	Enabled                bool   `mapstructure:"enabled" yaml:"enabled"`
	Path                   string `mapstructure:"path" yaml:"path"`
	TTL                    string `mapstructure:"ttl" yaml:"ttl"`
	MaxSizeMB              int    `mapstructure:"max_size_mb" yaml:"max_size_mb"`
	CacheStreamedResponses bool   `mapstructure:"cache_streamed_responses" yaml:"cache_streamed_responses"`
}

// MemoryConfig configures local user and project memory (disabled by default).
type MemoryConfig struct {
	Enabled     bool                  `mapstructure:"enabled" yaml:"enabled"`
	Path        string                `mapstructure:"path" yaml:"path"`
	MaxSnippets int                   `mapstructure:"max_snippets" yaml:"max_snippets"`
	AutoExtract bool                  `mapstructure:"auto_extract" yaml:"auto_extract"`
	Episodic    EpisodicMemoryConfig  `mapstructure:"episodic" yaml:"episodic"`
	Retrieval   MemoryRetrievalConfig `mapstructure:"retrieval" yaml:"retrieval"`
}

// EpisodicMemoryConfig controls automatic episode refresh during session
// auto-save. Explicit /save and Ctrl+S always capture an episode.
type EpisodicMemoryConfig struct {
	Capture bool `mapstructure:"capture" yaml:"capture"`
}

// MemoryRetrievalConfig controls deterministic local ranking and active
// context packing. These limits are independent of response-token reserves.
type MemoryRetrievalConfig struct {
	Enabled          bool `mapstructure:"enabled" yaml:"enabled"`
	MaxContextTokens int  `mapstructure:"max_context_tokens" yaml:"max_context_tokens"`
	TopK             int  `mapstructure:"top_k" yaml:"top_k"`
	UserTokens       int  `mapstructure:"user_tokens" yaml:"user_tokens"`
	ProjectTokens    int  `mapstructure:"project_tokens" yaml:"project_tokens"`
	EpisodicTokens   int  `mapstructure:"episodic_tokens" yaml:"episodic_tokens"`
	AgentTokens      int  `mapstructure:"agent_tokens" yaml:"agent_tokens"`
	SourceTokens     int  `mapstructure:"source_tokens" yaml:"source_tokens"`
}

// EntitiesConfig bounds the optional session-local Entity Context Runtime.
// Entity data is ephemeral and is never written to history or memory.
type EntitiesConfig struct {
	Enabled              bool `mapstructure:"enabled" yaml:"enabled"`
	MaxSessionEntities   int  `mapstructure:"max_session_entities" yaml:"max_session_entities"`
	MaxPayloadBytes      int  `mapstructure:"max_payload_bytes" yaml:"max_payload_bytes"`
	MaxTotalPayloadBytes int  `mapstructure:"max_total_payload_bytes" yaml:"max_total_payload_bytes"`
	MaxContextTokens     int  `mapstructure:"max_context_tokens" yaml:"max_context_tokens"`
	MaxFullExpansions    int  `mapstructure:"max_full_expansions" yaml:"max_full_expansions"`
	VisionEnabled        bool `mapstructure:"vision_enabled" yaml:"vision_enabled"`
	VisionMaxTokens      int  `mapstructure:"vision_max_tokens" yaml:"vision_max_tokens"`
	// OutputStorage gates whether large tool-result bodies (Phase 2b) are
	// retained for later resource_id read-back. "memory" (default) retains
	// them bounded in-process; "disk" uses an optional private temporary spool;
	// "off" disables retention while leaving every
	// other entity feature (semantic entities via Put, get_entity_details)
	// unaffected — a capped tool result still shows its preview, just no
	// resource_id to recover the rest. An explicitly empty value behaves like
	// the default and is accepted for compatibility with generated config.
	OutputStorage     string `mapstructure:"output_storage" yaml:"output_storage"`
	OutputStoragePath string `mapstructure:"output_storage_path" yaml:"output_storage_path"`
	// MaxOutputBytes/MaxTotalOutputBytes bound Registry.Publish bodies,
	// mirroring MaxPayloadBytes/MaxTotalPayloadBytes above for the separate
	// body-retention budget. Zero uses entity.DefaultMaxBodyBytes/
	// DefaultMaxTotalBodyBytes (this package does not import internal/entity,
	// so those defaults are not referenced here by name; internal/tui wires
	// these fields into entity.Limits at registry construction).
	MaxOutputBytes      int `mapstructure:"max_output_bytes" yaml:"max_output_bytes"`
	MaxTotalOutputBytes int `mapstructure:"max_total_output_bytes" yaml:"max_total_output_bytes"`
}

// PromptConfig configures prompt composition.
type PromptConfig struct {
	Mode                   string `mapstructure:"mode" yaml:"mode"`
	IncludeSessionSummary  bool   `mapstructure:"include_session_summary" yaml:"include_session_summary"`
	IncludeLocalMemory     bool   `mapstructure:"include_local_memory" yaml:"include_local_memory"`
	IncludeModelHints      bool   `mapstructure:"include_model_hints" yaml:"include_model_hints"`
	IncludeFormattingHints bool   `mapstructure:"include_formatting_hints" yaml:"include_formatting_hints"`
	HelperText             string `mapstructure:"helper_text" yaml:"helper_text,omitempty"`
	// FreshRuntimeContext places the changing runtime sections (agent
	// directive, active context, entities, memory, RAG) of a turn's first
	// native-tool request: "message" sends them as a request-local context
	// message just before the verbatim raw user message, so the system
	// prefix stays byte-identical across turns; "system" keeps them in the
	// system message; "auto" (default) uses "message" for the embedded
	// provider and "system" for remote providers. See
	// docs/prompt-composition.md.
	FreshRuntimeContext string `mapstructure:"fresh_runtime_context" yaml:"fresh_runtime_context"`
}

// Fresh-request runtime-context placements; see PromptConfig.FreshRuntimeContext.
const (
	FreshRuntimeContextAuto    = "auto"
	FreshRuntimeContextMessage = "message"
	FreshRuntimeContextSystem  = "system"
)

// FreshRuntimeContextAsMessage reports whether a turn's first request sends
// its runtime sections as a context message. Unknown values behave like
// "auto".
func (c PromptConfig) FreshRuntimeContextAsMessage(embedded bool) bool {
	switch strings.ToLower(strings.TrimSpace(c.FreshRuntimeContext)) {
	case FreshRuntimeContextMessage:
		return true
	case FreshRuntimeContextSystem:
		return false
	}
	return embedded
}

// ContextConfig configures context-window management.
type ContextConfig struct {
	Strategy               string `mapstructure:"strategy" yaml:"strategy"`
	MaxContextTokens       int    `mapstructure:"max_context_tokens" yaml:"max_context_tokens"` // 0 = auto from profile
	ReserveResponseTokens  int    `mapstructure:"reserve_response_tokens" yaml:"reserve_response_tokens"`
	SummarizeAfterMessages int    `mapstructure:"summarize_after_messages" yaml:"summarize_after_messages"`
	KeepLastMessages       int    `mapstructure:"keep_last_messages" yaml:"keep_last_messages"`
	SummaryMaxTokens       int    `mapstructure:"summary_max_tokens" yaml:"summary_max_tokens"`
	// Timezone overrides the zone reported by local_context kind=time. Empty
	// uses the system-local zone. A non-empty value must be a valid IANA name
	// (e.g. "Europe/Prague"); an unloadable name is reported by `llmtui
	// doctor` and surfaces as a clear tool error rather than a silent
	// fallback.
	Timezone string `mapstructure:"timezone" yaml:"timezone"`
}

// AgentConfig controls the optional bounded and verified multi-cycle loop.
// It is disabled by default so ordinary chat retains its existing behavior.
type AgentConfig struct {
	Enabled             bool                `mapstructure:"enabled" yaml:"enabled"`
	MaxCycles           int                 `mapstructure:"max_cycles" yaml:"max_cycles"`
	MaxToolCalls        int                 `mapstructure:"max_tool_calls" yaml:"max_tool_calls"`
	MaxTokens           int                 `mapstructure:"max_tokens" yaml:"max_tokens"`
	MaxElapsed          string              `mapstructure:"max_elapsed" yaml:"max_elapsed"`
	MaxRepeatedFailures int                 `mapstructure:"max_repeated_failures" yaml:"max_repeated_failures"`
	Persist             bool                `mapstructure:"persist" yaml:"persist"`
	Path                string              `mapstructure:"path" yaml:"path"`
	MaxMemoryKB         int                 `mapstructure:"max_memory_kb" yaml:"max_memory_kb"`
	MaxRuns             int                 `mapstructure:"max_runs" yaml:"max_runs"`
	Verifier            AgentVerifierConfig `mapstructure:"verifier" yaml:"verifier"`
	// EnforceBudgetsLive checks max_tool_calls/max_tokens on every tool
	// round using the run's true running totals, not only when a cycle
	// completes (see docs/architecture/v1-audit.md §4.2). Defaults on; set
	// false to fall back to the pre-v1 cycle-boundary-only check if this
	// causes an unexpected early stop.
	EnforceBudgetsLive bool             `mapstructure:"enforce_budgets_live" yaml:"enforce_budgets_live"`
	Yield              AgentYieldConfig `mapstructure:"yield" yaml:"yield"`
	// SkipTrivialContract replaces the task-contract model request with one
	// locally pinned criterion for short, single-sentence requests with no
	// workspace, command, web, or code intent (agent_contract_skip.go). The
	// semantic verifier still checks the answer. Off by default: no
	// real-model trial has shown it leaves false completions unchanged.
	SkipTrivialContract bool `mapstructure:"skip_trivial_contract" yaml:"skip_trivial_contract"`
	// ReviewCriteria pauses a run after the task contract proposes its
	// acceptance criteria so the person can accept, edit, or add criteria
	// before the executor starts (internal/tui/agent_criteria_review.go).
	// Off by default so runs stay fully automatic.
	ReviewCriteria bool `mapstructure:"review_criteria" yaml:"review_criteria"`
}

// AgentYieldConfig gates the Phase 2 same-episode yield continuation (see
// docs/architecture/decisions/0013-agent-execution-yield-policy.md): a clean
// no-tool completion with a still-actionable mechanical obligation (Phase
// 2's narrow exact-read grammar only) continues in the same cycle instead of
// going straight to verification. Enabled by default; when disabled the
// executor's no-tool completion goes straight to verification, exactly as
// before this feature existed. Requires EnforceBudgetsLive — see
// EvaluateYield's budget checks.
type AgentYieldConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
	// MaxEpisodeRequests bounds every provider attempt this episode's
	// executor makes (including transport retry and native fallback),
	// independent of the tool-round budget — a text-only yield loop is not
	// otherwise bounded by tool calls.
	MaxEpisodeRequests int `mapstructure:"max_episode_requests" yaml:"max_episode_requests"`
	// MaxNudgesWithoutProgress bounds controller continuations admitted
	// since the last observed relevant progress (a mechanical obligation
	// becoming proven or dropping out). Exhausting it parks the episode as
	// agent.DecisionNoProgress rather than nudging forever.
	MaxNudgesWithoutProgress int `mapstructure:"max_nudges_without_progress" yaml:"max_nudges_without_progress"`
}

// AgentVerifierConfig bounds the independent evaluator request. Model is an
// optional model ID on the active provider; empty reuses the executor model.
type AgentVerifierConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
	// Mode selects the verification policy: "off" (trust the executor, no
	// evaluation at all), "deterministic" (mechanical evidence only, no
	// evaluator request), "adaptive" (deterministic evidence first, semantic
	// evaluation only when it cannot decide — the default), or "always"
	// (a semantic evaluation after every cycle, the pre-adaptive behavior).
	// Empty derives the mode from the legacy Enabled flag: true → adaptive,
	// false → deterministic.
	Mode      string `mapstructure:"mode" yaml:"mode,omitempty"`
	Model     string `mapstructure:"model" yaml:"model,omitempty"`
	MaxTokens int    `mapstructure:"max_tokens" yaml:"max_tokens"`
	Timeout   string `mapstructure:"timeout" yaml:"timeout"`
	// MaxAttempts bounds how many verifier-inference attempts the TUI agent
	// loop will make for a single cycle before giving up on that cycle's
	// verification (each attempt may still internally perform agentverify's
	// own one-shot malformed-JSON repair, which is a separate, earlier
	// layer). Exhausting this budget parks the cycle as
	// agent.DecisionVerificationUnavailable instead of restarting the
	// executor — a verifier transport/format failure is not evidence the
	// executor's work was wrong. See REL-001 in
	// .claude/tasks/llmtui-audit-report.md.
	MaxAttempts int `mapstructure:"max_attempts" yaml:"max_attempts"`
}

// GraphConfig controls opt-in bounded task-graph (DAG) orchestration over the
// single verified agent kernel. Disabled by default; ordinary chat and /agent
// are unchanged when false.
type GraphConfig struct {
	Enabled          bool   `mapstructure:"enabled" yaml:"enabled"`
	ReviewPlan       bool   `mapstructure:"review_plan" yaml:"review_plan"`
	MaxNodes         int    `mapstructure:"max_nodes" yaml:"max_nodes"`
	MaxModelRequests int    `mapstructure:"max_model_requests" yaml:"max_model_requests"`
	MaxTokens        int    `mapstructure:"max_tokens" yaml:"max_tokens"`
	MaxToolCalls     int    `mapstructure:"max_tool_calls" yaml:"max_tool_calls"`
	MaxElapsed       string `mapstructure:"max_elapsed" yaml:"max_elapsed"`
	PlannerTimeout   string `mapstructure:"planner_timeout" yaml:"planner_timeout"`
	Persist          bool   `mapstructure:"persist" yaml:"persist"`
	Path             string `mapstructure:"path" yaml:"path"`
	MaxMemoryKB      int    `mapstructure:"max_memory_kb" yaml:"max_memory_kb"`
	MaxRuns          int    `mapstructure:"max_runs" yaml:"max_runs"`
}

// DecisionEngineConfig controls the optional local structured-decision layer.
// It is disabled by default and never replaces the generative provider.
type DecisionEngineConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
	// YieldShadow enables the opt-in, observational Phase 7 sample stream for
	// clean agent yields. It never changes the existing verifier/stop policy
	// and remains false until an ambiguous routing class has been measured.
	YieldShadow bool `mapstructure:"yield_shadow" yaml:"yield_shadow"`
	// Mode selects what the engine may do once Enabled is true: "shadow"
	// (observe every cycle, never influence it — the default),
	// "guarded_assist" (may force at most one additional semantic verification
	// on a calibrated adaptive path), "criterion_shadow" (evaluate opt-in,
	// pinned criterion propositions over admitted evidence, still without any
	// authoritative effect), or "criterion_assist" (may request semantic
	// review from a calibrated criterion assessment only — see
	// docs/decision-engine.md).
	// Empty/unknown falls back to shadow rather than blocking startup or
	// silently becoming active. Enabled=false overrides every mode: a
	// disabled engine is never constructed regardless of Mode's value.
	// guarded_assist additionally requires a resolved calibration profile
	// for the loaded model (internal/tui/agent_decision_policy.go); with no
	// approved profile — the shipped default — guarded_assist behaves
	// identically to shadow.
	Mode     string     `mapstructure:"mode" yaml:"mode,omitempty"`
	Provider string     `mapstructure:"provider" yaml:"provider"`
	Laya     LayaConfig `mapstructure:"laya" yaml:"laya"`
}

// Decision-engine operating modes; see DecisionEngineConfig.Mode.
const (
	DecisionEngineModeShadow          = "shadow"
	DecisionEngineModeGuardedAssist   = "guarded_assist"
	DecisionEngineModeCriterionShadow = "criterion_shadow"
	DecisionEngineModeCriterionAssist = "criterion_assist"
)

// ResolvedMode returns the effective decision-engine mode. An explicit valid
// Mode wins; anything else — empty, whitespace, or unrecognized — falls back
// to shadow, mirroring AgentVerifierConfig.ResolvedMode's degrade-safely
// convention. This says nothing about Enabled: callers must check that
// separately (Enabled=false means the engine is never constructed at all,
// regardless of what ResolvedMode returns).
func (c DecisionEngineConfig) ResolvedMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case DecisionEngineModeGuardedAssist:
		return DecisionEngineModeGuardedAssist
	case DecisionEngineModeCriterionShadow:
		return DecisionEngineModeCriterionShadow
	case DecisionEngineModeCriterionAssist:
		return DecisionEngineModeCriterionAssist
	default:
		return DecisionEngineModeShadow
	}
}

// LayaConfig names installed checkpoints and their lifecycle policy. Paths
// are optional because the model manager has a platform-default store.
type LayaConfig struct {
	ModelDir     string                     `mapstructure:"model_dir" yaml:"model_dir,omitempty"`
	MLXPython    string                     `mapstructure:"mlx_python" yaml:"mlx_python,omitempty"`
	DefaultModel string                     `mapstructure:"default_model" yaml:"default_model"`
	Preload      []string                   `mapstructure:"preload" yaml:"preload,omitempty"`
	MaxLoaded    int                        `mapstructure:"max_loaded" yaml:"max_loaded"`
	Models       map[string]LayaModelConfig `mapstructure:"models" yaml:"models,omitempty"`
}

type LayaModelConfig struct {
	Path       string `mapstructure:"path" yaml:"path,omitempty"`
	Repository string `mapstructure:"repo" yaml:"repo,omitempty"`
	Revision   string `mapstructure:"revision" yaml:"revision,omitempty"`
}

// Verification policy modes; see AgentVerifierConfig.Mode.
const (
	VerifierModeOff           = "off"
	VerifierModeDeterministic = "deterministic"
	VerifierModeAdaptive      = "adaptive"
	VerifierModeAlways        = "always"
)

// ResolvedMode returns the effective verification policy. An explicit valid
// Mode wins; otherwise the legacy Enabled flag derives it (true → adaptive,
// false → deterministic). Unknown values fall back to the derived default so
// a typo degrades to the documented default instead of disabling checks.
func (c AgentVerifierConfig) ResolvedMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case VerifierModeOff:
		return VerifierModeOff
	case VerifierModeDeterministic:
		return VerifierModeDeterministic
	case VerifierModeAdaptive:
		return VerifierModeAdaptive
	case VerifierModeAlways:
		return VerifierModeAlways
	}
	if !c.Enabled {
		return VerifierModeDeterministic
	}
	return VerifierModeAdaptive
}

// ToolsConfig configures workspace tools for the chat (the model can list,
// read, and write files and run commands under the directory llmtui was
// started from).
type ToolsConfig struct {
	Enabled       bool            `mapstructure:"enabled" yaml:"enabled"`
	MaxIterations int             `mapstructure:"max_iterations" yaml:"max_iterations"`
	MaxFileKB     int             `mapstructure:"max_file_kb" yaml:"max_file_kb"`
	Read          ToolsReadConfig `mapstructure:"read" yaml:"read"`
	// Approve gates mutating actions (writes, non-read-only commands):
	// "ask" prompts in the TUI, "auto" runs them without asking.
	Approve        string `mapstructure:"approve" yaml:"approve"`
	CommandTimeout string `mapstructure:"command_timeout" yaml:"command_timeout"`
	// Native selects the tool-calling protocol: "auto" (default) offers the
	// tools via standard function calling and falls back to the fenced-block
	// prompt protocol if the backend rejects them; "off" always uses the
	// fenced-block protocol.
	Native string `mapstructure:"native" yaml:"native"`
	// Web enables the optional web tools (web_search, web_fetch, web_research).
	Web ToolsWebConfig `mapstructure:"web" yaml:"web"`
	// Guardrails hardens the workspace tools (write blocks, command
	// classification, secret-read approval). All protections default on.
	Guardrails GuardrailsConfig `mapstructure:"guardrails" yaml:"guardrails"`
	// NoProgress configures repeated-tool-call/no-progress detection (see
	// docs/architecture/v1-agent-runtime.md §3). Applies to both ordinary
	// tool-enabled chat and /agent on, since both share the same
	// tool-execution kernel.
	NoProgress NoProgressConfig `mapstructure:"no_progress" yaml:"no_progress"`
	// Discovery progressively exposes large dynamic MCP catalogs while core
	// tools remain visible. Discovery changes visibility, never permission.
	Discovery ToolsDiscoveryConfig `mapstructure:"discovery" yaml:"discovery"`
	// SequentialThinking offers the in-memory sequential_thinking planning
	// tool. Off by default.
	SequentialThinking ToolsSequentialThinkingConfig `mapstructure:"sequential_thinking" yaml:"sequential_thinking"`
	// Isolation puts run_command inside an OS boundary. Off by default.
	Isolation ToolsIsolationConfig `mapstructure:"isolation" yaml:"isolation"`
}

// ToolsIsolationConfig configures run_command isolation. "strict" needs
// bubblewrap on Linux and refuses commands everywhere it cannot enforce.
type ToolsIsolationConfig struct {
	Mode          string   `mapstructure:"mode" yaml:"mode"`
	BwrapPath     string   `mapstructure:"bwrap_path" yaml:"bwrap_path"`
	ReadOnlyPaths []string `mapstructure:"read_only_paths" yaml:"read_only_paths"`
	AllowNetwork  bool     `mapstructure:"allow_network" yaml:"allow_network"`
}

// Policy converts the configuration to the runtime boundary.
func (c ToolsIsolationConfig) Policy() isolation.Policy {
	return isolation.Policy{Mode: c.Mode, BwrapPath: c.BwrapPath, ReadOnlyPaths: c.ReadOnlyPaths, AllowNetwork: c.AllowNetwork}
}

// ToolsSequentialThinkingConfig toggles the sequential_thinking tool.
type ToolsSequentialThinkingConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
}

// ToolsReadConfig controls the default file window. Zero keeps the direct
// Runner API's legacy whole-file behavior; the application default is a
// bounded 200-line window.
type ToolsReadConfig struct {
	DefaultLines int `mapstructure:"default_lines" yaml:"default_lines"`
}

// ToolsDiscoveryConfig controls deterministic task-local progressive tool
// disclosure. Small catalogs remain fully visible.
type ToolsDiscoveryConfig struct {
	Enabled    bool `mapstructure:"enabled" yaml:"enabled"`
	Threshold  int  `mapstructure:"threshold" yaml:"threshold"`
	MaxResults int  `mapstructure:"max_results" yaml:"max_results"`
}

// NoProgressConfig toggles and tunes the progress ledger that blocks an
// individual tool call after it repeatedly produces no new evidence. Fresh
// calls in a mixed batch still execute. Defaults on; set enabled: false to
// revert to the pre-v1 pass-through behavior if it produces a false positive
// in practice — legitimate repetition (polling, pagination, retries) is
// designed to never trip it, but Threshold can also be raised instead of
// disabling the protection outright.
type NoProgressConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
	// Threshold is how many consecutive no-new-evidence repeats of the
	// same call are allowed before the next one is blocked.
	Threshold int `mapstructure:"threshold" yaml:"threshold"`
}

// GuardrailsConfig toggles the workspace-tool protections. Every field
// defaults to true; set one false only to loosen a specific protection.
type GuardrailsConfig struct {
	// BlockGitDirWrites rejects write_file into .git.
	BlockGitDirWrites bool `mapstructure:"block_git_dir_writes" yaml:"block_git_dir_writes"`
	// BlockSymlinkEscape rejects paths whose symlinks resolve outside root.
	BlockSymlinkEscape bool `mapstructure:"block_symlink_escape" yaml:"block_symlink_escape"`
	// ProtectSecretFiles rejects writes into key-material directories.
	ProtectSecretFiles bool `mapstructure:"protect_secret_files" yaml:"protect_secret_files"`
	// ProtectShellStartupFiles rejects writes to shell startup files.
	ProtectShellStartupFiles bool `mapstructure:"protect_shell_startup_files" yaml:"protect_shell_startup_files"`
	// RequireApprovalForSecretReads makes read_file of likely secret files ask.
	RequireApprovalForSecretReads bool `mapstructure:"require_approval_for_secret_reads" yaml:"require_approval_for_secret_reads"`
}

// ToolsWebConfig configures the optional web tools. Off by default:
// llmtui is local-first and never calls external services unconfigured.
type ToolsWebConfig struct {
	Enabled    bool   `mapstructure:"enabled" yaml:"enabled"`
	MaxResults int    `mapstructure:"max_results" yaml:"max_results"`
	MaxPageKB  int    `mapstructure:"max_page_kb" yaml:"max_page_kb"`
	Timeout    string `mapstructure:"timeout" yaml:"timeout"`
}

// RAGConfig configures the optional local workspace index and keyword
// retrieval. Disabled by default: llmtui indexes nothing and retrieves
// nothing unless the user turns RAG on and indexes a workspace.
type RAGConfig struct {
	Enabled   bool               `mapstructure:"enabled" yaml:"enabled"`
	IndexPath string             `mapstructure:"index_path" yaml:"index_path"`
	Workspace RAGWorkspaceConfig `mapstructure:"workspace" yaml:"workspace"`
	Retrieval RAGRetrievalConfig `mapstructure:"retrieval" yaml:"retrieval"`
}

// RAGWorkspaceConfig scopes what the indexer may read.
type RAGWorkspaceConfig struct {
	Enabled    bool     `mapstructure:"enabled" yaml:"enabled"`
	Root       string   `mapstructure:"root" yaml:"root"`
	Include    []string `mapstructure:"include" yaml:"include"`
	Exclude    []string `mapstructure:"exclude" yaml:"exclude"`
	MaxFileKB  int      `mapstructure:"max_file_kb" yaml:"max_file_kb"`
	MaxTotalMB int      `mapstructure:"max_total_mb" yaml:"max_total_mb"`
}

// RAGRetrievalConfig tunes how many snippets are retrieved and how much
// context they may contribute.
type RAGRetrievalConfig struct {
	TopK             int    `mapstructure:"top_k" yaml:"top_k"`
	MaxContextTokens int    `mapstructure:"max_context_tokens" yaml:"max_context_tokens"`
	Strategy         string `mapstructure:"strategy" yaml:"strategy"` // "keyword" (embeddings later)
}

// MCPConfig configures optional Model Context Protocol servers. Disabled by
// default: no server is contacted or started unless the user enables MCP and
// the specific server, then connects it explicitly.
type MCPConfig struct {
	Enabled bool                       `mapstructure:"enabled" yaml:"enabled"`
	Servers map[string]MCPServerConfig `mapstructure:"servers" yaml:"servers,omitempty"`
}

// MCPServerConfig declares one MCP server. Starting it runs Command, so it is
// treated as a potentially dangerous action under the approval model.
type MCPServerConfig struct {
	Enabled   bool              `mapstructure:"enabled" yaml:"enabled"`
	Transport string            `mapstructure:"transport" yaml:"transport"`
	Command   string            `mapstructure:"command" yaml:"command"`
	Args      []string          `mapstructure:"args" yaml:"args,omitempty"`
	Env       map[string]string `mapstructure:"env" yaml:"env,omitempty"`
	Approve   string            `mapstructure:"approve" yaml:"approve"`
	Timeout   string            `mapstructure:"timeout" yaml:"timeout"`
}

// RedactedCopy returns a display-safe copy of c. It deep-copies every map
// that contains secret-bearing values so redaction can never mutate the live
// configuration used by providers or MCP subprocesses.
func RedactedCopy(c *Config) Config {
	if c == nil {
		return Config{}
	}
	shown := *c
	shown.APIKey = Redact(shown.APIKey)
	shown.Providers = make(map[string]ProviderConfig, len(c.Providers))
	for name, pc := range c.Providers {
		pc.APIKey = Redact(pc.APIKey)
		shown.Providers[name] = pc
	}
	shown.MCP.Servers = make(map[string]MCPServerConfig, len(c.MCP.Servers))
	for name, server := range c.MCP.Servers {
		if len(server.Env) > 0 {
			server.Env = make(map[string]string, len(server.Env))
			for key := range c.MCP.Servers[name].Env {
				server.Env[key] = "***"
			}
		}
		shown.MCP.Servers[name] = server
	}
	return shown
}

// SkillsConfig configures the declarative skills subsystem. Skills are
// instruction packages (SKILL.md files) discovered from local directories;
// they never execute code and never grant tool permissions.
type SkillsConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
	// Paths are additional skill search directories beyond the defaults
	// (<user-config>/llmtui/skills and <workspace>/.llmtui/skills).
	Paths []string `mapstructure:"paths" yaml:"paths,omitempty"`
	// ExposeCatalogToModel lets tool-capable models see a compact skill
	// catalog and load skills for the current run via the skill_load tool.
	ExposeCatalogToModel bool `mapstructure:"expose_catalog_to_model" yaml:"expose_catalog_to_model"`
	// MaxActive caps concurrently active skills.
	MaxActive int `mapstructure:"max_active" yaml:"max_active"`
	// MaxSkillKB caps one skill file; oversized skills are rejected at
	// discovery, never truncated.
	MaxSkillKB int `mapstructure:"max_skill_kb" yaml:"max_skill_kb"`
	// MaxTotalActiveKB caps the combined size of all active skill bodies.
	MaxTotalActiveKB int `mapstructure:"max_total_active_kb" yaml:"max_total_active_kb"`
}

// PluginsConfig configures declarative plugin packages (plugin.yaml plus
// contributed skills). Discovered plugins stay inert until enabled.
type PluginsConfig struct {
	// Paths are additional plugin search directories beyond the defaults
	// (<user-config>/llmtui/plugins and <workspace>/.llmtui/plugins).
	Paths []string `mapstructure:"paths" yaml:"paths,omitempty"`
	// Enabled lists plugin IDs enabled at startup; /plugins enable adds more
	// for the session.
	Enabled []string `mapstructure:"enabled" yaml:"enabled,omitempty"`
}

// RetryConfig configures request retries.
type RetryConfig struct {
	Enabled     bool   `mapstructure:"enabled" yaml:"enabled"`
	MaxAttempts int    `mapstructure:"max_attempts" yaml:"max_attempts"`
	Backoff     string `mapstructure:"backoff" yaml:"backoff"`
}

// NetworkConfig configures timeouts and retries.
type NetworkConfig struct {
	Timeout        string      `mapstructure:"timeout" yaml:"timeout"`
	ConnectTimeout string      `mapstructure:"connect_timeout" yaml:"connect_timeout"`
	Retry          RetryConfig `mapstructure:"retry" yaml:"retry"`
}

// TemplateConfig is one reusable conversation template.
type TemplateConfig struct {
	Description  string  `mapstructure:"description" yaml:"description"`
	SystemPrompt string  `mapstructure:"system_prompt" yaml:"system_prompt"`
	PromptMode   string  `mapstructure:"prompt_mode" yaml:"prompt_mode"`
	Temperature  float64 `mapstructure:"temperature" yaml:"temperature"`
}

// ModelProfileConfig is one user-defined model profile.
type ModelProfileConfig struct {
	Match                []string `mapstructure:"match" yaml:"match"`
	ContextWindow        int      `mapstructure:"context_window" yaml:"context_window"`
	PreferredTemperature float64  `mapstructure:"preferred_temperature" yaml:"preferred_temperature"`
	SupportsJSONMode     bool     `mapstructure:"supports_json_mode" yaml:"supports_json_mode"`
	PromptStyle          string   `mapstructure:"prompt_style" yaml:"prompt_style"`
	ReasoningHint        bool     `mapstructure:"reasoning_hint" yaml:"reasoning_hint"`
}

// ToolRegistryConfig controls the optional read-only HTTP tool discovery API.
type ToolRegistryConfig struct {
	Enabled         bool   `mapstructure:"enabled" yaml:"enabled"`
	Listen          string `mapstructure:"listen" yaml:"listen"`
	TokenEnv        string `mapstructure:"token_env" yaml:"token_env"`
	ShutdownTimeout string `mapstructure:"shutdown_timeout" yaml:"shutdown_timeout"`
}

// PersonalAppsConfig configures the optional Apple Mail/Calendar
// integration (internal/personalapps). Every enable flag defaults to false
// and every allowlist defaults empty: an empty allowlist authorizes nothing,
// so turning the feature on by itself grants no account or calendar access.
// See docs/architecture (personal-apps plan) for the full contract this
// mirrors.
type PersonalAppsConfig struct {
	Enabled   bool                       `mapstructure:"enabled" yaml:"enabled"`
	Mail      PersonalAppsMailConfig     `mapstructure:"mail" yaml:"mail"`
	Calendar  PersonalAppsCalendarConfig `mapstructure:"calendar" yaml:"calendar"`
	Mutations PersonalAppsMutationConfig `mapstructure:"mutations" yaml:"mutations"`
	Limits    PersonalAppsLimitsConfig   `mapstructure:"limits" yaml:"limits"`
}

// PersonalAppsMailConfig scopes Mail access. AllowedAccounts holds Mail's
// native account UUIDs, not display names or the opaque handles returned to
// the model by mail_accounts. See docs/configuration.md for the one-off
// read-only command that prints the UUIDs.
type PersonalAppsMailConfig struct {
	Enabled         bool     `mapstructure:"enabled" yaml:"enabled"`
	AllowedAccounts []string `mapstructure:"allowed_accounts" yaml:"allowed_accounts"`
}

// PersonalAppsCalendarConfig scopes Calendar access. HelperPath must be the
// absolute path to the separately installed EventKit companion; llmtui never
// searches PATH, downloads it, or compiles Swift during normal startup.
type PersonalAppsCalendarConfig struct {
	Enabled          bool     `mapstructure:"enabled" yaml:"enabled"`
	AllowedCalendars []string `mapstructure:"allowed_calendars" yaml:"allowed_calendars"`
	HelperPath       string   `mapstructure:"helper_path" yaml:"helper_path"`
}

// PersonalAppsMutationConfig gates change_prepare/change_apply. Send and
// invitation support do not exist yet in the domain package, so there is no
// corresponding flag here — a config field for a capability that cannot be
// exercised would just be a second, unenforced way to promise it.
type PersonalAppsMutationConfig struct {
	Enabled    bool   `mapstructure:"enabled" yaml:"enabled"`
	LedgerPath string `mapstructure:"ledger_path" yaml:"ledger_path"`
}

// PersonalAppsLimitsConfig mirrors internal/personalapps.Limits. A zero
// field takes that package's own default (see DefaultLimits) rather than
// meaning unbounded — this struct never introduces its own zero-means-off
// convention that would fight the domain package's.
type PersonalAppsLimitsConfig struct {
	ReadTimeout        string `mapstructure:"read_timeout" yaml:"read_timeout"`
	MutationTimeout    string `mapstructure:"mutation_timeout" yaml:"mutation_timeout"`
	PageSize           int    `mapstructure:"page_size" yaml:"page_size"`
	MaxPageSize        int    `mapstructure:"max_page_size" yaml:"max_page_size"`
	MaxMessagesPerRead int    `mapstructure:"max_messages_per_read" yaml:"max_messages_per_read"`
	MaxBodyBytes       int    `mapstructure:"max_body_bytes" yaml:"max_body_bytes"`
	MaxResultBytes     int    `mapstructure:"max_result_bytes" yaml:"max_result_bytes"`
	MaxScanCandidates  int    `mapstructure:"max_scan_candidates" yaml:"max_scan_candidates"`
	MaxCalendarDays    int    `mapstructure:"max_calendar_days" yaml:"max_calendar_days"`
	MaxChangesPerPlan  int    `mapstructure:"max_changes_per_plan" yaml:"max_changes_per_plan"`
}

// Config is the fully merged configuration plus runtime overrides.
type Config struct {
	DefaultProvider string                        `mapstructure:"default_provider" yaml:"default_provider"`
	DefaultModel    string                        `mapstructure:"default_model" yaml:"default_model"`
	Providers       map[string]ProviderConfig     `mapstructure:"providers" yaml:"providers"`
	Chat            ChatConfig                    `mapstructure:"chat" yaml:"chat"`
	UI              UIConfig                      `mapstructure:"ui" yaml:"ui"`
	Privacy         PrivacyConfig                 `mapstructure:"privacy" yaml:"privacy"`
	Cache           CacheConfig                   `mapstructure:"cache" yaml:"cache"`
	Memory          MemoryConfig                  `mapstructure:"memory" yaml:"memory"`
	Entities        EntitiesConfig                `mapstructure:"entities" yaml:"entities"`
	Prompt          PromptConfig                  `mapstructure:"prompt" yaml:"prompt"`
	Context         ContextConfig                 `mapstructure:"context" yaml:"context"`
	Agent           AgentConfig                   `mapstructure:"agent" yaml:"agent"`
	Graph           GraphConfig                   `mapstructure:"graph" yaml:"graph"`
	DecisionEngine  DecisionEngineConfig          `mapstructure:"decision_engine" yaml:"decision_engine"`
	Tools           ToolsConfig                   `mapstructure:"tools" yaml:"tools"`
	Skills          SkillsConfig                  `mapstructure:"skills" yaml:"skills"`
	Plugins         PluginsConfig                 `mapstructure:"plugins" yaml:"plugins"`
	RAG             RAGConfig                     `mapstructure:"rag" yaml:"rag"`
	MCP             MCPConfig                     `mapstructure:"mcp" yaml:"mcp"`
	PersonalApps    PersonalAppsConfig            `mapstructure:"personal_apps" yaml:"personal_apps"`
	ToolRegistry    ToolRegistryConfig            `mapstructure:"tool_registry" yaml:"tool_registry"`
	Network         NetworkConfig                 `mapstructure:"network" yaml:"network"`
	Templates       map[string]TemplateConfig     `mapstructure:"templates" yaml:"templates,omitempty"`
	ModelProfiles   map[string]ModelProfileConfig `mapstructure:"model_profiles" yaml:"model_profiles,omitempty"`

	// Runtime overrides sourced from flags/env (not persisted to YAML).
	Provider string `mapstructure:"provider" yaml:"-"`
	Model    string `mapstructure:"model" yaml:"-"`
	BaseURL  string `mapstructure:"base_url" yaml:"-"`
	APIKey   string `mapstructure:"api_key" yaml:"-"`
	Debug    bool   `mapstructure:"debug" yaml:"-"`
	NoStream bool   `mapstructure:"no_stream" yaml:"-"`
	// ContextSize and GPULayers override the embedded provider's context
	// window and GPU offload for the current run (--context-size,
	// --gpu-layers, or LLMTUI_CONTEXT_SIZE / LLMTUI_GPU_LAYERS). nil means
	// "no override": fall back to the provider's configured value.
	ContextSize *int `mapstructure:"context_size" yaml:"-"`
	GPULayers   *int `mapstructure:"gpu_layers" yaml:"-"`
}

// ActiveProviderName resolves which provider to use, applying overrides.
func (c *Config) ActiveProviderName() string {
	if c.Provider != "" {
		return c.Provider
	}
	return c.DefaultProvider
}

// ActiveProvider returns the effective provider config with base URL, API key
// and model overrides applied. ok is false when the name is not configured.
func (c *Config) ActiveProvider() (name string, pc ProviderConfig, ok bool) {
	name = c.ActiveProviderName()
	pc, ok = c.Providers[name]
	if !ok {
		return name, pc, false
	}
	if c.BaseURL != "" {
		pc.BaseURL = c.BaseURL
	}
	if c.APIKey != "" {
		pc.APIKey = c.APIKey
		pc.APIKeyEnv = ""
	}
	return name, pc, true
}

// ActiveBaseURL returns the effective base URL of the active provider.
func (c *Config) ActiveBaseURL() string {
	if _, pc, ok := c.ActiveProvider(); ok {
		return pc.BaseURL
	}
	return ""
}

// ActiveModel resolves the model with precedence:
// --model flag/env > provider model_path > provider default_model > global
// default_model. ModelPath is normally empty for remote providers; preferring it
// keeps an embedded provider's request model aligned with the GGUF file it loads.
func (c *Config) ActiveModel() string {
	if c.Model != "" {
		return c.Model
	}
	if _, pc, ok := c.ActiveProvider(); ok {
		if pc.ModelPath != "" {
			return pc.ModelPath
		}
		if pc.DefaultModel != "" {
			return pc.DefaultModel
		}
	}
	return c.DefaultModel
}

// StreamEnabled resolves streaming, honoring the --no-stream override.
func (c *Config) StreamEnabled() bool {
	if c.NoStream {
		return false
	}
	return c.Chat.Stream
}

// Dir returns the directory holding the config file.
func Dir() (string, error) {
	if runtime.GOOS == "windows" {
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return "", fmt.Errorf("APPDATA is not set")
		}
		return filepath.Join(appData, "llmtui"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "llmtui"), nil
}

// DefaultPath returns the default config file path.
func DefaultPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

// NewViper builds a viper instance with defaults, env binding, and the config
// file wired up. cfgFile may be empty to use the default location.
func NewViper(cfgFile string) (*viper.Viper, error) {
	v := viper.New()
	setDefaults(v)

	v.SetEnvPrefix(EnvPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	// Explicit env bindings. Override keys (provider, model, …) have no
	// defaults, so Unmarshal only sees them when bound. Nested keys are bound
	// too so common tuning works without a config file, e.g.
	// LLMTUI_NETWORK_TIMEOUT=600s or LLMTUI_CHAT_MAX_TOKENS=8192.
	for _, key := range []string{
		"provider", "model", "base_url", "api_key", "no_stream", "debug",
		"context_size", "gpu_layers",
		"network.timeout", "network.connect_timeout",
		"chat.max_tokens", "chat.temperature", "chat.top_p", "chat.system_prompt",
		"agent.enabled", "agent.max_cycles", "agent.max_tool_calls", "agent.max_tokens", "agent.max_elapsed",
		"decision_engine.enabled", "decision_engine.yield_shadow", "decision_engine.mode", "decision_engine.provider", "decision_engine.laya.default_model", "decision_engine.laya.max_loaded", "decision_engine.laya.mlx_python", "decision_engine.laya.model_dir",
		"tool_registry.enabled", "tool_registry.listen", "tool_registry.token_env", "tool_registry.shutdown_timeout",
	} {
		if err := v.BindEnv(key); err != nil {
			return nil, fmt.Errorf("bind env %s: %w", key, err)
		}
	}

	if cfgFile != "" {
		v.SetConfigFile(cfgFile)
	} else {
		path, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		v.SetConfigFile(path)
	}

	if err := v.ReadInConfig(); err != nil {
		// A missing config file is fine; defaults and env still apply.
		var notFound viper.ConfigFileNotFoundError
		if !errors.As(err, &notFound) && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read config: %w", err)
		}
	}
	return v, nil
}

// Load unmarshals the merged configuration.
func Load(v *viper.Viper) (*Config, error) {
	var cfg Config
	if err := checkQuotedInlineLists(v.AllSettings()); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	switch cfg.Entities.OutputStorage {
	case "", "memory", "disk", "off":
	default:
		return nil, fmt.Errorf("entities.output_storage: must be empty, memory, disk, or off (got %q)", cfg.Entities.OutputStorage)
	}
	// A misspelt mode must not silently leave commands unisolated.
	switch cfg.Tools.Isolation.Mode {
	case "", isolation.ModeOff, isolation.ModeStrict:
	default:
		return nil, fmt.Errorf("tools.isolation.mode: must be off or strict (got %q)", cfg.Tools.Isolation.Mode)
	}
	if cfg.Context.MaxContextTokens < 0 {
		return nil, fmt.Errorf("context.max_context_tokens: must be 0 or greater (got %d)", cfg.Context.MaxContextTokens)
	}
	if cfg.Context.ReserveResponseTokens < 0 {
		return nil, fmt.Errorf("context.reserve_response_tokens: must be 0 or greater (got %d)", cfg.Context.ReserveResponseTokens)
	}
	if cfg.Graph.MaxNodes < 0 || cfg.Graph.MaxNodes > 16 {
		return nil, fmt.Errorf("graph.max_nodes: must be between 0 and 16 (got %d)", cfg.Graph.MaxNodes)
	}
	if cfg.Graph.MaxModelRequests < 0 || cfg.Graph.MaxTokens < 0 || cfg.Graph.MaxToolCalls < 0 {
		return nil, fmt.Errorf("graph budget limits must be 0 or greater")
	}
	for key, value := range map[string]string{
		"graph.max_elapsed": cfg.Graph.MaxElapsed, "graph.planner_timeout": cfg.Graph.PlannerTimeout,
	} {
		if value == "" {
			continue
		}
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return nil, fmt.Errorf("%s: %q is not a positive duration such as 30s or 5m", key, value)
		}
	}
	for name, pc := range cfg.Providers {
		if pc.Capabilities.ContextWindowTokens != nil && *pc.Capabilities.ContextWindowTokens <= 0 {
			return nil, fmt.Errorf("providers.%s.capabilities.context_window_tokens: must be positive when set (got %d)",
				name, *pc.Capabilities.ContextWindowTokens)
		}
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderConfig{}
	}
	// Guarantee built-in providers exist so the app always runs.
	for name, pc := range builtinProviders() {
		if _, exists := cfg.Providers[name]; !exists {
			cfg.Providers[name] = pc
		}
	}
	// Viper lowercases map keys, so a provider written as "MLXSERVE:" is
	// loaded as "mlxserve". Resolve references to it the same way, or
	// default_provider: "MLXSERVE" can never match.
	cfg.DefaultProvider = cfg.ProviderName(cfg.DefaultProvider)
	cfg.Provider = cfg.ProviderName(cfg.Provider)
	return &cfg, nil
}

// ProviderName returns the configured key for a provider name typed by a
// user or written in YAML. Keys are loaded lowercased (Viper folds map key
// case), so a name that does not match exactly is retried in lowercase.
// A name that matches neither is returned unchanged, so callers can still
// report it as not configured.
func (c *Config) ProviderName(name string) string {
	if _, ok := c.Providers[name]; ok {
		return name
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	if _, ok := c.Providers[lower]; ok {
		return lower
	}
	return name
}

func builtinProviders() map[string]ProviderConfig {
	return map[string]ProviderConfig{
		"ollama": {
			Type:         "ollama",
			BaseURL:      "http://localhost:11434",
			DefaultModel: "qwen3",
		},
		"lmstudio": {
			Type:         "openai_compatible",
			BaseURL:      "http://localhost:1234/v1",
			DefaultModel: "local-model",
		},
		"openai_compatible": {
			Type:         "openai_compatible",
			BaseURL:      "http://localhost:8080/v1",
			DefaultModel: "local-model",
		},
		"mock": {
			Type:         "mock",
			DefaultModel: "demo-model",
		},
		// embedded has no active role by default (default_provider stays
		// "ollama"); this entry only guarantees `--provider embedded
		// --model /path/to/model.gguf` works with zero config file.
		"embedded": {
			Type: "embedded",
		},
	}
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("default_provider", "ollama")
	v.SetDefault("default_model", "qwen3")

	v.SetDefault("chat.system_prompt", "You are a helpful local assistant.")
	v.SetDefault("chat.temperature", 0.7)
	v.SetDefault("chat.top_p", 0.9)
	v.SetDefault("chat.max_tokens", 4096)
	v.SetDefault("chat.stream", true)
	v.SetDefault("chat.force_vision", false)
	v.SetDefault("chat.save_history", true)
	v.SetDefault("chat.history_dir", "~/.local/share/llmtui/history")
	v.SetDefault("chat.strip_leaked_thinking", true)
	v.SetDefault("chat.reasoning", "auto")

	v.SetDefault("ui.theme", "claude_inspired")
	v.SetDefault("ui.use_nerd_font", "auto")
	v.SetDefault("ui.animations", true)
	v.SetDefault("ui.show_usage_chart", true)
	v.SetDefault("ui.show_token_stats", true)
	v.SetDefault("ui.show_reasoning", true)
	v.SetDefault("ui.markdown", true)
	v.SetDefault("ui.compact_mode", false)
	v.SetDefault("ui.provider_probe", true)
	v.SetDefault("ui.math.enabled", false)

	v.SetDefault("privacy.local_first", true)
	v.SetDefault("privacy.redact_api_keys_in_logs", true)
	v.SetDefault("privacy.store_prompts", true)

	v.SetDefault("cache.enabled", true)
	v.SetDefault("cache.path", "~/.cache/llmtui/responses")
	v.SetDefault("cache.ttl", "24h")
	v.SetDefault("cache.max_size_mb", 256)
	v.SetDefault("cache.cache_streamed_responses", true)

	v.SetDefault("memory.enabled", false)
	v.SetDefault("memory.path", "~/.local/share/llmtui/memory.yaml")
	v.SetDefault("memory.max_snippets", 100)
	v.SetDefault("memory.auto_extract", false)
	v.SetDefault("memory.episodic.capture", false)
	v.SetDefault("memory.retrieval.enabled", true)
	v.SetDefault("memory.retrieval.max_context_tokens", 1800)
	v.SetDefault("memory.retrieval.top_k", 10)
	v.SetDefault("memory.retrieval.user_tokens", 256)
	v.SetDefault("memory.retrieval.project_tokens", 512)
	v.SetDefault("memory.retrieval.episodic_tokens", 384)
	v.SetDefault("memory.retrieval.agent_tokens", 512)
	v.SetDefault("memory.retrieval.source_tokens", 768)

	v.SetDefault("entities.enabled", true)
	v.SetDefault("entities.max_session_entities", 256)
	v.SetDefault("entities.max_payload_bytes", 64*1024)
	v.SetDefault("entities.max_total_payload_bytes", 4*1024*1024)
	v.SetDefault("entities.max_context_tokens", 1200)
	v.SetDefault("entities.max_full_expansions", 8)
	v.SetDefault("entities.vision_enabled", true)
	v.SetDefault("entities.vision_max_tokens", 800)
	v.SetDefault("entities.output_storage", "memory")
	v.SetDefault("entities.max_output_bytes", 4*1024*1024)
	v.SetDefault("entities.max_total_output_bytes", 16*1024*1024)

	v.SetDefault("prompt.mode", "balanced")
	v.SetDefault("prompt.include_session_summary", true)
	v.SetDefault("prompt.include_local_memory", true)
	v.SetDefault("prompt.include_model_hints", true)
	v.SetDefault("prompt.include_formatting_hints", true)
	v.SetDefault("prompt.fresh_runtime_context", FreshRuntimeContextAuto)

	v.SetDefault("context.strategy", "auto")
	v.SetDefault("context.max_context_tokens", 0)
	v.SetDefault("context.reserve_response_tokens", 4096)
	v.SetDefault("context.summarize_after_messages", 12)
	v.SetDefault("context.keep_last_messages", 8)
	v.SetDefault("context.summary_max_tokens", 1200)
	v.SetDefault("context.timezone", "")

	v.SetDefault("agent.enabled", false)
	v.SetDefault("agent.skip_trivial_contract", false)
	v.SetDefault("agent.review_criteria", false)
	v.SetDefault("agent.max_cycles", 8)
	v.SetDefault("agent.max_tool_calls", 32)
	v.SetDefault("agent.max_tokens", 100000)
	v.SetDefault("agent.max_elapsed", "30m")
	v.SetDefault("agent.max_repeated_failures", 3)
	v.SetDefault("agent.persist", true)
	v.SetDefault("agent.path", "~/.local/share/llmtui/agent-runs")
	v.SetDefault("agent.max_memory_kb", 64)
	v.SetDefault("agent.max_runs", 32)
	v.SetDefault("agent.verifier.enabled", true)
	v.SetDefault("agent.verifier.mode", "")
	v.SetDefault("agent.verifier.model", "")
	v.SetDefault("agent.verifier.max_tokens", 1024)
	v.SetDefault("agent.verifier.timeout", "120s")
	v.SetDefault("agent.verifier.max_attempts", 2)
	v.SetDefault("agent.enforce_budgets_live", true)
	v.SetDefault("agent.yield.enabled", true)
	v.SetDefault("agent.yield.max_episode_requests", 64)
	v.SetDefault("agent.yield.max_nudges_without_progress", 2)

	v.SetDefault("graph.enabled", false)
	v.SetDefault("graph.review_plan", true)
	v.SetDefault("graph.max_nodes", 8)
	v.SetDefault("graph.max_model_requests", 48)
	v.SetDefault("graph.max_tokens", 240000)
	v.SetDefault("graph.max_tool_calls", 32)
	v.SetDefault("graph.max_elapsed", "30m")
	v.SetDefault("graph.planner_timeout", "120s")
	v.SetDefault("graph.persist", true)
	v.SetDefault("graph.path", "~/.local/share/llmtui/graph-runs")
	v.SetDefault("graph.max_memory_kb", 128)
	v.SetDefault("graph.max_runs", 32)

	v.SetDefault("decision_engine.enabled", false)
	v.SetDefault("decision_engine.yield_shadow", false)
	v.SetDefault("decision_engine.mode", DecisionEngineModeShadow)
	v.SetDefault("decision_engine.provider", "laya")
	v.SetDefault("decision_engine.laya.default_model", "english")
	v.SetDefault("decision_engine.laya.max_loaded", 1)
	v.SetDefault("decision_engine.laya.mlx_python", "")
	v.SetDefault("decision_engine.laya.model_dir", "")

	v.SetDefault("tools.enabled", false)
	v.SetDefault("tools.max_iterations", 10)
	v.SetDefault("tools.max_file_kb", 512)
	v.SetDefault("tools.read.default_lines", 200)
	v.SetDefault("tools.approve", "ask")
	v.SetDefault("tools.command_timeout", "30s")
	v.SetDefault("tools.native", "auto")
	v.SetDefault("tools.web.enabled", false)
	v.SetDefault("tools.web.max_results", 5)
	v.SetDefault("tools.web.max_page_kb", 128)
	v.SetDefault("tools.web.timeout", "20s")
	v.SetDefault("tools.guardrails.block_git_dir_writes", true)
	v.SetDefault("tools.guardrails.block_symlink_escape", true)
	v.SetDefault("tools.guardrails.protect_secret_files", true)
	v.SetDefault("tools.guardrails.protect_shell_startup_files", true)
	v.SetDefault("tools.guardrails.require_approval_for_secret_reads", true)
	v.SetDefault("tools.no_progress.enabled", true)
	v.SetDefault("tools.no_progress.threshold", 3)
	v.SetDefault("tools.discovery.enabled", true)
	v.SetDefault("tools.discovery.threshold", 16)
	v.SetDefault("tools.discovery.max_results", 5)
	v.SetDefault("tools.sequential_thinking.enabled", false)
	v.SetDefault("tools.isolation.mode", isolation.ModeOff)
	v.SetDefault("tools.isolation.bwrap_path", isolation.DefaultBwrapPath)
	v.SetDefault("tools.isolation.read_only_paths", []string{})
	v.SetDefault("tools.isolation.allow_network", false)

	v.SetDefault("skills.enabled", true)
	v.SetDefault("skills.expose_catalog_to_model", true)
	v.SetDefault("skills.max_active", 8)
	v.SetDefault("skills.max_skill_kb", 64)
	v.SetDefault("skills.max_total_active_kb", 256)

	v.SetDefault("rag.enabled", false)
	v.SetDefault("rag.index_path", "~/.local/share/llmtui/rag")
	v.SetDefault("rag.workspace.enabled", false)
	v.SetDefault("rag.workspace.root", ".")
	v.SetDefault("rag.workspace.include", []string{"**/*.go", "**/*.md", "**/*.txt", "**/*.yaml", "**/*.yml", "**/*.json"})
	v.SetDefault("rag.workspace.exclude", []string{".git/**", "node_modules/**", "vendor/**", "dist/**", "build/**", "**/*.png", "**/*.jpg", "**/*.jpeg", "**/*.pdf", "**/*.zip"})
	v.SetDefault("rag.workspace.max_file_kb", 512)
	v.SetDefault("rag.workspace.max_total_mb", 256)
	v.SetDefault("rag.retrieval.top_k", 6)
	v.SetDefault("rag.retrieval.max_context_tokens", 3000)
	v.SetDefault("rag.retrieval.strategy", "keyword")

	v.SetDefault("mcp.enabled", false)

	v.SetDefault("personal_apps.enabled", false)
	v.SetDefault("personal_apps.mail.enabled", false)
	v.SetDefault("personal_apps.mail.allowed_accounts", []string{})
	v.SetDefault("personal_apps.calendar.enabled", false)
	v.SetDefault("personal_apps.calendar.allowed_calendars", []string{})
	v.SetDefault("personal_apps.calendar.helper_path", "")
	v.SetDefault("personal_apps.mutations.enabled", false)
	v.SetDefault("personal_apps.mutations.ledger_path", "")
	v.SetDefault("personal_apps.limits.read_timeout", "15s")
	v.SetDefault("personal_apps.limits.mutation_timeout", "30s")
	v.SetDefault("personal_apps.limits.page_size", 25)
	v.SetDefault("personal_apps.limits.max_page_size", 100)
	v.SetDefault("personal_apps.limits.max_messages_per_read", 10)
	v.SetDefault("personal_apps.limits.max_body_bytes", 32*1024)
	v.SetDefault("personal_apps.limits.max_result_bytes", 128*1024)
	v.SetDefault("personal_apps.limits.max_scan_candidates", 1000)
	v.SetDefault("personal_apps.limits.max_calendar_days", 31)
	v.SetDefault("personal_apps.limits.max_changes_per_plan", 25)

	v.SetDefault("tool_registry.enabled", false)
	v.SetDefault("tool_registry.listen", "127.0.0.1:7834")
	v.SetDefault("tool_registry.token_env", "")
	v.SetDefault("tool_registry.shutdown_timeout", "5s")

	v.SetDefault("network.timeout", "120s")
	v.SetDefault("network.connect_timeout", "10s")
	v.SetDefault("network.retry.enabled", true)
	v.SetDefault("network.retry.max_attempts", 2)
	v.SetDefault("network.retry.backoff", "750ms")
}

// DefaultYAML is the annotated config written by `llmtui config init`.
const DefaultYAML = `# llmtui configuration
default_provider: ollama
default_model: qwen3

providers:
  ollama:
    type: ollama
    base_url: http://localhost:11434
    api_key: ""
    default_model: qwen3

  lmstudio:
    type: openai_compatible
    base_url: http://localhost:1234/v1
    # Local LM Studio normally needs no API key. If authentication is
    # enabled, use api_key_env instead of storing the value in this file.
    api_key: ""
    default_model: local-model

  openai_compatible:
    type: openai_compatible
    base_url: http://localhost:8080/v1
    # The environment variable is read at startup; its value is never
    # written to this file or printed by config show.
    api_key_env: LLMTUI_API_KEY
    api_key: ""
    default_model: local-model
    # Optional capability overrides. Omit a boolean to leave it unknown;
    # explicit false is authoritative and selects the safe fallback.
    # capabilities:
    #   native_tools: true
    #   parallel_tool_calls: false
    #   reasoning_events: false
    #   structured_output: true
    #   context_window_tokens: 32768

  # Embedded (in-process) inference: loads a local .gguf model directly,
  # with no separate server. Opt-in and inert until you configure it or run
  # llmtui chat --provider embedded --model /path/to/model.gguf. See
  # docs/embedded.md for native library setup.
  # embedded:
  #   type: embedded
  #   model_path: "~/models/qwen2.5-7b-instruct-q4_k_m.gguf"
  #   mmproj_path: "" # optional vision projector GGUF; must match model_path
  #   library_path: "" # directory with libllama/libggml*; "" uses YZMA_LIB
  #   context_size: 0 # 0 = min(model n_ctx_train, 8192)
  #   gpu_layers: -1 # -1 = offload all layers; 0 = CPU only
  #   threads: 0 # 0 = auto
  #   tool_format: auto # native tools: auto|standard|qwen|glm|mistral|gemma|gpt|phi
  #   # RoPE/YaRN overrides are opt-in; omit them to trust GGUF metadata.
  #   # rope_scaling_type: yarn # none|linear|yarn|longrope
  #   # rope_freq_base: 10000000
  #   # rope_freq_scale: 0.25
  #   # yarn_orig_ctx: 262144
  #   sampling:
  #     top_k: 40
  #     min_p: 0.05
  #     repeat_penalty: 1.1
  #     repeat_last_n: 64
  #     # dry_multiplier: 0.8 # >0 enables DRY anti-repetition
  #     # dry_base: 1.75
  #     # dry_allowed_length: 2
  #     # dry_penalty_last_n: -1 # -1 = active context size
  #     seed: 0 # 0 = random
  #     stop: []

chat:
  system_prompt: "You are a helpful local assistant."
  temperature: 0.7
  top_p: 0.9
  max_tokens: 4096
  stream: true
  # auto omits enable_thinking and lets each model/backend use its native
  # behavior. Use /think on|off for generic models, or low|medium|high for
  # GPT-OSS (auto defaults GPT-OSS to medium), as a session-level override.
  reasoning: auto
  strip_leaked_thinking: true
  # Allow pasting images even when the model is not recognized as vision-capable:
  force_vision: false
  save_history: true
  history_dir: "~/.local/share/llmtui/history"

ui:
  theme: claude_inspired
  use_nerd_font: auto
  animations: true
  show_usage_chart: true
  show_token_stats: true
  # Display reasoning emitted by capable models. /thoughts hide changes only
  # this presentation setting; /think controls what the backend is asked for.
  show_reasoning: true
  markdown: true
  compact_mode: false
  # /providers checks each configured endpoint (health + model list) while the
  # dialog is open; false shows it without contacting anything.
  provider_probe: true
  # Render LaTeX-style math ($…$ and $$…$$) in Markdown answers as terminal
  # Unicode (≈, m³, α, fractions, roots). Display-only; opt-in; needs
  # markdown: true. Toggle in a session with /math on|off.
  math:
    enabled: false

privacy:
  local_first: true
  redact_api_keys_in_logs: true
  store_prompts: true

# Local response cache: repeated prompts answer instantly.
cache:
  enabled: true
  path: "~/.cache/llmtui/responses"
  ttl: "24h"
  max_size_mb: 256
  cache_streamed_responses: true

# Local user and project memory (opt-in; never store secrets here).
# Project records use memory/projects/<workspace-id>.json beside this path.
memory:
  enabled: false
  path: "~/.local/share/llmtui/memory.yaml"
  max_snippets: 100
  auto_extract: false

# Ephemeral runtime entities keep bounded references to useful tool results.
# They are not saved to history or promoted to durable memory.
entities:
  enabled: true
  max_session_entities: 256
  max_payload_bytes: 65536
  max_total_payload_bytes: 4194304
  max_context_tokens: 1200
  max_full_expansions: 8
  vision_enabled: true
  vision_max_tokens: 800
  output_storage: memory # memory | disk | off — disk uses a private session spool; off disables recovery
  output_storage_path: "" # optional owner-only root for disk spools
  max_output_bytes: 4194304
  max_total_output_bytes: 16777216

# Prompt composition: helpers are visible via /prompt composed.
prompt:
  mode: balanced # minimal | balanced | coding | strict
  include_session_summary: true
  include_local_memory: true
  include_model_hints: true
  include_formatting_hints: true
  # Where a turn's first request puts changing runtime context. message keeps
  # the system prefix reusable across turns (needs a template that accepts two
  # consecutive user messages); auto = message for embedded, system otherwise.
  fresh_runtime_context: auto # auto | message | system

# Context-window management for local models. Reserve at least max_tokens so
# request preparation leaves enough room for the configured response ceiling.
context:
  strategy: auto # none | truncate | summarize | auto
  max_context_tokens: 0 # 0 = from provider capability or model profile
  reserve_response_tokens: 4096 # keep aligned with chat.max_tokens
  summarize_after_messages: 12
  keep_last_messages: 8
  summary_max_tokens: 1200
  timezone: "" # "" = system zone; otherwise an IANA name for local_context kind=time

# Optional bounded multi-cycle mode. Ordinary chat is unchanged until enabled
# here or for the current session with /agent on.
agent:
  enabled: false
  max_cycles: 8
  max_tool_calls: 32
  max_tokens: 100000
  max_elapsed: "30m"
  max_repeated_failures: 3
  persist: true
  path: "~/.local/share/llmtui/agent-runs"
  max_memory_kb: 64
  max_runs: 32
  # Skip the task-contract model request for short, single-sentence questions
  # with no file/command/web/code intent; one criterion is pinned locally and
  # the verifier still checks the answer. Experimental; off by default.
  skip_trivial_contract: false
  # Pause after the task contract proposes acceptance criteria so you can
  # accept, edit, or add criteria before the agent starts. Off by default.
  review_criteria: false
  # Checks max_tool_calls/max_tokens on every tool round, not only when a
  # cycle completes. Set false to fall back to the cycle-boundary-only
  # check if this causes an unexpected early stop.
  enforce_budgets_live: true
  verifier:
    enabled: true
    model: "" # empty uses the active executor model in a fresh context
    max_tokens: 1024
    timeout: "120s"
  # Same-episode continuation for a narrow, mechanically provable obligation
  # (currently only an exact "read this file" criterion) instead of jumping
  # straight to verification on a clean no-tool completion. On by default;
  # set enabled: false to go straight to verification as before.
  yield:
    enabled: true
    max_episode_requests: 64
    max_nudges_without_progress: 2

# Opt-in bounded task-graph (DAG) orchestration over the single agent kernel.
# Off by default. /graph on enables it for a session, /graph plan <task>
# proposes a plan, /graph approve <digest> runs it. Nodes run one at a time.
# Needs agent.verifier.mode adaptive or always. Plans with write or external
# nodes always require approval, and plan approval never waives a tool-call
# approval.
graph:
  enabled: false
  review_plan: true
  max_nodes: 8
  max_model_requests: 48
  max_tokens: 240000
  max_tool_calls: 32
  max_elapsed: "30m"
  planner_timeout: "120s"
  persist: true
  path: "~/.local/share/llmtui/graph-runs"
  max_memory_kb: 128
  max_runs: 32

# Optional local structured decisions. This never replaces the generative
# provider and remains disabled until a verified decision runtime is installed.
decision_engine:
  enabled: false
  yield_shadow: false # opt-in Phase 7 observation; never changes agent policy
  # "shadow" only ever observes; "guarded_assist" may additionally force one
  # semantic verification an adaptive policy would otherwise skip;
  # "criterion_shadow" measures pinned criterion evidence; and
  # "criterion_assist" may request semantic review only with a separately
  # approved G2 profile. Unknown values fall back to shadow.
  mode: shadow
  provider: laya
  laya:
    default_model: english
    model_dir: "" # empty uses the platform data directory; otherwise the exact Laya store root
    mlx_python: "" # Python 3.11+ with laya-mlx==0.2.0; empty uses python3 on PATH
    max_loaded: 1
    preload: []
    # Reserved per-model overrides; not consumed by decision commands yet.
    # Use model_dir for the shared store and decision pull --revision to pin.
    models: {}

# Workspace tools: lets the model list, read, and write files and run
# commands under the directory llmtui was started from. Off by default —
# enable here or per session with /tools on. Tool-capable models are driven
# through standard native function calling (native: auto); backends without
# tool support fall back to fenced "tool <name> <path>" blocks automatically.
# Reads and read-only commands (ls, grep, git status, …) run automatically;
# writes and other commands ask for your approval first unless approve is
# set to auto.
tools:
  enabled: false
  approve: ask # ask | auto
  native: auto # auto | off — off forces the fenced-block prompt protocol
  max_iterations: 10 # tool rounds per user message; when spent, a prompt
  #                    asks whether to grant more rounds or wrap up
  max_file_kb: 512 # per-file read/write and command output size cap
  read:
    default_lines: 200 # bounded default read window; 0 preserves whole-file reads
  command_timeout: "30s"
  # run_command boundary. off = application guardrails only (not a sandbox).
  # strict = Linux bubblewrap; commands are refused where it cannot enforce.
  isolation:
    mode: off # off | strict
    bwrap_path: /usr/bin/bwrap # absolute; PATH is never searched
    read_only_paths: [] # extra toolchain directories, mounted read-only
    allow_network: false
  # Web tools: web_search (DuckDuckGo, no API key), web_fetch (page as
  # Markdown) and web_research (cited notes from several pages). Off by
  # default; fetches ask for approval per URL, research once per request.
  # Toggle per session with /web on.
  web:
    enabled: false
    max_results: 5 # search hits returned per web_search call
    max_page_kb: 128 # fetched page content cap sent to the model
    timeout: "20s"
  # Guardrails harden the workspace tools. All protections default on; set
  # one false only to loosen it. See /tools check to preview how a command
  # would be classified.
  guardrails:
    block_git_dir_writes: true # reject write_file into .git
    block_symlink_escape: true # reject paths whose symlinks resolve outside root
    protect_secret_files: true # reject writes into .ssh, .gnupg
    protect_shell_startup_files: true # reject writes to .bashrc, .zshrc, config.fish, …
    require_approval_for_secret_reads: true # read_file of .env, *.pem, id_rsa, … asks first
  # Blocks stuck calls individually after repeated unchanged results;
  # fresh calls in the same batch still execute. Applies to ordinary tool
  # chat and /agent on. Legitimate repetition (polling, pagination, retries)
  # never trips it when the result changes. Set enabled: false to revert.
  no_progress:
    enabled: true
    threshold: 3 # consecutive no-new-evidence repeats allowed before blocking
  # Keep small catalogs unchanged. Above this total-tool threshold, connected
  # MCP schemas stay hidden until tool_search discloses bounded matches for
  # the current human task. Discovery never grants execution permission.
  discovery:
    enabled: true
    threshold: 16
    max_results: 5
  # Offer the sequential_thinking planning tool (numbered thoughts with
  # revisions and branches, kept in memory for the conversation only). Off by
  # default: small local models tend to spend their tool budget on it. Meant
  # for models without built-in reasoning; leave it off with /think on.
  sequential_thinking:
    enabled: false

# Optional Apple Mail/Calendar integration. Off by default. Enabling it grants
# no data access: use native account/calendar identifiers in the allowlists,
# then explicitly connect the adapter in chat. Calendar additionally needs an
# explicitly installed EventKit companion; llmtui never downloads or compiles
# it on startup. See docs/personal-apps.md.
personal_apps:
  enabled: false
  mail:
    enabled: false
    allowed_accounts: []
  calendar:
    enabled: false
    allowed_calendars: []
    helper_path: "" # absolute executable path inside the EventKit app bundle
  mutations:
    enabled: false
    ledger_path: "" # empty uses the user config directory

# Skills: declarative task-instruction packages (SKILL.md files with YAML
# front matter) discovered from <user-config>/llmtui/skills/<id>/ and
# <workspace>/.llmtui/skills/<id>/. Skills teach the model how to do a task;
# they never execute code, never grant tool permissions, and are only added
# to prompts when you activate them (/skills use <id>) or a tool-capable
# model loads one via the skill_load tool. See docs/skills.md.
skills:
  enabled: true
  # Extra search directories (absolute or workspace-relative):
  paths: []
  # Show tool-capable models a compact catalog (id + one-line description)
  # and offer the skill_load tool so they can activate a skill for one run:
  expose_catalog_to_model: true
  max_active: 8 # concurrently active skills
  max_skill_kb: 64 # per-skill file cap (oversized skills are rejected, never truncated)
  max_total_active_kb: 256 # combined active skill content cap

# Plugins: declarative local packages (plugin.yaml) that contribute skills.
# Discovered from <user-config>/llmtui/plugins/<id>/ and
# <workspace>/.llmtui/plugins/<id>/. A plugin stays inert until you enable it
# (here or /plugins enable); enabling registers its skills but activates
# nothing and never executes code. See docs/skills.md.
plugins:
  paths: []
  enabled: []

# Optional local RAG: index the workspace and retrieve keyword-matched
# snippets as labeled reference context. Disabled by default — nothing is
# indexed or retrieved until you enable it and run /rag index. Retrieval is
# pure local keyword scoring (BM25-lite); no embeddings, no vector database,
# no external services. Retrieved context never replaces your message. See
# docs/rag.md.
rag:
  enabled: false
  index_path: "~/.local/share/llmtui/rag"
  workspace:
    enabled: false
    root: "." # indexing never reads outside this root
    include:
      - "**/*.go"
      - "**/*.md"
      - "**/*.txt"
      - "**/*.yaml"
      - "**/*.yml"
      - "**/*.json"
    exclude:
      - ".git/**"
      - "node_modules/**"
      - "vendor/**"
      - "dist/**"
      - "build/**"
      - "**/*.png"
      - "**/*.jpg"
      - "**/*.jpeg"
      - "**/*.pdf"
      - "**/*.zip"
    max_file_kb: 512 # skip files larger than this
    max_total_mb: 256 # stop indexing once this much content is read
  retrieval:
    top_k: 6 # snippets retrieved per query
    max_context_tokens: 3000 # cap on retrieved context added to a prompt
    strategy: "keyword" # keyword now; embeddings may come later

# Optional Model Context Protocol (MCP) servers. Disabled by default. No
# server is contacted or started unless you enable MCP and the specific
# server, then connect it. Starting a server runs its command, so it follows
# the same approval posture as the workspace tools. See docs/mcp.md.
mcp:
  enabled: false
  # servers:
  #   filesystem:
  #     enabled: false
  #     transport: stdio
  #     command: "mcp-server-filesystem"
  #     args: ["/path/to/workspace"]
  #     approve: ask # ask | auto
  #     timeout: "30s"
  #   custom:
  #     enabled: false
  #     transport: stdio
  #     command: "/path/to/server"
  #     args: []
  #     # Secret values reference the process environment instead of being
  #     # stored here. Values are redacted in /mcp inspect and never logged.
  #     env:
  #       SERVICE_TOKEN: "env:SERVICE_TOKEN"
  #     approve: ask
  #     timeout: "30s"

# Optional read-only HTTP discovery for the exact native tool schemas offered
# to the active model. The endpoint is GET /api/v1/tools. It never executes a
# tool. Loopback needs no token; any non-loopback listener requires token_env.
tool_registry:
  enabled: false
  listen: "127.0.0.1:7834"
  token_env: "" # env variable name, e.g. LLMTUI_REGISTRY_TOKEN
  shutdown_timeout: "5s"

network:
  # Inactivity timeout: how long to wait for the *next* streamed token
  # before giving up. It resets on every token and on reasoning activity, so
  # a model that keeps producing output (or is actively thinking) is never
  # cut off — only a genuine stall trips it. Raise it only if your model
  # pauses a long time before its first token (a cold load). You can also set
  # this without editing the file: LLMTUI_NETWORK_TIMEOUT=600s
  timeout: "120s"
  connect_timeout: "10s"
  retry:
    enabled: true
    max_attempts: 2
    backoff: "750ms"

# Conversation templates (/template use <name>).
templates:
  golang:
    description: "Go development assistant"
    system_prompt: "You are an expert Go developer. Prefer idiomatic, tested Go code."
    prompt_mode: coding
    temperature: 0.25
  coding:
    description: "General coding assistant"
    system_prompt: "You are a precise coding assistant. Prefer practical working solutions."
    prompt_mode: coding
    temperature: 0.3

# Custom model profiles are matched before built-ins (/profile list). Use
# lowercase model-ID fragments and set context_window to the size actually
# loaded by the server, which can be smaller than the model's advertised max.
# reasoning_hint controls only the helper prompt; /think controls the wire
# protocol and chat.reasoning: auto safely omits it for non-reasoning models.
# model_profiles:
#   local-gemma-12b:
#     match: ["vendor/gemma-12b", "gemma-12b"]
#     context_window: 65536
#     preferred_temperature: 0.2
#     supports_json_mode: true
#     prompt_style: direct
#     reasoning_hint: false # model has no dedicated reasoning mode
model_profiles: {}
`

// WriteDefault writes the default config file, refusing to overwrite.
func WriteDefault(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("config already exists at %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(DefaultYAML), 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// SetDefaultProvider persists provider as the default_provider value while
// preserving all unrelated YAML settings.
func SetDefaultProvider(path, provider string) error {
	var document yaml.Node
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read config: %w", err)
	}
	if len(data) == 0 {
		document = yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
		}
	} else if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("config root must be a YAML mapping")
	}
	mapping := document.Content[0]
	for index := 0; index < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == "default_provider" {
			value := mapping.Content[index+1]
			if value.Kind == yaml.ScalarNode {
				value.Tag = "!!str"
				value.Value = provider
			} else {
				mapping.Content[index+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: provider}
			}
			return writeConfigDocument(path, &document)
		}
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "default_provider"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: provider},
	)
	return writeConfigDocument(path, &document)
}

func writeConfigDocument(path string, document *yaml.Node) error {
	data, err := yaml.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := atomicfile.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

// Redact masks a secret for safe display. Short keys are masked entirely:
// revealing 4 characters of a 6-character key is most of the secret.
func Redact(s string) string {
	if s == "" {
		return ""
	}
	if len(s) < 12 {
		return "********"
	}
	return s[:2] + strings.Repeat("*", 6) + s[len(s)-2:]
}
