package tui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/app"
	"github.com/patrikcze/llmtui/internal/cache"
	"github.com/patrikcze/llmtui/internal/contextmgr"
	"github.com/patrikcze/llmtui/internal/memory"
	"github.com/patrikcze/llmtui/internal/memoryindex"
	"github.com/patrikcze/llmtui/internal/modelprofile"
	"github.com/patrikcze/llmtui/internal/prompt"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/rag"
	"github.com/patrikcze/llmtui/internal/tools"
)

// debugInfo captures the last request for /debug last.
type debugInfo struct {
	When       time.Time
	RawMessage string
	Provider   string
	Model      string
	Profile    string
	PromptMode string
	Template   string
	Sections   []prompt.Section
	// Skills are the active skills' qualified IDs at dispatch time.
	Skills        []string
	CtxDecision   contextmgr.Decision
	CacheStatus   string    // hit | miss | disabled | bypass | error | write
	CacheKey      cache.Key // snapshotted at dispatch so mid-stream /model or /provider changes cannot poison the cache
	Temperature   float64
	MaxTokens     int
	Stream        bool
	Retries       int
	Duration      time.Duration
	Usage         *provider.Usage
	Estimate      requestTokenEstimate
	MessageCount  int
	ToolCount     int
	ToolsHash     string
	SummaryActive bool
	ToolCalls     []toolCallDiagnostic
	// ToolCallDiagnostics is a bounded, content-free lifecycle trace. Provider
	// marker observations never become runnable calls; this is shown only in
	// /debug last.
	ToolCallDiagnostics []provider.ToolCallDiagnostic
	ToolCallConformance *provider.ToolCallConformance
	NativeTools         bool
	WebEnabled          bool
	RAGEnabled          bool
	Reasoning           string
	AgentRunID          string
	AgentCycle          int
	AgentStage          string
	AgentStatus         string
	AgentVerdict        string
	// AgentContractRaw is the bounded raw model output from the most recent
	// task-contract request, kept so a contract park is diagnosable in
	// `/debug last` rather than only showing an opaque error string.
	AgentContractRaw string
	// AssistanceHint and AssistanceReason are the Phase 4 measured-assistance
	// shadow tracker's current recommendation for the task-contract stage
	// (see agentLoopState.contractAssistance) — diagnostic only; neither
	// currently changes any request. AssistanceReason is one of
	// agent.AssistanceReason's fixed values.
	AssistanceHint   bool
	AssistanceReason string
	// DecisionShadow* fields are the Laya MLX decision engine's shadow-only
	// recommendation for the most recently completed agent cycle (see
	// internal/tui/agent_decision_shadow.go). SHADOW-ONLY: none of these
	// fields are read by any authoritative agent-decision path; they exist
	// purely for /debug last and the calibration counters in
	// agentDecisionShadowMetrics ahead of any future phase that might act on
	// them. DecisionShadowUnavailableReason is set (and every other
	// DecisionShadow* field left zero) whenever the engine is disabled,
	// unavailable, errored, or timed out — a decision runtime error must
	// have zero effect on the agent run, and that includes never showing a
	// stale-looking success from a previous cycle.
	DecisionShadowModel                 string
	DecisionShadowCycleAction           string
	DecisionShadowCycleActionConfidence float64
	// DecisionShadowCycleActionProbability is Answer.Probabilities[Choice] —
	// distinct from, and more interpretable than, DecisionShadowCycleActionConfidence:
	// Laya's own reference fixtures show a choice answer's "confidence" is a
	// margin/distribution-based metric that runs well below the winning
	// option's own probability even on a clean, correctly-answered,
	// in-distribution example (see internal/decision/testdata/mlx/typed-decisions-mlx.json's
	// "department" case: probabilities.billing=0.7448 but confidence=0.3903).
	DecisionShadowCycleActionProbability float64
	// DecisionShadowCycleActionProbabilities is the full cycle_action
	// distribution (every choice, not just the winning one) — added after
	// manual calibration found the single winning probability alone cannot
	// tell you whether a losing option (e.g. ask_user) was ever seriously
	// considered or sits structurally near zero for this question framing.
	DecisionShadowCycleActionProbabilities  map[string]float64
	DecisionShadowGoalCompleteProbability   float64
	DecisionShadowVerifierNeededProbability float64
	DecisionShadowLatency                   time.Duration
	DecisionShadowUnavailableReason         string
	DecisionShadowActualVerifierPath        string
	DecisionShadowActualDecision            string
	// DecisionShadowPreVerifier* fields are the Phase 2 pre-verifier
	// counterfactual shadow's most recent prediction — see
	// internal/tui/agent_decision_shadow.go's "Pre-verifier counterfactual
	// shadow" section. Same SHADOW-ONLY contract as the DecisionShadow*
	// fields above. DecisionShadowPreVerifierAvailable is the "was a
	// successful prediction received" signal — deliberately a separate
	// bool, not inferred from either probability being non-zero: 0.0 is a
	// legitimate probability value, so that would silently hide a real
	// prediction whenever both answers happened to be exactly zero.
	DecisionShadowPreVerifierAvailable                     bool
	DecisionShadowPreVerifierNeededProbability             float64
	DecisionShadowPreVerifierEvidenceSufficientProbability float64
	DecisionShadowPreVerifierUnavailableReason             string
	// DecisionShadowActualSemanticVerifierRan is set once a cycle's
	// correlation record finalizes (both the prediction and the actual
	// outcome have arrived) — see finalizePreVerifierCorrelationIfReady.
	DecisionShadowActualSemanticVerifierRan bool
	// DecisionCriterionAssessment* are the most recent content-free Phase 3
	// shadow measurement. They are diagnostic only and never participate in
	// criterion/status/verifier decisions.
	DecisionCriterionAssessmentModel                    string
	DecisionCriterionAssessmentCriterion                string
	DecisionCriterionAssessmentSpecFingerprint          string
	DecisionCriterionAssessmentEvidenceFingerprint      string
	DecisionCriterionAssessmentAvailability             string
	DecisionCriterionAssessmentSignal                   string
	DecisionCriterionAssessmentSupportProbability       float64
	DecisionCriterionAssessmentContradictionProbability float64
	DecisionCriterionAssessmentModelRevision            string
	DecisionCriterionAssessmentLatency                  time.Duration
	DecisionCriterionAssessmentUnavailableReason        string
	// DecisionCriterionAssist* describes the optional Phase 4b gate. It is
	// populated only for a resolved G2-backed profile; the shipped profile
	// set is empty, so normal operation remains inert.
	DecisionCriterionAssistEligible  bool
	DecisionCriterionAssistProfile   string
	DecisionCriterionAssistEscalated bool
	DecisionCriterionAssistReason    string
	// DecisionGuardedAssist* fields describe the most recent guarded-assist
	// decision (Phase 1, agent_decision_policy.go). Unlike every
	// DecisionShadow* field above, DecisionGuardedAssistEscalated genuinely
	// can change what happened this cycle: true only when guarded_assist
	// forced a semantic verifier an adaptive policy would otherwise have
	// skipped. DecisionGuardedAssistEligible is false whenever no guarded
	// decision was even attempted this cycle (mode/wiring/profile absent,
	// or the cycle's route was never guard-eligible in the first place) —
	// every other DecisionGuardedAssist* field stays zero in that case.
	DecisionGuardedAssistEligible    bool
	DecisionGuardedAssistProfile     string
	DecisionGuardedAssistThreshold   float64
	DecisionGuardedAssistProbability float64
	DecisionGuardedAssistEscalated   bool
	DecisionGuardedAssistReason      string
	// PersonalAppsResult is the bounded, already-sanitized Output of the most
	// recent personal_apps tool call — the exact JSON (outcomes, codes,
	// detail messages) the model itself received. A live investigation found
	// this had no diagnostic path at all: change_apply's own outcome_unknown
	// detail (see internal/personalapps.MessageOf) was visible only inside
	// the model's own paraphrase of it, never verbatim, so a real bridge/JXA
	// failure was undiagnosable without asking the model to retype JSON from
	// memory. /debug last shows it, nothing else consumes it.
	PersonalAppsResult string
	// MemoryHits is the merged, ranked hit list from the unified
	// memoryindex.Retriever built in compositionBase (both KindUserPreference
	// and KindSourceChunk hits). It is observability only — /debug last shows
	// it, nothing else consumes it — and is independent of MemorySnippets/
	// RetrievedContext, which are still sourced for byte-identical legacy
	// output per Global Constraint 2.
	MemoryHits      []memoryindex.Hit
	MemoryRetrieval memoryRetrievalDiagnostics
}

const maxToolCallDiagnostics = 64

func (m *Model) recordToolCallDiagnostics(events ...provider.ToolCallDiagnostic) {
	if len(events) == 0 {
		return
	}
	m.toolCallDiagnostics = append(m.toolCallDiagnostics, events...)
	if overflow := len(m.toolCallDiagnostics) - maxToolCallDiagnostics; overflow > 0 {
		copy(m.toolCallDiagnostics, m.toolCallDiagnostics[overflow:])
		m.toolCallDiagnostics = m.toolCallDiagnostics[:maxToolCallDiagnostics]
	}
	m.lastDebug.ToolCallDiagnostics = append([]provider.ToolCallDiagnostic(nil), m.toolCallDiagnostics...)
}

func hasSuspectedToolCensoring(events []provider.ToolCallDiagnostic) bool {
	for _, event := range events {
		if event.Classification == provider.ToolCallSuspectedCensored || event.Classification == provider.ToolCallIncompleteStream {
			return true
		}
	}
	return false
}

type memoryRetrievalDiagnostics struct {
	Enabled         bool
	Duration        time.Duration
	Selected        int
	TotalTokens     int
	MaxTokens       int
	TierTokens      map[string]int
	TierHits        map[string]int
	KindCounts      map[string]int
	RejectedReasons map[string]int
}

type toolCallDiagnostic struct {
	ID            string
	Name          string
	ArgumentBytes int
	ArgumentsJSON bool
	ArgumentsHash string
}

func diagnoseToolCalls(calls []provider.ToolCall) []toolCallDiagnostic {
	if len(calls) == 0 {
		return nil
	}
	out := make([]toolCallDiagnostic, 0, len(calls))
	for _, call := range calls {
		sum := sha256.Sum256([]byte(call.Arguments))
		out = append(out, toolCallDiagnostic{
			ID:            call.ID,
			Name:          call.Name,
			ArgumentBytes: len(call.Arguments),
			ArgumentsJSON: json.Valid([]byte(call.Arguments)),
			ArgumentsHash: hex.EncodeToString(sum[:8]),
		})
	}
	return out
}

// activeProfile resolves the model profile: pinned by /profile set, or
// matched from the model ID in auto mode. Config profiles win over built-ins.
func (m *Model) activeProfile() (modelprofile.Profile, bool) {
	if m.profileMode != "" && m.profileMode != "auto" {
		if p, ok := modelprofile.ByName(m.profiles, m.profileMode); ok {
			return p, true
		}
	}
	return modelprofile.Match(m.profiles, m.model)
}

// isEmbeddedProvider reports whether the currently active provider is the
// in-process embedded provider, as opposed to a remote host (Ollama, LM
// Studio, or any other OpenAI-compatible server) that applies its own chat
// template and may have its own independent defaults.
func (m *Model) isEmbeddedProvider() bool {
	pc, ok := m.cfg.Providers[m.cfg.Provider]
	return ok && pc.Type == "embedded"
}

// contextWindow resolves the window size: config override, then provider
// capabilities, then model profile, then a safe fallback.
// The source string feeds /doctor.
func (m *Model) contextWindow() (tokens int, source string) {
	return m.contextWindowFor(m.prov, m.model)
}

func (m *Model) contextWindowFor(prov provider.Provider, model string) (tokens int, source string) {
	if m.cfg.Context.MaxContextTokens > 0 {
		return m.cfg.Context.MaxContextTokens, "config"
	}
	if caps := provider.CapabilitiesFor(prov, model); caps.ContextWindowTokens > 0 {
		return caps.ContextWindowTokens, "provider"
	}
	var prof modelprofile.Profile
	if m.profileMode != "" && m.profileMode != "auto" {
		prof, _ = modelprofile.ByName(m.profiles, m.profileMode)
	} else {
		prof, _ = modelprofile.Match(m.profiles, model)
	}
	if prof.ContextWindow > 0 {
		return prof.ContextWindow, "model profile " + prof.Name
	}
	return 8192, "fallback estimate"
}

// effectiveTemperature resolves temperature: template > profile > config.
func (m *Model) effectiveTemperature() float64 {
	if m.template != "" {
		if t, ok := m.cfg.Templates[m.template]; ok && t.Temperature > 0 {
			return t.Temperature
		}
	}
	if prof, matched := m.activeProfile(); matched && prof.PreferredTemperature > 0 {
		return prof.PreferredTemperature
	}
	return m.cfg.Chat.Temperature
}

// effectivePromptMode resolves prompt mode: /prompt mode > template > config.
func (m *Model) effectivePromptMode() string {
	if m.promptMode != "" {
		return m.promptMode
	}
	if m.template != "" {
		if t, ok := m.cfg.Templates[m.template]; ok && prompt.ValidMode(t.PromptMode) {
			return t.PromptMode
		}
	}
	if prompt.ValidMode(m.cfg.Prompt.Mode) {
		return m.cfg.Prompt.Mode
	}
	return prompt.ModeBalanced
}

type requestTokenEstimate struct {
	System        int
	Messages      int
	Tools         int
	EntityContext int
	Total         int
	Window        int
	Reserve       int
	OlderCount    int
	RecentCount   int
	SummaryToken  int
}

// preparedRequest is an immutable snapshot of everything that influences a
// provider request. The cache key and ChatRequest are both derived from this
// same value so context summarization, RAG, MCP connections, or skill state
// cannot make the two disagree between separate composition passes.
type preparedRequest struct {
	composed prompt.Output
	decision contextmgr.Decision
	summary  string
	// agentScoped means summary was derived from only the active verified run.
	// It must not overwrite the session-wide summary used by ordinary chat.
	agentScoped bool
	tools       []provider.ToolSpec
	ragResults  []rag.Result
	memoryHits  []memoryindex.Hit
	memoryDiag  memoryRetrievalDiagnostics
	estimate    requestTokenEstimate
	// compacted and compactedToolResults count the older history messages
	// (and, of those, tool results) that compression moved out of the
	// verbatim window for this request — truncated or summarized.
	compacted            int
	compactedToolResults int
	// staticSystem and frozen record how the system message was built, so
	// commitPrepared can freeze it for the rest of the turn.
	staticSystem string
	frozen       bool
	// raw and fresh identify a turn's first request, whose runtime-context
	// message (composed.RuntimeContext) is frozen for its continuations.
	raw   string
	fresh bool
}

const compactedContinuationAnchor = "[Compacted continuation] Continue the original request " +
	"using the session summary and tool results above."

type compositionBase struct {
	input prompt.Input
	// staticSystem is prompt.StaticSystem(input), used to decide whether a
	// frozen system message still applies.
	staticSystem string
	// runtimeFor rebuilds the evidence-bearing runtime sections for the
	// exact history being composed, so evidence already in that history is
	// cited instead of repeated (and returns once it is compacted away).
	runtimeFor func(history []provider.Message) (directive string, entities []prompt.EntityRecord)
	// turnRaw and turnContext, when set on a continuation, reinsert the
	// turn's first runtime-context message before its raw user message.
	turnRaw, turnContext string
	ragResults           []rag.Result
	// memoryHits is the selected ranked result used by ActiveContext and
	// threaded through preparedRequest into debugInfo. Direct legacy fields
	// remain independently populated for diagnostics and configured fallback.
	memoryHits []memoryindex.Hit
	memoryDiag memoryRetrievalDiagnostics
}

// compositionRAGSource builds the memoryindex.RAGSource wrapper used both to
// register RAG into the unified Retriever (for the debug hit list) and to
// call SearchRaw directly (for the legacy-identical RetrievedContext/
// ragResults output) — see Global Constraint 2 in the plan: normalized Hit
// scores must never be the source of the legacy RAG output.
func (m *Model) compositionRAGSource() memoryindex.RAGSource {
	return memoryindex.RAGSource{
		Index: func() *rag.Index { return m.ragIndex },
		TopK:  m.ragTopK,
	}
}

func (m *Model) compositionBase(raw string, images []provider.Image, omitRaw bool) compositionBase {
	prof, _ := m.activeProfile()

	// ragActive mirrors today's exact RAG guard. It gates both registering
	// RAGSource into the unified Retriever below and the direct SearchRaw
	// call further down that produces the legacy-identical RAG output.
	ragActive := m.ragOn && m.ragIndex != nil && !omitRaw && strings.TrimSpace(raw) != ""
	ragSource := m.compositionRAGSource()
	projectSource := memoryindex.ProjectSource{Store: m.projectStore, TopK: 3}
	episodeSource := memoryindex.EpisodeSource{Dir: m.historyDir, TopK: 3}

	var sources []memoryindex.Source
	localMemoryActive := m.memEnabled && m.cfg.Prompt.IncludeLocalMemory
	if localMemoryActive && m.memStore != nil {
		// Mirror today's exact guard: only register the user-memory source
		// when memory is enabled and a store exists.
		sources = append(sources, memoryindex.UserSource{Snippets: m.memStore.Load})
	}
	if localMemoryActive && m.projectStore != nil {
		sources = append(sources, projectSource)
	}
	if localMemoryActive && m.historyDir != "" {
		sources = append(sources, episodeSource)
	}
	if m.agentRunActive() {
		sources = append(sources, m.agentRunMemorySource())
	}
	if ragActive {
		sources = append(sources, ragSource)
	}

	var memoryHits []memoryindex.Hit
	memoryDiag := memoryRetrievalDiagnostics{
		Enabled:   m.cfg.Memory.Retrieval.Enabled,
		MaxTokens: m.memoryRetrievalPolicy().MaxTokens,
	}
	if len(sources) > 0 && m.cfg.Memory.Retrieval.Enabled {
		// compositionBase has no request-scoped context available today (its
		// callers — prepareRequest, dispatch, continueChat — don't carry one
		// either), so this in-process, non-blocking lookup uses Background.
		retriever := memoryindex.NewRetriever(sources...)
		started := time.Now()
		if result, err := retriever.SearchDetailed(context.Background(), memoryindex.Query{
			Text:      m.memoryQueryText(raw),
			ProjectID: m.projectID,
			SessionID: m.sessionName,
			RunID:     m.agentRunID(),
			Now:       time.Now().UTC(),
		}, m.memoryRetrievalPolicy()); err == nil {
			memoryHits = result.Hits
			memoryDiag = buildMemoryRetrievalDiagnostics(result, time.Since(started), m.memoryRetrievalPolicy().MaxTokens)
		}
	}
	activeContext := activeContextRecords(memoryHits)

	episodeMemory := []prompt.MemoryRecord{}
	if m.memEnabled && m.historyDir != "" {
		query := memoryindex.Query{
			Text:      raw,
			ProjectID: m.projectID,
			SessionID: m.sessionName,
			Kinds:     []memoryindex.Kind{memoryindex.KindEpisode},
			TopK:      3,
		}
		if hits, err := episodeSource.Search(context.Background(), query); err == nil {
			episodeMemory = make([]prompt.MemoryRecord, 0, len(hits))
			for _, hit := range hits {
				episodeMemory = append(episodeMemory, prompt.MemoryRecord{
					ID:        hit.Item.ID,
					Kind:      string(hit.Item.Kind),
					Scope:     string(hit.Item.Scope),
					Source:    "session:" + hit.Item.SessionID,
					Trust:     string(hit.Item.Trust),
					Text:      hit.Item.Text,
					UpdatedAt: hit.Item.UpdatedAt,
				})
			}
		}
	}

	// Deliberately a second, independent lookup, not derived from the merged/
	// deduped Retriever hits above: Retriever.Search dedupes hits sharing a
	// ContentHash, and memory.Store.Add does not dedupe by text — two
	// snippets with identical text get distinct IDs, and memory.Relevant can
	// rank both into its top-3. Routing MemorySnippets through the merged
	// Retriever output would let that dedup silently drop one of them. This
	// mirrors the RAG path's SearchRaw call below (see Global Constraint 2):
	// memSnippets must always equal memory.Relevant's own output, in order,
	// independent of Retriever's merge/dedup/sort semantics.
	var memSnippets []string
	if m.memEnabled && m.memStore != nil {
		if snippets, err := m.memStore.Load(); err == nil {
			for _, sn := range memory.Relevant(snippets, raw, 3) {
				memSnippets = append(memSnippets, sn.Text)
			}
		}
	}

	// Project memory has no legacy output contract, but it still uses a direct
	// ProjectSource lookup so cross-source ContentHash deduplication cannot
	// silently decide which typed project records reach the prompt.
	projectMemory := []prompt.MemoryRecord{}
	if m.memEnabled && m.projectStore != nil {
		query := memoryindex.Query{
			Text:      raw,
			ProjectID: m.projectID,
			TopK:      3,
		}
		if hits, err := projectSource.Search(context.Background(), query); err == nil {
			projectMemory = make([]prompt.MemoryRecord, 0, len(hits))
			for _, hit := range hits {
				projectMemory = append(projectMemory, prompt.MemoryRecord{
					ID:        hit.Item.ID,
					Kind:      string(hit.Item.Kind),
					Scope:     string(hit.Item.Scope),
					Source:    "project:" + shortMemoryID(hit.Item.ProjectID),
					Trust:     string(hit.Item.Trust),
					Text:      hit.Item.Text,
					UpdatedAt: hit.Item.UpdatedAt,
				})
			}
		}
	}

	systemPrompt := m.cfg.Chat.SystemPrompt
	if _, inNode := m.graphNode(); inNode && m.toolsOn && m.toolRunner != nil {
		systemPrompt = strings.TrimSpace(systemPrompt + "\n\n" + m.graphNodeToolInstructions())
	} else if m.toolsOn && m.toolRunner != nil {
		instructions := tools.Instructions(m.toolRunner.Root(), m.webOn)
		if m.toolsNative {
			instructions = tools.NativeInstructions(m.toolRunner.Root(), m.webOn)
		} else {
			if m.skillLoadAvailable() {
				instructions += "\n" + tools.SkillInstructions
			}
			if m.sequentialThinkingAvailable() {
				instructions += "\n" + tools.ThinkingInstructions
			}
			if m.personalApps != nil {
				for _, form := range tools.PersonalAppsFencedForms() {
					instructions += "\n" + form
				}
			}
			instructions += m.fencedDynamicToolInstructions()
			if m.entitiesEnabled() {
				instructions += "\n" + tools.EntityDetailsInstructions
			}
		}
		if m.personalApps != nil {
			instructions += "\n\n" + tools.PersonalAppsInstructions(m.toolsNative)
		}
		instructions = strings.TrimSpace(instructions + "\n\n" + m.compactMCPToolCatalogInstructions())
		systemPrompt = strings.TrimSpace(systemPrompt + "\n\n" + instructions)
	}
	// Native-tool continuations always carry runtime sections in a context
	// message after history: they end with tool (or assistant) messages, so
	// it never makes two user turns in a row. A turn's first request does the
	// same only when prompt.fresh_runtime_context allows it, because there the
	// context message directly precedes the verbatim raw user message — two
	// consecutive user turns, which strict-alternation templates reject. Doing
	// it keeps the system message identical across turns, so a backend's
	// prompt cache survives from one task to the next.
	deferRuntimeContext := m.useNativeTools() &&
		(omitRaw || m.cfg.Prompt.FreshRuntimeContextAsMessage(m.isEmbeddedProvider()))
	if m.toolRecoveryFeedback != "" && !deferRuntimeContext {
		systemPrompt = strings.TrimSpace(systemPrompt + "\n\n" + m.toolRecoveryFeedback)
	}
	templatePrompt := ""
	if m.template != "" {
		if t, ok := m.cfg.Templates[m.template]; ok {
			templatePrompt = t.SystemPrompt
		}
	}

	// Deliberately a second Index.Search call, not derived from the
	// normalized Hits above: SearchRaw returns the unmodified []rag.Result
	// the legacy path relied on, which is what Global Constraint 2 requires
	// for RetrievedContext/base.ragResults/m.ragLast/"retrieved snippets
	// (RAG)" byte-identical output. The normalized Hits feed only the new
	// debug ranked-hit list.
	var results []rag.Result
	retrieved := ""
	if ragActive {
		results = ragSource.SearchRaw(raw)
		if len(results) > 0 {
			retrieved = rag.FormatContext(results, m.ragMaxContextChars())
		}
	}

	base := compositionBase{
		input: prompt.Input{
			RawMessage:                 raw,
			Images:                     images,
			SystemPrompt:               systemPrompt,
			RuntimeContextAfterHistory: deferRuntimeContext,
			RuntimeFeedback:            m.toolRecoveryFeedback,
			AgentDirective:             m.agentDirective(nil),
			TemplateName:               m.template,
			TemplatePrompt:             templatePrompt,
			Mode:                       m.effectivePromptMode(),
			HelperText:                 m.cfg.Prompt.HelperText,
			HarnessGuidance:            m.experimentalHarnessGuidance(),
			ModelHints:                 prompt.HintsForProfile(prof.PromptStyle, prof.ReasoningHint),
			MemorySnippets:             memSnippets,
			ProjectMemory:              projectMemory,
			EpisodeMemory:              episodeMemory,
			ActiveContext:              activeContext,
			UseActiveContext:           m.cfg.Memory.Retrieval.Enabled,
			Entities:                   m.entityPromptRecords(nil),
			EntityToolsAvailable:       m.entityToolsAvailable(),
			EntityMaxTokens:            m.entityContextTokenBudget(),
			RetrievedContext:           retrieved,
			Skills:                     m.promptSkills(),
			SkillCatalog:               m.promptSkillCatalog(),
			Include: prompt.Include{
				SessionSummary:  m.cfg.Prompt.IncludeSessionSummary,
				LocalMemory:     m.cfg.Prompt.IncludeLocalMemory,
				ModelHints:      m.cfg.Prompt.IncludeModelHints,
				FormattingHints: m.cfg.Prompt.IncludeFormattingHints,
			},
			OmitRaw: omitRaw,
		},
		ragResults: results,
		memoryHits: memoryHits,
		memoryDiag: memoryDiag,
	}
	// A continuation repeats its turn's first system message byte for byte
	// while nothing static in it changed, so the backend keeps the prefix;
	// the current runtime sections follow history instead.
	base.staticSystem = prompt.StaticSystem(base.input)
	base.runtimeFor = func(history []provider.Message) (string, []prompt.EntityRecord) {
		return m.agentDirective(history), m.entityPromptRecords(history)
	}
	if deferRuntimeContext {
		if frozen, ok := m.frozenSystemFor(m.frozenSystemKey(), base.staticSystem); ok {
			base.input.FrozenSystem = frozen
		}
		if omitRaw {
			base.turnRaw, base.turnContext = m.frozenTurnContext()
		}
	}
	return base
}

// frozenSystemKey identifies the provider and model a frozen system message
// was composed for.
func (m *Model) frozenSystemKey() string {
	if m.prov == nil {
		return ""
	}
	return m.prov.Name() + "\x00" + m.model
}

func buildMemoryRetrievalDiagnostics(
	result memoryindex.RetrievalResult,
	duration time.Duration,
	maxTokens int,
) memoryRetrievalDiagnostics {
	diagnostic := memoryRetrievalDiagnostics{
		Enabled: true, Duration: duration, Selected: len(result.Hits),
		TotalTokens: result.TotalTokens, MaxTokens: maxTokens,
		TierTokens: map[string]int{}, TierHits: map[string]int{},
		KindCounts: map[string]int{}, RejectedReasons: map[string]int{},
	}
	for _, hit := range result.Hits {
		tier := memoryTierName(hit.Item.Kind)
		diagnostic.TierTokens[tier] += hit.Tokens
		diagnostic.TierHits[tier]++
		diagnostic.KindCounts[string(hit.Item.Kind)]++
	}
	for _, rejected := range result.Rejected {
		diagnostic.RejectedReasons[rejected.Reason]++
	}
	return diagnostic
}

func memoryTierName(kind memoryindex.Kind) string {
	switch kind {
	case memoryindex.KindUserPreference:
		return "user"
	case memoryindex.KindProjectArchitecture, memoryindex.KindProjectConvention, memoryindex.KindProjectDecision:
		return "project"
	case memoryindex.KindEpisode:
		return "episode"
	case memoryindex.KindAgentObjective, memoryindex.KindAgentCriterion, memoryindex.KindAgentFailure, memoryindex.KindAgentEvidence:
		return "agent"
	case memoryindex.KindSourceChunk:
		return "source"
	default:
		return "other"
	}
}

func (m *Model) memoryQueryText(raw string) string {
	parts := []string{raw}
	if m.agentRunActive() && m.agentLoop != nil && m.agentLoop.run != nil {
		parts = append(parts, m.agentLoop.run.Objective)
		for _, criterion := range m.agentLoop.run.UnresolvedCriteria() {
			parts = append(parts, criterion.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (m *Model) memoryRetrievalPolicy() memoryindex.RetrievalPolicy {
	cfg := m.cfg.Memory.Retrieval
	policy := memoryindex.RetrievalPolicy{
		TopK: cfg.TopK, MaxTokens: cfg.MaxContextTokens,
		UserTokens: cfg.UserTokens, ProjectTokens: cfg.ProjectTokens,
		EpisodeTokens: cfg.EpisodicTokens, AgentTokens: cfg.AgentTokens,
		SourceTokens: cfg.SourceTokens,
	}
	if policy.TopK <= 0 {
		policy.TopK = 10
	}
	if policy.MaxTokens <= 0 {
		policy.MaxTokens = 1800
	}
	if policy.UserTokens <= 0 {
		policy.UserTokens = 256
	}
	if policy.ProjectTokens <= 0 {
		policy.ProjectTokens = 512
	}
	if policy.EpisodeTokens <= 0 {
		policy.EpisodeTokens = 384
	}
	if policy.AgentTokens <= 0 {
		policy.AgentTokens = 512
	}
	if policy.SourceTokens <= 0 {
		policy.SourceTokens = 768
	}
	policy.SourceTokens = ragSourceTokenCap(policy.SourceTokens, m.cfg.RAG.Retrieval.MaxContextTokens)
	if ragMax := m.cfg.RAG.Retrieval.MaxContextTokens; ragMax > 0 {
		policy.SourceMaxTokens = ragMax
	}
	return policy
}

func activeContextRecords(hits []memoryindex.Hit) []prompt.MemoryRecord {
	records := make([]prompt.MemoryRecord, 0, len(hits))
	for _, hit := range hits {
		text := hit.Item.Text
		if hit.Item.Summary != "" {
			text = hit.Item.Summary
		}
		source := memoryindex.SourceLabel(hit)
		records = append(records, prompt.MemoryRecord{
			ID: hit.Item.ID, Kind: string(hit.Item.Kind), Scope: string(hit.Item.Scope),
			Source: source, Trust: string(hit.Item.Trust), Text: text, UpdatedAt: hit.Item.UpdatedAt,
		})
	}
	return records
}

func shortMemoryID(id string) string { return memoryindex.ShortID(id) }

func composeFromBase(base compositionBase, recent []provider.Message, summary string) prompt.Output {
	in := base.input
	if base.runtimeFor != nil {
		in.AgentDirective, in.Entities = base.runtimeFor(recent)
	}
	in.RecentMessages = withTurnContext(recent, base.turnRaw, base.turnContext)
	if len(in.RecentMessages) > len(recent) {
		// Only when it was actually repeated may sections it carries be skipped.
		in.FrozenContext = base.turnContext
	}
	in.SessionSummary = summary
	return prompt.Compose(in)
}

// withTurnContext returns history with the turn's first runtime-context
// message reinserted immediately before the latest user message equal to the
// turn's raw message, where the first request sent it. It returns history
// unchanged when there is no context or the raw message is no longer present
// (compacted away), and never mutates history.
func withTurnContext(history []provider.Message, raw, context string) []provider.Message {
	if context == "" || raw == "" {
		return history
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != provider.RoleUser || history[i].Content != raw {
			continue
		}
		out := make([]provider.Message, 0, len(history)+1)
		out = append(out, history[:i]...)
		out = append(out, provider.Message{Role: provider.RoleUser, Content: context})
		return append(out, history[i:]...)
	}
	return history
}

func (m *Model) summarizeMessages(messages []provider.Message, maxTokens int) string {
	if len(messages) == 0 || maxTokens <= 0 {
		return ""
	}
	out, err := (contextmgr.HeuristicSummarizer{}).Summarize(context.Background(), contextmgr.SummaryInput{
		Messages:  messages,
		MaxTokens: maxTokens,
	})
	if err != nil {
		return ""
	}
	return out.Summary
}

func estimatePrepared(out prompt.Output, specs []provider.ToolSpec, window, reserve, olderCount, recentCount int) requestTokenEstimate {
	est := requestTokenEstimate{
		Window:      window,
		Reserve:     reserve,
		OlderCount:  olderCount,
		RecentCount: recentCount,
		Tools:       provider.EstimateToolSpecsTokens(specs),
	}
	for _, message := range out.Messages {
		tokens := provider.EstimateMessageTokens(message)
		if message.Role == provider.RoleSystem {
			est.System += tokens
		} else {
			est.Messages += tokens
		}
	}
	for _, section := range out.Sections {
		if section.Title == "Entity Context" {
			est.EntityContext += provider.EstimateTokens(section.Content)
		}
	}
	est.Total = est.System + est.Messages + est.Tools
	return est
}

// preserveEmbeddedReasoning creates request-local continuation data for
// templates that explicitly support preserved thinking. It never mutates the
// session: hidden reasoning remains unpersisted and cannot cross into a later
// process. Agent requests intentionally never receive it, preserving the
// verifier's fresh-context trust boundary.
func (m *Model) preserveEmbeddedReasoning(messages []provider.Message) []provider.Message {
	pc, ok := m.cfg.Providers[m.cfg.Provider]
	if !ok || pc.Type != "embedded" || pc.Reasoning == nil || !pc.Reasoning.Preserve || m.agentRunActive() {
		return messages
	}

	result := append([]provider.Message(nil), messages...)
	for index := range result {
		message := &result[index]
		if message.Role != provider.RoleAssistant || message.Reasoning == "" {
			continue
		}
		if message.Continuation == nil {
			message.Continuation = &provider.ProviderContinuation{Reasoning: message.Reasoning}
		}
	}
	return result
}

// oldestGroupEnd returns the exclusive end of the first complete conversation
// group. User turns include their following assistant/tool work up to the next
// user; assistant tool calls include all immediately following tool results.
func oldestGroupEnd(messages []provider.Message) int {
	if len(messages) == 0 {
		return 0
	}
	end := 1
	if messages[0].Role == provider.RoleUser {
		for end < len(messages) && messages[end].Role != provider.RoleUser {
			end++
		}
		return end
	}
	if messages[0].Role == provider.RoleAssistant && len(messages[0].ToolCalls) > 0 {
		for end < len(messages) && messages[end].Role == provider.RoleTool {
			end++
		}
	}
	return end
}

func latestUserMessageIndex(messages []provider.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == provider.RoleUser {
			return i
		}
	}
	return -1
}

// dropOldestGroup removes one complete group. During a native tool
// continuation it keeps the active user at the front and refuses to discard
// the newest assistant/tool group, so context fitting retains both the task
// anchor and the freshest evidence.
func dropOldestGroup(
	messages []provider.Message,
	preserveActiveTurn bool,
) (dropped, recent []provider.Message, ok bool) {
	if len(messages) == 0 {
		return []provider.Message{}, []provider.Message{}, false
	}
	if !preserveActiveTurn {
		end := oldestGroupEnd(messages)
		return append([]provider.Message{}, messages[:end]...),
			append([]provider.Message{}, messages[end:]...), true
	}

	start := 0
	if latestUserMessageIndex(messages) == 0 {
		start = 1
	}
	end := start + oldestGroupEnd(messages[start:])
	if end <= start || end >= len(messages) {
		return []provider.Message{}, append([]provider.Message{}, messages...), false
	}

	dropped = append([]provider.Message{}, messages[start:end]...)
	recent = make([]provider.Message, 0, len(messages)-len(dropped))
	recent = append(recent, messages[:start]...)
	recent = append(recent, messages[end:]...)
	return dropped, recent, true
}

func hasUserMessage(messages []provider.Message) bool {
	return latestUserMessageIndex(messages) >= 0
}

func withCompactedContinuationAnchor(messages []provider.Message) []provider.Message {
	if hasUserMessage(messages) {
		return messages
	}
	anchored := make([]provider.Message, 0, len(messages)+1)
	anchored = append(anchored, provider.Message{
		Role:    provider.RoleUser,
		Content: compactedContinuationAnchor,
	})
	anchored = append(anchored, messages...)
	return anchored
}

func compactLatestUserMessage(messages []provider.Message) (provider.Message, []provider.Message, bool) {
	index := latestUserMessageIndex(messages)
	if index < 0 || messages[index].Content == compactedContinuationAnchor || len(messages[index].Images) > 0 {
		return provider.Message{}, messages, false
	}
	original := messages[index]
	compacted := append([]provider.Message{}, messages...)
	compacted[index] = provider.Message{
		Role:    provider.RoleUser,
		Content: compactedContinuationAnchor,
	}
	return original, compacted, true
}

// requestHistory returns the provider context for one request. A verified
// run's first cycle keeps prior human prompts and final answers so requests
// such as "write that to a file" still work, while completed tool protocol
// messages and controller turns stay display-only. Once the verifier starts a
// retry cycle, only messages produced by the current run are eligible.
func (m *Model) requestHistory() (messages []provider.Message, summary string, agentScoped bool) {
	messages = m.session.Messages
	summary = m.summary
	if !m.contextAgentOwnsState() {
		return messages, summary, false
	}
	start := m.agentLoop.historyStart
	if start < 0 || start > len(messages) {
		start = 0
	}
	if m.agentLoop.run.Cycle <= 1 {
		prior := projectCompletedAgentHistory(messages[:start])
		summary := ""
		if m.agentLoop.run.StartContextCaptured {
			prior = make([]provider.Message, 0, len(m.agentLoop.run.StartTurns))
			for _, turn := range m.agentLoop.run.StartTurns {
				role := provider.Role(turn.Role)
				if role != provider.RoleUser && role != provider.RoleAssistant {
					continue
				}
				prior = append(prior, provider.Message{Role: role, Content: turn.Content})
			}
			summary = m.agentLoop.run.StartSummary
		}
		// A batch the user cancelled just before this run stays visible as
		// its native call/result pair, since a completed call in it may
		// already have changed the workspace. It goes before its receipt,
		// the newest start turn, so the history reads in order.
		prior = insertCarriedExchange(prior, m.agentLoop.carriedExchange)
		current := m.projectAgentExecutorHistory(messages[start:])
		return append(prior, current...), summary, true
	}
	projected := projectPriorCyclesInRun(messages, start, m.agentLoop.cycleBoundaries)
	return m.projectAgentExecutorHistory(projected), "", true
}

// insertCarriedExchange places exchange before a trailing cancelled-batch
// receipt in prior, or at the end when there is none.
func insertCarriedExchange(prior, exchange []provider.Message) []provider.Message {
	if len(exchange) == 0 {
		return prior
	}
	at := len(prior)
	if at > 0 && prior[at-1].Role == provider.RoleAssistant && strings.HasPrefix(prior[at-1].Content, cancelledReceiptPrefix) {
		at--
	}
	out := make([]provider.Message, 0, len(prior)+len(exchange))
	out = append(out, prior[:at]...)
	out = append(out, exchange...)
	return append(out, prior[at:]...)
}

// Rejected no-tool completions stay visible in the transcript but do not
// reinforce their own unobserved success claims on the next executor request.
// Native and fenced call/result exchanges remain intact, and verification
// still reads the original final reply directly from the session.
func (m *Model) projectAgentExecutorHistory(messages []provider.Message) []provider.Message {
	if !m.cfg.Agent.Yield.Enabled || !m.agentRunActive() || m.agentVerifying() || m.agentContracting() {
		return append([]provider.Message(nil), messages...)
	}
	projected := make([]provider.Message, 0, len(messages))
	for _, message := range messages {
		if message.Role == provider.RoleAssistant && len(message.ToolCalls) == 0 && len(tools.Parse(message.Content)) == 0 {
			continue
		}
		projected = append(projected, message)
	}
	return projected
}

// projectPriorCyclesInRun returns a multi-cycle run's messages from runStart
// onward with every COMPLETED cycle's raw tool-call/tool-result exchange
// projected away via projectCompletedAgentHistory — the executor already has
// each completed cycle's outcome from the bounded run.Memory recap in its
// system prompt (agentDirective), so resending that cycle's full tool
// traffic verbatim on every later cycle only grows context without adding
// information the executor doesn't already have. Only the current,
// in-progress cycle (the final segment, bounded by cycleBoundaries) is kept
// verbatim, since the executor still needs full fidelity on what it just did
// this cycle. If cycleBoundaries is empty (e.g. a run resumed from persisted
// storage into a fresh in-memory loop state, which never recorded them),
// this degrades to returning the full range unprojected — the same
// behavior as before this projection existed.
func projectPriorCyclesInRun(messages []provider.Message, runStart int, cycleBoundaries []int) []provider.Message {
	result := make([]provider.Message, 0, len(messages)-runStart)
	segmentStart := runStart
	for _, boundary := range cycleBoundaries {
		if boundary <= segmentStart || boundary > len(messages) {
			continue
		}
		result = append(result, projectCompletedAgentHistory(messages[segmentStart:boundary])...)
		segmentStart = boundary
	}
	return append(result, messages[segmentStart:]...)
}

func projectCompletedAgentHistory(messages []provider.Message) []provider.Message {
	projected := make([]provider.Message, 0, len(messages))
	for _, message := range messages {
		switch message.Role {
		case provider.RoleTool:
			continue
		case provider.RoleUser:
			if message.Content == agentContinueDirective || strings.HasPrefix(message.Content, tools.ResultsPrefix) {
				continue
			}
		case provider.RoleAssistant:
			if len(message.ToolCalls) > 0 || len(tools.Parse(message.Content)) > 0 {
				continue
			}
		}
		projected = append(projected, message)
	}
	return projected
}

// projectNativeToolHistoryForFencedProtocol removes native function-calling
// objects from history after a provider/model falls back to the prompt-based
// protocol. Keeping assistant.tool_calls and role:"tool" messages can leave
// the backend's chat template in native tool mode even when the new request
// offers no tool schemas. The textual projection preserves the evidence the
// model gathered while making the protocol transition unambiguous.
func projectNativeToolHistoryForFencedProtocol(messages []provider.Message) []provider.Message {
	projected := make([]provider.Message, 0, len(messages))
	for index := 0; index < len(messages); index++ {
		message := messages[index]
		if message.Role != provider.RoleAssistant || len(message.ToolCalls) == 0 {
			if message.Role == provider.RoleTool {
				projected = append(projected, textualNativeToolResults(nil, []provider.Message{message}))
			} else {
				projected = append(projected, message)
			}
			continue
		}

		calls := message.ToolCalls
		if strings.TrimSpace(message.Content) != "" {
			message.ToolCalls = nil
			projected = append(projected, message)
		}
		end := index + 1
		for end < len(messages) && messages[end].Role == provider.RoleTool {
			end++
		}
		projected = append(projected, textualNativeToolResults(calls, messages[index+1:end]))
		index = end - 1
	}
	return projected
}

func textualNativeToolResults(calls []provider.ToolCall, results []provider.Message) provider.Message {
	var content strings.Builder
	content.WriteString(tools.ResultsPrefix)
	content.WriteString("\n\nPrevious native tool exchange, projected into text after protocol fallback:")
	resultsByID := make(map[string]provider.Message, len(results))
	for _, result := range results {
		resultsByID[result.ToolCallID] = result
	}
	for _, call := range calls {
		fmt.Fprintf(&content, "\n\n### %s", call.Name)
		if call.Arguments != "" {
			content.WriteString("\narguments: ")
			content.WriteString(call.Arguments)
		}
		if result, ok := resultsByID[call.ID]; ok {
			content.WriteByte('\n')
			content.WriteString(result.Content)
			delete(resultsByID, call.ID)
		}
	}
	for _, result := range results {
		if _, ok := resultsByID[result.ToolCallID]; !ok {
			continue
		}
		name := result.ToolName
		if name == "" {
			name = "tool"
		}
		fmt.Fprintf(&content, "\n\n### %s\n%s", name, result.Content)
		delete(resultsByID, result.ToolCallID)
	}
	return provider.Message{Role: provider.RoleUser, Content: content.String()}
}

func (m *Model) prepareRequest(raw string, images []provider.Image, omitRaw bool) (preparedRequest, error) {
	base := m.compositionBase(raw, images, omitRaw)
	if base.input.FrozenSystem == "" {
		return m.prepareFromBase(base, omitRaw)
	}
	// The frozen system message still carries the turn's first runtime
	// sections while their current versions follow history, so it is larger.
	// Reuse it only when that costs no history: otherwise the request would
	// be compacted harder, or fail, just to keep a cache-friendly prefix.
	frozen, frozenErr := m.prepareFromBase(base, omitRaw)
	unfrozenBase := base
	unfrozenBase.input.FrozenSystem = ""
	unfrozen, unfrozenErr := m.prepareFromBase(unfrozenBase, omitRaw)
	if frozenErr == nil && unfrozenErr == nil && frozen.compacted == unfrozen.compacted {
		return frozen, nil
	}
	return unfrozen, unfrozenErr
}

func (m *Model) prepareFromBase(base compositionBase, omitRaw bool) (preparedRequest, error) {
	specs := m.activeToolSpecs()
	window, _ := m.contextWindow()
	reserve := m.cfg.Context.ReserveResponseTokens
	historyMessages, existingSummary, agentScoped := m.requestHistory()
	historyMessages = m.preserveEmbeddedReasoning(historyMessages)
	if !m.toolsNative {
		historyMessages = projectNativeToolHistoryForFencedProtocol(historyMessages)
	}

	// The no-history/no-summary composition is the irreducible request. Tool
	// schemas are included because OpenAI-compatible servers count them in the
	// prompt even though they are outside messages[].
	probe := composeFromBase(base, nil, "")
	fixed := estimatePrepared(probe, specs, window, reserve, 0, 0)
	// Workspace retrieval is optional: shrink it, lowest-ranked first, before
	// rejecting a request it alone pushes over the window.
	for fixed.Total+reserve > window && shedOptionalRetrieval(&base, m.ragMaxContextChars()) {
		probe = composeFromBase(base, nil, "")
		fixed = estimatePrepared(probe, specs, window, reserve, 0, 0)
	}
	// A tool-heavy agent cycle reaches the message threshold quickly even
	// when its entire history fits. Delay compaction until the budget needs
	// it, but still let auto choose summarize for a long conversation.
	decision := contextmgr.Decide(historyMessages, contextmgr.Params{
		Strategy:               m.ctxStrategy,
		ContextWindow:          window,
		ReserveResponseTokens:  reserve,
		SummarizeAfterMessages: m.cfg.Context.SummarizeAfterMessages,
		OnlyWhenOverBudget:     m.agentRunActive(),
		FixedTokens:            fixed.Total,
	})
	if fixed.Total+reserve > window {
		return preparedRequest{composed: probe, decision: decision, agentScoped: agentScoped, tools: specs, ragResults: base.ragResults, memoryHits: base.memoryHits, memoryDiag: base.memoryDiag, estimate: fixed}, fmt.Errorf(
			"request overhead is too large for the %d-token context window: system/user prompt %d + tool schemas %d + response reserve %d; disable tools/skills/RAG, shorten the prompt, lower the reserve, or select a larger context window",
			window, fixed.System+fixed.Messages, fixed.Tools, reserve)
	}

	keep := len(historyMessages)
	if decision.Compress {
		keep = m.cfg.Context.KeepLastMessages
	}
	older, recent := contextmgr.Split(historyMessages, keep)
	// continuation is true for every non-fresh request this function ever
	// receives (continueChat's two callers: an ordinary native/fenced
	// tool-result round, whose trailing message is RoleTool, and a
	// controller yield continuation — agent_yield.go's continueAgentEpisode
	// — whose trailing message is the executor's own no-tool text answer;
	// see docs/architecture/decisions/0013-agent-execution-yield-policy.md's
	// Phase 6 update). It used to additionally require the trailing message
	// to be RoleTool, which left a yield continuation with none of the
	// safe-boundary/anchor/compaction-fallback protection below: a request
	// that genuinely needed compaction to fit budget failed the whole run
	// outright instead of degrading gracefully the way a tool round already
	// does. omitRaw is already the correct, narrower signal — it is true
	// only for continueChat's own prepareRequest call and one dry-run probe
	// in tool_search.go — so the trailing-role check added nothing but a gap.
	continuation := omitRaw && len(recent) > 0
	if continuation {
		recent = withCompactedContinuationAnchor(recent)
	}
	summary := existingSummary
	if decision.Compress && decision.Strategy == contextmgr.StrategySummarize && len(older) > 0 {
		summary = m.summarizeMessages(older, m.cfg.Context.SummaryMaxTokens)
	}

	out := composeFromBase(base, recent, summary)
	est := estimatePrepared(out, specs, window, reserve, len(older), len(recent))
	budget := window - reserve
	for est.Total > budget && len(recent) > 0 && decision.Strategy != contextmgr.StrategyNone {
		dropped, next, ok := dropOldestGroup(recent, continuation)
		if !ok {
			break
		}
		recent = next
		older = append(older, dropped...)
		if decision.Strategy == contextmgr.StrategySummarize {
			summary = m.summarizeMessages(older, m.cfg.Context.SummaryMaxTokens)
		}
		out = composeFromBase(base, recent, summary)
		est = estimatePrepared(out, specs, window, reserve, len(older), len(recent))
	}

	// If the generated summary is the last thing keeping an otherwise valid
	// request over budget, rebuild it to fit the exact space that remains.
	if est.Total > budget && decision.Strategy == contextmgr.StrategySummarize && summary != "" {
		withoutSummary := composeFromBase(base, recent, "")
		baseEstimate := estimatePrepared(withoutSummary, specs, window, reserve, len(older), len(recent))
		maxSummary := budget - baseEstimate.Total - 8
		if maxSummary > m.cfg.Context.SummaryMaxTokens {
			maxSummary = m.cfg.Context.SummaryMaxTokens
		}
		summary = m.summarizeMessages(older, maxSummary)
		out = composeFromBase(base, recent, summary)
		est = estimatePrepared(out, specs, window, reserve, len(older), len(recent))
	}

	// If the irreducible active turn still does not fit, replace only its
	// oversized text user message with a bounded anchor. The original request
	// moves into the summary; image turns fail explicitly instead of silently
	// dropping visual input.
	if est.Total > budget && continuation && decision.Strategy != contextmgr.StrategyNone {
		original, compacted, ok := compactLatestUserMessage(recent)
		if ok {
			recent = compacted
			older = append(older, original)
			base.input.Include.SessionSummary = true
			summary = m.summarizeMessages(older, m.cfg.Context.SummaryMaxTokens)
			out = composeFromBase(base, recent, summary)
			est = estimatePrepared(out, specs, window, reserve, len(older), len(recent))
			if est.Total > budget && summary != "" {
				withoutSummary := composeFromBase(base, recent, "")
				baseEstimate := estimatePrepared(withoutSummary, specs, window, reserve, len(older), len(recent))
				maxSummary := budget - baseEstimate.Total - 8
				if maxSummary > m.cfg.Context.SummaryMaxTokens {
					maxSummary = m.cfg.Context.SummaryMaxTokens
				}
				summary = m.summarizeMessages(older, maxSummary)
				out = composeFromBase(base, recent, summary)
				est = estimatePrepared(out, specs, window, reserve, len(older), len(recent))
			}
		}
	}
	if est.Total > budget {
		return preparedRequest{composed: out, decision: decision, summary: summary, agentScoped: agentScoped, tools: specs, ragResults: base.ragResults, memoryHits: base.memoryHits, memoryDiag: base.memoryDiag, estimate: est}, fmt.Errorf(
			"estimated request is %d tokens but only %d are available after the response reserve; enable context truncation/summarization or reduce prompt/tool overhead",
			est.Total, budget)
	}
	if continuation && !hasUserMessage(out.Messages) {
		return preparedRequest{
				composed: out, decision: decision, summary: summary, agentScoped: agentScoped, tools: specs,
				ragResults: base.ragResults, memoryHits: base.memoryHits, memoryDiag: base.memoryDiag, estimate: est,
			},
			errors.New("continuation has no user anchor after context selection")
	}
	for _, section := range out.Sections {
		if section.Title == "Session Summary" {
			est.SummaryToken = provider.EstimateTokens(summary)
			break
		}
	}
	compactedToolResults := 0
	for _, message := range older {
		if message.Role == provider.RoleTool {
			compactedToolResults++
		}
	}
	return preparedRequest{
		composed:             out,
		decision:             decision,
		summary:              summary,
		agentScoped:          agentScoped,
		tools:                specs,
		ragResults:           base.ragResults,
		memoryHits:           base.memoryHits,
		memoryDiag:           base.memoryDiag,
		estimate:             est,
		compacted:            len(older),
		compactedToolResults: compactedToolResults,
		staticSystem:         base.staticSystem,
		frozen:               base.input.FrozenSystem != "",
		raw:                  base.input.RawMessage,
		fresh:                !base.input.OmitRaw,
	}, nil
}

// noteAgentCompaction records a compacting request in the active run and
// remembers how many of the current cycle's tool results were compacted
// away, so agentDirective can tell the executor they are gone. Called for
// every executor request — the first of a cycle and every tool-round or
// yield continuation.
func (m *Model) noteAgentCompaction(prepared preparedRequest) {
	if !m.agentRunActive() {
		return
	}
	m.agentLoop.compactedToolResults = prepared.compactedToolResults
	if prepared.decision.Compress && prepared.compacted > 0 {
		m.agentLoop.run.RecordContextCompression(prepared.decision.Strategy, prepared.compacted, prepared.decision.Used, prepared.decision.Budget, time.Now())
	}
}

func (m *Model) commitPrepared(prepared preparedRequest) {
	if prepared.agentScoped {
		m.agentContextSummary = agentScopedSummary{
			RunID: m.agentRunID(), Cycle: 0, Summary: boundedContextPreview(prepared.summary), RecordedAt: time.Now(),
		}
		if m.agentLoop != nil && m.agentLoop.run != nil {
			m.agentContextSummary.Cycle = m.agentLoop.run.Cycle
		}
	} else {
		m.summary = prepared.summary
		m.agentContextSummary = agentScopedSummary{}
	}
	m.ragLast = prepared.ragResults
	m.ctxUsed = prepared.decision.Used
	m.ctxWindow = prepared.estimate.Window
	// The first request of a turn freezes its system message. A continuation
	// that could not reuse the frozen one (a static section changed) freezes
	// its own, so the requests after it stay stable again.
	if !prepared.frozen {
		if msgs := prepared.composed.Messages; len(msgs) > 0 && msgs[0].Role == provider.RoleSystem {
			m.freezeSystem(m.frozenSystemKey(), prepared.staticSystem, msgs[0].Content)
		}
	}
	if prepared.fresh {
		m.freezeTurnContext(prepared.raw, prepared.composed.RuntimeContext)
	}
}

// compose builds the provider-ready messages for a raw user message.
// preview=true composes without touching context state (for /prompt preview).
func (m *Model) compose(raw string, images []provider.Image, preview bool) (prompt.Output, contextmgr.Decision) {
	return m.composeWith(raw, images, preview, false)
}

// composeWith adds the omitRaw knob: tool-loop continuations compose the
// session as-is (it already ends with tool results) without a new user turn.
func (m *Model) composeWith(raw string, images []provider.Image, preview, omitRaw bool) (prompt.Output, contextmgr.Decision) {
	prepared, _ := m.prepareRequest(raw, images, omitRaw)
	if !preview {
		m.commitPrepared(prepared)
	}
	return prepared.composed, prepared.decision
}

// cacheKey builds the cache key for a raw message under current settings.
// It uses the fully composed system prompt (tool/RAG/memory instructions
// included) rather than the raw config value, and fingerprints the prior
// conversation, so two requests that differ in either respect never share a
// cache entry. Request preparation is read-only, so building the key never
// mutates context state (session summary or RAG-last-results).
func (m *Model) cacheKey(raw string, images []provider.Image) cache.Key {
	prepared, _ := m.prepareRequest(raw, images, false)
	return m.cacheKeyFromPrepared(raw, prepared)
}

func (m *Model) cacheKeyFromPrepared(raw string, prepared preparedRequest) cache.Key {
	_, pc, _ := m.cfg.ActiveProvider()
	systemPrompt := m.cfg.Chat.SystemPrompt
	if len(prepared.composed.Messages) > 0 && prepared.composed.Messages[0].Role == provider.RoleSystem {
		systemPrompt = prepared.composed.Messages[0].Content
	}
	return cache.Key{
		Provider:     m.prov.Name(),
		BaseURL:      pc.BaseURL,
		Model:        m.model,
		UserMessage:  raw,
		SystemPrompt: systemPrompt,
		PromptMode:   m.effectivePromptMode(),
		Template:     m.template,
		Temperature:  m.effectiveTemperature(),
		TopP:         m.cfg.Chat.TopP,
		MaxTokens:    m.cfg.Chat.MaxTokens,
		HistoryHash:  historyFingerprint(prepared.composed.Messages),
		ToolsHash:    toolSpecsFingerprint(prepared.tools),
		Reasoning:    m.effectiveReasoning(),
		SkillsHash:   m.activeSkillsFingerprint(),
		RuntimeID:    provider.RuntimeFingerprintOf(m.prov),
	}
}

// cacheAccount identifies the account the active provider sends requests with.
func (m *Model) cacheAccount() (string, error) {
	_, pc, _ := m.cfg.ActiveProvider()
	return m.responseCache.AccountID(pc.ResolveAPIKey())
}

// activeSkillsFingerprint hashes the active skill set for the cache key.
func (m *Model) activeSkillsFingerprint() string {
	if m.skillMgr == nil {
		return ""
	}
	return m.skillMgr.FingerprintActive()
}

// historyFingerprint hashes every provider-visible field of every prior
// message. Display is deliberately omitted because it is UI-only and never
// sent to a backend.
func historyFingerprint(msgs []provider.Message) string {
	h := sha256.New()
	for _, msg := range msgs {
		writeFingerprintField(h, []byte(msg.Role))
		writeFingerprintField(h, []byte(msg.Content))
		for _, image := range msg.Images {
			writeFingerprintField(h, []byte(image.MIME))
			writeFingerprintField(h, image.Data)
		}
		writeFingerprintField(h, []byte("images-end"))
		for _, call := range msg.ToolCalls {
			writeFingerprintField(h, []byte(call.ID))
			writeFingerprintField(h, []byte(call.Name))
			writeFingerprintField(h, []byte(call.Arguments))
		}
		writeFingerprintField(h, []byte("tool-calls-end"))
		writeFingerprintField(h, []byte(msg.ToolCallID))
		writeFingerprintField(h, []byte(msg.ToolName))
		if msg.Continuation != nil {
			writeFingerprintField(h, []byte(msg.Continuation.Reasoning))
			writeFingerprintField(h, msg.Continuation.Opaque)
		}
		writeFingerprintField(h, []byte("continuation-end"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeFingerprintField(h hash.Hash, field []byte) {
	if _, err := fmt.Fprintf(h, "%d:", len(field)); err != nil {
		panic(fmt.Sprintf("write fingerprint length to SHA-256 hash: %v", err))
	}
	if _, err := h.Write(field); err != nil {
		panic(fmt.Sprintf("write fingerprint field to SHA-256 hash: %v", err))
	}
}

// toolSpecsFingerprint hashes the active tool set so the cache key changes
// whenever which tools are actually offered to the model changes — e.g.
// connecting or disconnecting an MCP server — even though nothing else
// about the request changed. Specs are sorted by name first: server/tool
// listing order isn't guaranteed to be stable across connects.
func toolSpecsFingerprint(specs []provider.ToolSpec) string {
	sorted := make([]provider.ToolSpec, len(specs))
	copy(sorted, specs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	h := sha256.New()
	for _, s := range sorted {
		h.Write([]byte(s.Name))
		h.Write([]byte{0})
		h.Write([]byte(s.Description))
		h.Write([]byte{0})
		h.Write(s.Parameters)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// dispatch sends a raw user message through composition, cache, and the
// provider (with retry). Used by send() and /retry.
func (m *Model) dispatch(raw string, images []provider.Image) tea.Cmd {
	return m.dispatchMessage(raw, images, false)
}

// dispatchMessage is dispatch for a user message or, if toolResults is set,
// for a round of results in the fenced protocol, which travels in the user
// role. The caller knows which it is; the text cannot tell, since a person may
// paste one.
func (m *Model) dispatchMessage(raw string, images []provider.Image, toolResults bool) tea.Cmd {
	defer m.syncAgentDebug()
	if m.entities != nil {
		m.entities.BeginRequest()
	}
	if !toolResults {
		m.toolCallDiagnostics = nil
		m.toolRecoveryFeedback = ""
	}
	m.lastImages = images
	// personalAppsPrivate forces the same "bypass" path an explicit
	// m.bypassCache does: no cache read here, and cacheStatus below becomes
	// "bypass" so the later write in finishStream is skipped too. See
	// personalAppsPrivate's doc comment on Model for what a private session
	// covers.
	// A fenced tool-result round is a continuation, so it bypasses the cache
	// like native ones do: a cached reply could replay its tool blocks.
	skipCache := m.bypassCache || m.personalAppsPrivate.Load() || toolResults
	m.bypassCache = false

	prepared, prepareErr := m.prepareRequest(raw, images, false)
	if prepareErr != nil {
		m.errText = prepareErr.Error()
		m.lastDebug = debugInfo{
			When: time.Now(), RawMessage: raw, Provider: m.prov.Name(), Model: m.model,
			PromptMode: m.effectivePromptMode(), Template: m.template, CacheStatus: "bypass",
			CtxDecision: prepared.decision, Sections: prepared.composed.Sections,
			Estimate: prepared.estimate, MessageCount: len(prepared.composed.Messages),
			ToolCount: len(prepared.tools), ToolsHash: toolSpecsFingerprint(prepared.tools),
			SummaryActive: prepared.estimate.SummaryToken > 0,
			NativeTools:   m.useNativeTools(), WebEnabled: m.webOn, RAGEnabled: m.ragOn, Reasoning: m.effectiveReasoning(),
			MemoryHits: prepared.memoryHits, MemoryRetrieval: prepared.memoryDiag,
			PersonalAppsResult:  m.lastPersonalAppsResult,
			ToolCallDiagnostics: append([]provider.ToolCallDiagnostic(nil), m.toolCallDiagnostics...),
		}
		m.failVerifiedRun(prepareErr)
		m.endAgentRun()
		m.refreshViewport()
		return m.persistAgentRun()
	}
	m.noteAgentCompaction(prepared)

	key := m.cacheKeyFromPrepared(raw, prepared)
	var cacheErr error
	if !skipCache && m.responseCache != nil && m.responseCache.Enabled() {
		// Without a way to tell accounts apart, one could get the other's
		// answer.
		if key.Account, cacheErr = m.cacheAccount(); cacheErr != nil {
			skipCache = true
		}
	}
	if !skipCache && m.responseCache != nil && m.responseCache.Enabled() && len(images) == 0 {
		entry, ok, err := m.responseCache.Get(key)
		if err != nil {
			cacheErr = err
		}
		if ok {
			m.addUserMessage(raw)
			m.session.AddAssistant(entry.Response)
			m.exit.replyCount++
			st := m.session.RecordUsage(provider.Usage{
				PromptTokens:     entry.PromptTokens,
				CompletionTokens: entry.CompletionTokens,
				TotalTokens:      entry.PromptTokens + entry.CompletionTokens,
				Estimated:        entry.Estimated,
			}, 0)
			m.lastTPS = st.TokensPerSec
			m.notice = "cached response"
			m.lastDebug = debugInfo{
				When: time.Now(), RawMessage: raw, Provider: m.prov.Name(), Model: m.model,
				PromptMode: m.effectivePromptMode(), Template: m.template, CacheStatus: "hit",
				Sections: prepared.composed.Sections, CtxDecision: prepared.decision, CacheKey: key,
				Estimate: prepared.estimate, MessageCount: len(prepared.composed.Messages),
				ToolCount: len(prepared.tools), ToolsHash: toolSpecsFingerprint(prepared.tools),
				SummaryActive: prepared.estimate.SummaryToken > 0,
				NativeTools:   m.useNativeTools(), WebEnabled: m.webOn, RAGEnabled: m.ragOn, Reasoning: m.effectiveReasoning(),
				MemoryHits: prepared.memoryHits, MemoryRetrieval: prepared.memoryDiag,
				PersonalAppsResult:  m.lastPersonalAppsResult,
				ToolCallDiagnostics: append([]provider.ToolCallDiagnostic(nil), m.toolCallDiagnostics...),
			}
			// The cached answer completed this run; run-scoped skills (which
			// were part of the key) deactivate like on a live final answer.
			m.endAgentRun()
			m.refreshViewport()
			return nil
		}
	}
	// Recovery feedback is controller-owned and applies to exactly one
	// prepared request. It is never stored in conversation history.
	m.toolRecoveryFeedback = ""
	req := m.buildRequestWithTools(prepared.composed.Messages, prepared.tools)
	if exceeded, reason := m.agentModelRequestBudgetExceeded("executor", prepared.estimate.Total, req.MaxTokens); exceeded {
		return m.terminateAgentModelRequestBudget(reason)
	}
	if cmd, ok := m.admitAgentEpisodeRequest(); !ok {
		return cmd
	}

	m.commitPrepared(prepared)
	m.addUserMessage(raw, images...)
	m.thinking = true
	m.streamBuf.Reset()
	m.reasoningLen = 0
	m.reasoningBuf.Reset()
	m.reasoningStart = time.Time{}
	m.reasoningEnd = time.Time{}
	m.filteredReasoningLen = 0
	m.progressText = ""
	m.resetThinkFilter()
	m.workingVerb = workingVerbs[rand.IntN(len(workingVerbs))]
	m.errText = ""
	if cacheErr != nil {
		m.errText = "cache read failed; provider request continued: " + cacheErr.Error()
	}
	m.refreshViewport()

	prof, _ := m.activeProfile()
	cacheStatus := "miss"
	if m.responseCache == nil || !m.responseCache.Enabled() {
		cacheStatus = "disabled"
	}
	if skipCache {
		cacheStatus = "bypass"
	}
	if cacheErr != nil && !skipCache {
		cacheStatus = "error"
	}
	m.lastDebug = debugInfo{
		When:          time.Now(),
		RawMessage:    raw,
		Provider:      m.prov.Name(),
		Model:         m.model,
		Profile:       prof.Name,
		PromptMode:    m.effectivePromptMode(),
		Template:      m.template,
		Sections:      prepared.composed.Sections,
		Skills:        m.activeSkillIDs(),
		CtxDecision:   prepared.decision,
		CacheStatus:   cacheStatus,
		CacheKey:      key,
		Temperature:   req.Temperature,
		MaxTokens:     req.MaxTokens,
		Stream:        req.Stream,
		Estimate:      prepared.estimate,
		MessageCount:  len(prepared.composed.Messages),
		ToolCount:     len(prepared.tools),
		ToolsHash:     toolSpecsFingerprint(prepared.tools),
		SummaryActive: prepared.estimate.SummaryToken > 0,
		NativeTools:   m.useNativeTools(), WebEnabled: m.webOn, RAGEnabled: m.ragOn, Reasoning: m.effectiveReasoning(),
		MemoryHits: prepared.memoryHits, MemoryRetrieval: prepared.memoryDiag,
		PersonalAppsResult:  m.lastPersonalAppsResult,
		ToolCallDiagnostics: append([]provider.ToolCallDiagnostic(nil), m.toolCallDiagnostics...),
	}

	return m.startRequest(req)
}

// dispatchToolResults sends a fenced round of tool results. It attaches
// ephemeral runtime references to the message created by dispatch. The field is consumed synchronously while
// dispatch builds the request, then restored so nested or later dispatches
// cannot inherit stale references.
func (m *Model) dispatchToolResults(raw string, refs []provider.MessageReference) tea.Cmd {
	previous := m.pendingMessageReferences
	m.pendingMessageReferences = append([]provider.MessageReference(nil), refs...)
	cmd := m.dispatchMessage(raw, nil, true)
	m.pendingMessageReferences = previous
	return cmd
}

func (m *Model) addUserMessage(raw string, images ...provider.Image) {
	if len(m.pendingMessageReferences) == 0 {
		m.session.AddUser(raw, images...)
		return
	}
	m.session.AddMessage(provider.Message{
		Role:       provider.RoleUser,
		Content:    raw,
		Images:     images,
		References: append([]provider.MessageReference(nil), m.pendingMessageReferences...),
	})
}

// activeToolSpecs returns the exact native snapshot offered to the next
// provider request. The HTTP registry mirrors this same visible set.
func (m *Model) activeToolSpecs() []provider.ToolSpec {
	if !m.useNativeTools() {
		return nil
	}
	return m.modelVisibleToolSpecs()
}

// sequentialThinkingAvailable reports whether sequential_thinking is offered:
// tools are on and tools.sequential_thinking.enabled is set.
func (m *Model) sequentialThinkingAvailable() bool {
	return m.toolsOn && m.toolRunner != nil && m.toolRunner.SequentialThinking
}

// eligibleToolSpecs is the authoritative full catalog the current session
// may use. Visibility can narrow this set but can never add to it.
func (m *Model) eligibleToolSpecs() []provider.ToolSpec {
	if !m.toolsOn || m.toolRunner == nil {
		return nil
	}
	specs := tools.Specs()
	if !m.entitiesEnabled() {
		filtered := specs[:0]
		for _, spec := range specs {
			if spec.Name != tools.ToolGetEntityDetails {
				filtered = append(filtered, spec)
			}
		}
		specs = filtered
	}
	if m.webOn {
		specs = append(specs, tools.WebSpecs()...)
	}
	if m.skillLoadAvailable() {
		specs = append(specs, tools.SkillSpecs()...)
	}
	if m.sequentialThinkingAvailable() {
		specs = append(specs, tools.ThinkingSpecs()...)
	}
	if m.personalApps != nil {
		specs = append(specs, tools.PersonalAppsSpecsFor(m.personalApps.Status().Operations)...)
	}
	specs = append(specs, mcpToolSpecs(m.mcpRegistry)...)
	if node, ok := m.graphNode(); ok {
		specs = slices.DeleteFunc(specs, func(s provider.ToolSpec) bool {
			return !slices.Contains(node.Tools, s.Name) || m.graphMCPBlocked(s.Name)
		})
		// A description that sends the model to a tool the node lacks would
		// point past its toolbox. The specs are fresh copies per call.
		for i := range specs {
			specs[i].Description, _ = tools.NodeSpecDescription(specs[i].Name, specs[i].Description, node.Tools)
		}
	}
	return specs
}

func (m *Model) modelVisibleToolSpecs() []provider.ToolSpec {
	eligible := m.eligibleToolSpecs()
	if _, ok := m.graphNode(); ok {
		return eligible // a node's few tools are all disclosed up front
	}
	if !m.toolDiscoveryActive(eligible) {
		// tool_search only searches hidden MCP schemas. With nothing hidden
		// it can return nothing useful, so offering it costs every request
		// its schema and tempts small models into a wasted round.
		visible := make([]provider.ToolSpec, 0, len(eligible))
		for _, spec := range eligible {
			if spec.Name != tools.ToolSearch {
				visible = append(visible, spec)
			}
		}
		return visible
	}
	visible := make([]provider.ToolSpec, 0, len(eligible))
	for _, spec := range eligible {
		if _, _, dynamic := tools.SplitMCPToolName(spec.Name); !dynamic || m.disclosedTools[spec.Name] {
			visible = append(visible, spec)
		}
	}
	return visible
}

// activeToolNames extracts just the names from a tool spec list, for callers
// (the agent verifier) that need to know what's available without the full
// JSON Schema parameter definitions.
func activeToolNames(specs []provider.ToolSpec) []string {
	if len(specs) == 0 {
		return nil
	}
	names := make([]string, len(specs))
	for i, spec := range specs {
		names[i] = spec.Name
	}
	return names
}

// effectiveReasoning resolves the reasoning mode: session override first,
// then config, normalizing anything unknown to "auto".
func (m *Model) effectiveReasoning() string {
	v := m.reasoningMode
	if v == "" {
		v = m.cfg.Chat.Reasoning
	}
	switch v {
	case "on", "off", "low", "medium", "high":
		return v
	}
	return "auto"
}

// buildRequest assembles a ChatRequest for the given messages under the
// current settings, offering native tool specs when enabled.
func (m *Model) buildRequest(messages []provider.Message) provider.ChatRequest {
	return m.buildRequestWithTools(messages, m.activeToolSpecs())
}

func (m *Model) buildRequestWithTools(messages []provider.Message, specs []provider.ToolSpec) provider.ChatRequest {
	reasoning := m.effectiveReasoning()
	if reasoning == "auto" {
		reasoning = ""
		// The embedded provider renders the model's own GGUF chat template
		// directly, with no separate host-level default (unlike LM Studio's
		// own "Enable Thinking" toggle, or a remote server's own default).
		// Omitting enable_thinking there is not neutral: a template that
		// only checks "enable_thinking is defined and enable_thinking"
		// (verified against Gemma 4's real metadata template) treats the
		// omitted variable as off. Use the model profile's ReasoningHint —
		// already correct for models known to default to thinking — so
		// "auto" resolves to the model's actual intended default instead of
		// always landing on off.
		if m.isEmbeddedProvider() {
			if prof, ok := m.activeProfile(); ok && prof.ReasoningHint {
				reasoning = "on"
			}
		}
	}
	return provider.ChatRequest{
		Model:       m.model,
		Messages:    messages,
		Temperature: m.effectiveTemperature(),
		TopP:        m.cfg.Chat.TopP,
		MaxTokens:   m.cfg.Chat.MaxTokens,
		Stream:      m.cfg.StreamEnabled(),
		Tools:       specs,
		Reasoning:   reasoning,
	}
}

// continueChat re-invokes the model after tool results were appended to the
// session (native function-calling protocol). No user message is added and
// the cache is not consulted: the conversation simply continues.
func (m *Model) continueChat() tea.Cmd {
	defer m.syncAgentDebug()
	if m.entities != nil {
		m.entities.BeginRequest()
	}
	m.bypassCache = false // consumed: continuations never touch the cache
	prepared, err := m.prepareRequest("", nil, true)
	if err != nil {
		m.errText = err.Error()
		m.failVerifiedRun(err)
		m.endAgentRun()
		m.refreshViewport()
		return m.persistAgentRun()
	}
	// Recovery feedback is controller-owned and applies to exactly one
	// prepared request. It is never stored in conversation history.
	m.toolRecoveryFeedback = ""
	req := m.buildRequestWithTools(prepared.composed.Messages, prepared.tools)
	if exceeded, reason := m.agentModelRequestBudgetExceeded("continuation", prepared.estimate.Total, req.MaxTokens); exceeded {
		return m.terminateAgentModelRequestBudget(reason)
	}
	if cmd, ok := m.admitAgentEpisodeRequest(); !ok {
		return cmd
	}
	m.commitPrepared(prepared)
	m.noteAgentCompaction(prepared)
	m.thinking = true
	m.streamBuf.Reset()
	m.reasoningLen = 0
	m.reasoningBuf.Reset()
	m.reasoningStart = time.Time{}
	m.reasoningEnd = time.Time{}
	m.filteredReasoningLen = 0
	m.progressText = ""
	m.resetThinkFilter()
	m.workingVerb = workingVerbs[rand.IntN(len(workingVerbs))]
	m.errText = ""
	m.refreshViewport()

	prof, _ := m.activeProfile()
	m.lastDebug = debugInfo{
		When:          time.Now(),
		RawMessage:    "(tool results continuation)",
		Provider:      m.prov.Name(),
		Model:         m.model,
		Profile:       prof.Name,
		PromptMode:    m.effectivePromptMode(),
		Template:      m.template,
		Sections:      prepared.composed.Sections,
		Skills:        m.activeSkillIDs(),
		CtxDecision:   prepared.decision,
		CacheStatus:   "bypass",
		Temperature:   req.Temperature,
		MaxTokens:     req.MaxTokens,
		Stream:        req.Stream,
		Estimate:      prepared.estimate,
		MessageCount:  len(prepared.composed.Messages),
		ToolCount:     len(prepared.tools),
		ToolsHash:     toolSpecsFingerprint(prepared.tools),
		SummaryActive: prepared.estimate.SummaryToken > 0,
		NativeTools:   m.useNativeTools(), WebEnabled: m.webOn, RAGEnabled: m.ragOn, Reasoning: m.effectiveReasoning(),
		MemoryHits: prepared.memoryHits, MemoryRetrieval: prepared.memoryDiag,
		PersonalAppsResult:  m.lastPersonalAppsResult,
		ToolCallDiagnostics: append([]provider.ToolCallDiagnostic(nil), m.toolCallDiagnostics...),
	}
	return m.startRequest(req)
}

// startRequest owns the streaming machinery for one provider request:
// inactivity watchdog, retries, and native-tools fallback.
func (m *Model) startRequest(req provider.ChatRequest) tea.Cmd {
	// A streaming reply can legitimately take many minutes on a slow local
	// model. A whole-request deadline would cut a healthy generation off
	// mid-answer, so network.timeout is treated as an *inactivity* window:
	// the watchdog fires only when no token has arrived for that long, and
	// handleStreamEvent resets it on every delta.
	idle := app.RequestTimeout(m.cfg.Network)
	ctx, gen, err := m.beginStream(m.agentContext(), idle)
	if err != nil {
		m.thinking = false
		m.errText = err.Error()
		m.complete(turnOutcomeExecutionFailure)
		m.failVerifiedRun(err)
		m.endAgentRun()
		m.refreshViewport()
		return m.persistAgentRun()
	}
	prov := m.prov
	netCfg := m.cfg.Network
	baseURL := m.cfg.ActiveBaseURL()
	// The caller has already charged the first attempt. Snapshot the remaining
	// allowance on the UI goroutine; the command never reads mutable run state.
	remainingAttempts := 0 // zero means this episode has no request ceiling
	if checkpoint := m.agentEpisodeCheckpoint(); checkpoint != nil && m.cfg.Agent.Yield.MaxEpisodeRequests > 0 {
		remainingAttempts = max(1, m.cfg.Agent.Yield.MaxEpisodeRequests-checkpoint.ExecutorRequests+1)
	}

	return func() tea.Msg {
		attempts := 1
		if netCfg.Retry.Enabled && netCfg.Retry.MaxAttempts > attempts {
			attempts = netCfg.Retry.MaxAttempts
		}
		fellBack := false
		pendingFallback := false
		fallbackAttempts := 0
		providerAttempts := 0
		var lastErr error
		for attempt := 1; attempt <= attempts; attempt++ {
			if remainingAttempts > 0 && providerAttempts >= remainingAttempts {
				return firstStreamMsg{ok: true, gen: gen, retries: providerAttempts - 1 - fallbackAttempts, toolsFellBack: fellBack, requestFailed: true, episodeBudgetExhausted: true}
			}
			if pendingFallback {
				fellBack = true
				fallbackAttempts++
				pendingFallback = false
			}
			providerAttempts++
			stream, err := prov.Chat(ctx, req)
			if err == nil {
				select {
				case ev, ok := <-stream:
					return firstStreamMsg{stream: stream, event: ev, ok: ok, retries: attempt - 1, toolsFellBack: fellBack, gen: gen}
				case <-ctx.Done():
					cause := context.Cause(ctx)
					if cause == nil {
						cause = ctx.Err()
					}
					cancelGen := gen
					if errors.Is(cause, context.Canceled) {
						// User cancellation already finalized the UI state. Mark
						// this synthetic first event stale so it cannot overwrite it.
						cancelGen--
					}
					return firstStreamMsg{stream: stream, event: provider.ChatEvent{Type: provider.EventError, Err: cause}, ok: true, retries: attempt - 1, toolsFellBack: fellBack, gen: cancelGen}
				}
			}
			// A backend without native tool support rejects the whole request;
			// retry immediately without the specs (the TUI then switches to
			// the fenced-block protocol for the rest of the session).
			if len(req.Tools) > 0 && ctx.Err() == nil && toolsRejectedError(err) {
				req.Tools = nil
				pendingFallback = true
				attempt--
				continue
			}
			lastErr = err
			if ctx.Err() != nil || !provider.RetryableError(err) {
				break
			}
			// No backoff when no further attempt can be admitted.
			if attempt == attempts || (remainingAttempts > 0 && providerAttempts >= remainingAttempts) {
				break
			}
			select {
			case <-ctx.Done():
				attempt = attempts // stop retrying after cancellation
			case <-time.After(app.RetryBackoff(netCfg)):
			}
		}
		budgetExhausted := remainingAttempts > 0 && providerAttempts >= remainingAttempts && ctx.Err() == nil && provider.RetryableError(lastErr)
		return firstStreamMsg{event: provider.ChatEvent{Type: provider.EventError, Err: friendlyError(lastErr, prov.Name(), baseURL)}, ok: true, gen: gen, retries: providerAttempts - 1 - fallbackAttempts, toolsFellBack: fellBack, requestFailed: true, episodeBudgetExhausted: budgetExhausted}
	}
}

// toolsRejectedError reports whether a chat error looks like the backend
// refusing native tool declarations (e.g. Ollama's "does not support tools",
// or an OpenAI-compatible 400 mentioning tools).
func toolsRejectedError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "tool") {
		return false
	}
	// A server rejecting a tool call's arguments in the history (Ollama
	// /v1 "invalid tool call arguments", llama.cpp "failed to parse tool
	// call arguments") is a request-content error, not proof that native
	// tools are unsupported; dropping the tool specs cannot fix it and must
	// not downgrade the session to the fenced protocol (audit P3-8).
	if strings.Contains(s, "tool call argument") {
		return false
	}
	return strings.Contains(s, "does not support") || strings.Contains(s, "not supported") ||
		strings.Contains(s, "status 400") || strings.Contains(s, "status 422") ||
		strings.Contains(s, "invalid")
}

// friendlyError converts raw network errors into actionable guidance.
func friendlyError(err error, providerName, baseURL string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") {
		return fmt.Errorf("cannot connect to %s at %s — check that the server is running or change the provider base_url (%v)",
			providerName, baseURL, err)
	}
	if strings.Contains(msg, "context deadline exceeded") {
		return fmt.Errorf("%s did not respond within the configured network.timeout — the model may still be loading (%v)", providerName, err)
	}
	return err
}
