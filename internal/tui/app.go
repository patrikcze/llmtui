// Package tui implements the full-screen Bubble Tea chat interface.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	zone "github.com/lrstanley/bubblezone/v2"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/cache"
	"github.com/patrikcze/llmtui/internal/chat"
	"github.com/patrikcze/llmtui/internal/clipboard"
	"github.com/patrikcze/llmtui/internal/config"
	"github.com/patrikcze/llmtui/internal/contextmgr"
	"github.com/patrikcze/llmtui/internal/entity"
	"github.com/patrikcze/llmtui/internal/harness"
	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/mcp"
	"github.com/patrikcze/llmtui/internal/memory"
	"github.com/patrikcze/llmtui/internal/memoryindex"
	"github.com/patrikcze/llmtui/internal/modelprofile"
	"github.com/patrikcze/llmtui/internal/personalapps"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/provider/mock"
	"github.com/patrikcze/llmtui/internal/rag"
	"github.com/patrikcze/llmtui/internal/skill"
	"github.com/patrikcze/llmtui/internal/terminalmath"
	"github.com/patrikcze/llmtui/internal/terminaltext"
	"github.com/patrikcze/llmtui/internal/toolapi"
	"github.com/patrikcze/llmtui/internal/tools"
	"github.com/patrikcze/llmtui/internal/tui/components"
	"github.com/patrikcze/llmtui/internal/tui/styles"
	"github.com/patrikcze/llmtui/internal/web"
)

// Options configures the chat UI.
type Options struct {
	// Harness is a session-local, explicitly adopted overlay; nil does no work.
	Harness    *harness.Snapshot
	Config     *config.Config
	Provider   provider.Provider
	Model      string
	ConfigPath string // path of the loaded config file, for /config

	// ResumeSession, when non-nil, seeds the new Model with a previously
	// saved session (messages, stats, name) instead of starting empty.
	// ResumeSessionName is the on-disk name it was loaded from. Set by
	// `llmtui chat --resume <name>` / `--continue`.
	ResumeSession     *history.Session
	ResumeSessionName string

	// InitialPrompt, when non-blank, is sent as the first user message once
	// the startup health check succeeds (`llmtui chat "<prompt>"`). See
	// initial_prompt.go.
	InitialPrompt string
}

// errStreamIdle is the cancellation cause when the inactivity watchdog fires:
// the server sent no token for network.timeout, so we treat the stream as
// stalled. Distinct from a user Esc (context.Canceled) so we can report why.
var errStreamIdle = errors.New("stream idle timeout")

// maxComposerContentRows keeps the textarea's visible height independent from
// its editable content length. Long prompts scroll after the layout cap.
const maxComposerContentRows = 10_000

type healthMsg struct {
	err      error
	provider string // which provider was checked, to discard stale results
	model    string
	capacity provider.ContextCapacity
	initial  bool // startup check: only then may we fall back to demo mode
}

type contextCapacityMsg struct {
	provider string
	model    string
	capacity provider.ContextCapacity
}

type providerClosedMsg struct {
	provider string
	err      error
}

type streamEventMsg struct {
	event provider.ChatEvent
	ok    bool
	// gen identifies which request this event belongs to (Model.streamGen at
	// dispatch time). After an Esc-cancel the abandoned stream still delivers
	// one final message that races the drain goroutine; without the stamp it
	// could be mistaken for an event of the *next* request and finish or
	// corrupt it (see handleStreamEvent's guard).
	gen int
	// requestFailed marks startRequest's own terminal error after its
	// pre-stream retry loop was exhausted. Such a failure already had its
	// bounded retries and is never replayed again as a mid-stream
	// interruption.
	requestFailed bool
}

type toolCallProbeMsg struct {
	report provider.ToolCallConformance
	err    error
}

type clipboardImageMsg struct {
	img provider.Image
	err error
}

type copyResultMsg struct {
	chars int
	label string // what was copied, for the confirmation notice (e.g. "last reply", "selection")
	err   error
}

type pendingAskUser struct {
	call tools.Call
}

// Model is the root Bubble Tea model for the chat screen.
type Model struct {
	harnessSnapshot *harness.Snapshot
	cfg             *config.Config
	theme           styles.Theme
	prov            provider.Provider
	model           string
	session         *chat.Session
	episode         *history.Episode
	renderer        *glamour.TermRenderer
	turnRuntime
	// entities is ephemeral session runtime state. It is never serialized as
	// history, memory, cache content, or agent-run state.
	entities             *entity.Registry
	entityStorageWarning string

	viewport viewport.Model
	input    textarea.Model
	spinner  spinner.Model

	width, height        int
	ready                bool
	connected            bool
	demoMode             bool
	thinking             bool
	streamBuf            strings.Builder
	reasoningBuf         strings.Builder
	reasoningStart       time.Time // zero until the first reasoning byte of the current turn
	reasoningEnd         time.Time // zero until the first visible-answer byte after reasoning
	lastTPS              float64
	errText              string
	reasoningLen         int // chars of "thinking" streamed before the visible answer
	filteredReasoningLen int
	progressText         string
	thinkFilter          *provider.ThinkFilter
	showReasoning        bool
	reasoningDisplaySet  bool
	attachments          []provider.Image
	// pendingMessageReferences is consumed synchronously by dispatch when a
	// fenced tool-result message is appended. References remain controller
	// metadata and never enter the provider wire payload or persisted history.
	pendingMessageReferences []provider.MessageReference
	frame                    int
	renderWidth              int
	mouseEnabled             bool
	// transcriptCache holds the last rendered settled history, reused across
	// refreshViewport calls whose transcriptCacheKey is unchanged (see
	// settledTranscriptCached).
	transcriptCache      string
	transcriptCacheKey   transcriptCacheKey
	transcriptCacheValid bool
	// transcriptViewportCache is the settled transcript after the outer
	// width-constraining Lip Gloss render. Keeping this separately from the
	// semantic settledTranscript cache means a live delta only width-renders
	// the live tail; the immutable history is not walked again before it is
	// handed to the viewport.
	transcriptViewportCache      string
	transcriptViewportLines      []string
	transcriptViewportCacheKey   transcriptCacheKey
	transcriptViewportCacheValid bool
	// agentCards are display-only agent run cards (agent_run_card.go);
	// agentCardRevision invalidates both transcript render caches.
	agentCards        []agentRunCard
	agentCardRevision int
	// Click-drag text selection over the chat transcript (see selectionState).
	sel         selectionState
	notice      string
	overlayOpen bool
	// modal draws the open overlay as a centered dialog (see modal.go).
	modal modalState
	// probes holds the /providers dialog's provider checks (modal_views.go).
	probes providerProbeState
	// transcriptFocused is the F6 keyboard-only transcript navigation mode:
	// while true, paging keys scroll the chat viewport instead of reaching
	// the composer. See the tea.KeyPressMsg case in Update.
	transcriptFocused bool
	// overlayRender rebuilds the currently open static overlay's content at
	// the model's current width; resize() re-invokes it so overlays reflow
	// instead of staying stale (picker overlays reflow via renderPicker
	// instead, keyed on m.picker.pickerKind).
	overlayRender func() string
	// picker holds the arrow-key picker overlay state (see pickerState).
	picker pickerState
	// usageState holds the /usage overlay's cached data and range selection
	// (see usageOverlayState).
	usageState usageOverlayState
	// visionInfoByID caches model metadata from the last successful ListModels
	// call, so the paste-image gate can use provider.ResolveVision even after
	// the model picker overlay closes and clears picker.pickerModels.
	visionInfoByID  map[string]provider.ModelInfo
	suggest         suggestState         // slash-command autocomplete dropdown
	composerHistory composerHistoryState // Up/Down recall of submitted input (see composerHistoryState)
	queue           messageQueueState    // messages sent while busy (see message_queue.go)
	initialPrompt   string               // CLI prompt held until the startup health check (initial_prompt.go)
	historyDir      string
	sessionName     string
	operationLog    *history.OperationLog
	operationLogErr error
	inputLines      int
	layout          layoutMetrics
	ctrlCAt         time.Time
	quitting        bool

	// Exit summary bookkeeping, reported after the TUI closes (see
	// exitSummaryState).
	exit exitSummaryState

	// Workspace tools (list/read/write/run under the launch directory).
	toolsOn          bool
	toolsAutoApprove bool // explicit config or /tools auto override
	approvalPolicy   capabilityPolicy
	toolsNative      bool // current provider/model may offer native function calling
	// nativeToolRejections is learned negative capability state keyed by
	// provider+model. One incapable model must not disable native tools for a
	// different model or provider for the rest of the session.
	nativeToolRejections map[string]bool
	// nativeToolMalformed counts turns, per provider+model, in which a native
	// tool call could not be parsed. The first suspends native calling for
	// that turn only (nativeToolsSuspended); a repeat in a later turn is a
	// pattern and rejects native calling for the session.
	nativeToolMalformed  map[string]int
	nativeToolsSuspended bool
	toolsShowOutput      bool         // show full tool output instead of one-line summaries
	toolOutputExpanded   map[int]bool // per-message overrides of toolsShowOutput
	toolOutputRevision   int          // invalidates both transcript render caches
	toolRunner           *tools.Runner
	toolOK               int         // executed tool calls (exit summary)
	toolErr              int         // failed or denied tool calls (exit summary)
	webOn                bool        // web tools (web_search/web_fetch) enabled
	webClient            *web.Client // shared web client; nil if the runner is unavailable
	webSnapshots         *webSnapshotStore
	webRefreshEpoch      uint64

	// Optional Apple Mail/Calendar integration (disabled by default; see
	// personal_apps.go). personalApps is nil unless personal_apps.enabled is
	// configured; the Service enforces its own scope/connection/approval
	// regardless of what the TUI does, but the TUI still owns the human
	// connect/disconnect commands and the change_apply approval gate.
	personalApps *personalapps.Service
	// personalAppsApprovals is the in-process ApprovalChecker: a human
	// approving a change_apply prompt records it here, bound to that exact
	// plan digest. The separate durable mutation ledger records effect intent
	// and outcome across sessions; approval itself intentionally remains a
	// fresh, live human decision for each plan.
	personalAppsApprovals *personalapps.ApprovalLedger
	// personalAppsPrivate is sticky for the life of the session once any
	// personal_apps read has occurred: it disables response cache read/write
	// and session/episode auto-save (see saveSession and dispatch's
	// skipCache). Disconnecting an adapter does not clear it — content
	// already in the conversation does not become safe to persist because
	// the app was disconnected afterward.
	//
	// It is an atomic.Bool rather than a plain bool because the Service's
	// PrivacyGate callback runs on whatever goroutine executes the tool
	// batch (see tools.Runner.ExecuteContext), not the Bubble Tea Update
	// goroutine every other Model field assumes.
	personalAppsPrivate atomic.Bool

	// Optional local RAG (disabled by default).
	ragOn      bool         // retrieval enabled for the current session
	ragIndex   *rag.Index   // loaded/built workspace index; nil until indexed
	ragStore   *rag.Store   // persistence for the index; nil if index_path unresolved
	ragRoot    string       // workspace root the index was built from
	ragBuiltAt time.Time    // when the loaded index was built
	ragLast    []rag.Result // snippets retrieved for the last dispatch (/debug, /rag)

	// Skills: declarative task-instruction packages. The manager owns
	// discovery, validation, and run/session activation state; it is
	// mutex-protected because skill_load executes on tool goroutines.
	skillMgr *skill.Manager
	// workspaceSkillApprovals records explicit per-session opt-ins for
	// workspace-sourced skill content. Keys include the content hash so a
	// changed SKILL.md is never covered by an earlier approval.
	workspaceSkillApprovals map[string]bool

	// Optional MCP servers (config/interfaces only; no transport wired yet).
	mcpRegistry *mcp.Registry
	workingVerb string // footer verb for the current request ("Ideating", …)

	statusLines int  // status bar rows (1, or 2 when wrapped on narrow terminals)
	bypassCache bool // skip the response cache for the next dispatch
	// toolCallSeq feeds tools.EnsureToolCallIDs so generated tool-call IDs
	// stay unique across every round of a session.
	toolCallSeq int
	// invocationEpoch and replySeq number accepted replies for the operation
	// journal. The epoch is random per process, so numbering that restarts
	// after a resume never matches an earlier run's records.
	invocationEpoch string
	replySeq        int
	// disclosedTools is the bounded task-local set selected by tool_search.
	// Names are revalidated against the live eligible catalog on every use.
	disclosedTools     map[string]bool
	disclosedToolOrder []string
	// pendingAsk is a controller-owned pause requested by ask_user. It is
	// deliberately separate from pendingCalls, which is authorization UI.
	pendingAsk *pendingAskUser

	// Local-LLM experience helpers.
	responseCache *cache.Cache
	memStore      *memory.Store
	projectStore  *memoryindex.ProjectStore
	projectID     string
	memEnabled    bool
	promptMode    string // "" = follow template/config
	profileMode   string // "auto" or a profile name
	profiles      []modelprofile.Profile
	template      string
	reasoningMode string // session override: auto/on/off or GPT-OSS low/medium/high
	summary       string
	// agentContextSummary is a bounded in-memory record of the last
	// agent-scoped summary committed to a provider request. It is never saved
	// or used as agent state.
	agentContextSummary  agentScopedSummary
	ctxStrategy          string
	ctxUsed              int
	ctxWindow            int
	contextCapacity      provider.ContextCapacity
	contextCapacityModel string
	// contextCapacityRechecked names the provider and model already probed
	// again after a reply (see recheckContextCapacity).
	contextCapacityRechecked  string
	lastUserMsg               string
	lastImages                []provider.Image
	visionCapture             *visionCaptureState
	visionCaptureGeneration   uint64
	visionObservationIDs      map[string]entity.ID
	visionObservationAttempts map[string]bool
	visionObservationOrder    []string
	visionObservationStatus   string
	afterVisionCapture        bool
	lastDebug                 debugInfo
	// toolCallDiagnostics is intentionally process-local and content-free. It
	// survives native tool continuations so /debug last can show one complete
	// call/result lifecycle, but starts fresh for a new user turn.
	toolCallDiagnostics []provider.ToolCallDiagnostic
	// toolRecoveryFeedback is a one-request protocol reminder after a dropped
	// pseudo-call. It never contains model output or arguments.
	toolRecoveryFeedback string
	// observedFileVersions contains versions the model has actually received
	// in a delivered tool-result message. It is deliberately controller-only
	// state and is never persisted or sent as prompt text.
	observedFileVersions map[string]observedFileVersion
	pendingVersionPins   []entity.ID
	// lastPersonalAppsResult survives a lastDebug reset (every request-prep
	// path replaces lastDebug wholesale); each debugInfo{} construction site
	// copies it back in. See sendToolResults.
	lastPersonalAppsResult string
	debugMode              bool
	keys                   keyInspectorState // /keys interactive inspector overlay
	cfgPath                string

	// Optional bounded verified loop. The implementation lives in
	// agent_loop.go so ordinary chat remains a direct compatibility path.
	agentOn   bool
	graph     *graphState
	agentLoop *agentLoopState

	// decisionShadow is the optional Laya MLX decision-engine wiring, nil
	// unless cfg.DecisionEngine.Enabled. SHADOW-ONLY: read by
	// dispatchAgentDecisionShadow, never by any authoritative agent-decision
	// path. See internal/tui/agent_decision_shadow.go.
	decisionShadow        *decisionShadowService
	decisionShadowMetrics agentDecisionShadowMetrics
	// criterionAssessmentMetrics backs the Phase 3 evaluation-only criterion
	// shadow. It is session-scoped and content-free; no measurement is read by
	// the agent controller.
	criterionAssessmentMetrics criterionAssessmentMetrics

	// preVerifierCorrelations/preVerifierShadowMetrics/preVerifierShadowSamples
	// back the pre-verifier counterfactual shadow (Phase 2) — see
	// agent_decision_shadow.go. Same SHADOW-ONLY contract as decisionShadow*
	// above: read only by pre-verifier shadow bookkeeping, never by any
	// authoritative path.
	preVerifierCorrelations  map[string]*preVerifierCorrelation
	preVerifierShadowMetrics preVerifierShadowMetrics
	preVerifierShadowSamples []preVerifierSample
	// preVerifierSequence is a monotonic insertion counter for
	// preVerifierCorrelations, used only for deterministic true-oldest
	// bounded eviction — see evictOldestPreVerifierCorrelation.
	preVerifierSequence int
	// yieldShadowCorrelations/yieldShadowMetrics/yieldShadowSamples back the
	// optional Phase 7 Laya observation. They are session-local, bounded, and
	// never read by the agent controller.
	yieldShadowCorrelations map[string]*agentYieldShadowCorrelation
	yieldShadowMetrics      agentYieldShadowMetrics
	yieldShadowSamples      []agentYieldShadowSample
	yieldShadowLast         agentYieldShadowSample
}

// New builds the chat model.
func New(opts Options) *Model {
	// Idempotent: safe to call from every New() (production and tests
	// alike) even though the real Program only ever runs once. Every
	// zone.Mark/Scan/Get call panics if the global manager was never
	// initialized, so this has to happen before any of them can run.
	zone.NewGlobal()

	t := styles.ByName(opts.Config.UI.Theme)

	ta := textarea.New()
	ta.Placeholder = "Ask anything… (/ for commands, Enter to send)"
	ta.Prompt = "┃ "
	ta.CharLimit = 0
	ta.DynamicHeight = true
	ta.MinHeight = 1
	// MaxHeight controls the visible composer; MaxContentHeight separately
	// permits longer prompts to scroll once that visible cap is reached.
	ta.MaxContentHeight = maxComposerContentRows
	ta.SetHeight(1)
	ta.ShowLineNumbers = false
	// textarea.New() defaults to DefaultDarkStyles() unconditionally; v1's
	// equivalent defaults used AdaptiveColor throughout, so replace them
	// with the light/dark pair actually resolved for this terminal.
	taStyles := textarea.DefaultStyles(styles.IsDark())
	taStyles.Focused.CursorLine = lipgloss.NewStyle()
	// The textarea is only ever focused in this single-composer TUI (never
	// blurred), so only the Focused state needs to follow the chosen theme
	// instead of Bubbles' built-in dark/light defaults.
	taStyles.Focused.Text = lipgloss.NewStyle().Foreground(t.Text)
	taStyles.Focused.Prompt = lipgloss.NewStyle().Foreground(t.Accent)
	taStyles.Focused.Placeholder = lipgloss.NewStyle().Foreground(t.Faint)
	ta.SetStyles(taStyles)
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = t.Spinner

	cfg := opts.Config

	profileMode := "auto"
	if cfg.Chat.ModelProfile != "" {
		profileMode = cfg.Chat.ModelProfile
	}

	ctxStrategy := cfg.Context.Strategy
	if !contextmgr.ValidStrategy(ctxStrategy) {
		ctxStrategy = contextmgr.StrategyAuto
	}

	m := &Model{
		cfg:                       opts.Config,
		harnessSnapshot:           opts.Harness,
		theme:                     t,
		prov:                      opts.Provider,
		model:                     opts.Model,
		session:                   chat.NewSession(opts.Config.Chat.SystemPrompt),
		input:                     ta,
		spinner:                   sp,
		mouseEnabled:              true,
		sessionName:               history.NewSessionName(time.Now()),
		inputLines:                1,
		exit:                      exitSummaryState{startedAt: time.Now()},
		turnRuntime:               newTurnRuntime(cfg.Tools.NoProgress.Threshold, ""),
		entities:                  entity.NewRegistry(entity.Limits{}),
		entityStorageWarning:      "",
		visionObservationIDs:      make(map[string]entity.ID),
		visionObservationAttempts: make(map[string]bool),
		webSnapshots:              newWebSnapshotStore(nil),

		memEnabled:    cfg.Memory.Enabled,
		profileMode:   profileMode,
		ctxStrategy:   ctxStrategy,
		cfgPath:       opts.ConfigPath,
		toolsOn:       cfg.Tools.Enabled,
		agentOn:       cfg.Agent.Enabled,
		showReasoning: cfg.UI.ShowReasoning,

		toolsAutoApprove:     cfg.Tools.Approve == "auto",
		nativeToolRejections: make(map[string]bool),
	}
	m.resetNativeToolMode()
	m.rebuildFromConfig()
	if m.entityStorageWarning != "" {
		m.notice = m.entityStorageWarning
	}
	if opts.ResumeSession != nil {
		m.adoptSession(opts.ResumeSessionName, *opts.ResumeSession)
		m.notice = fmt.Sprintf("resumed %s (%d messages, %s/%s)",
			opts.ResumeSessionName, len(opts.ResumeSession.Messages),
			opts.ResumeSession.Provider, opts.ResumeSession.Model)
	}
	m.setInitialPrompt(opts.InitialPrompt)
	return m
}

// adoptSession replaces the running conversation with a previously saved
// one: its messages, token totals, and name (so subsequent saves update the
// same file instead of creating a new one), and clears the session summary
// since it described the old conversation. Used by /history load and by
// --resume/--continue at startup.
func (m *Model) adoptSession(name string, s history.Session) {
	m.session.SetMessages(s.Messages)
	m.resetToolOutput()
	m.resetAgentRunCards()
	m.session.ResetUsage()
	m.session.TotalPromptTokens = s.Prompt
	m.session.TotalCompletionTokens = s.Reply
	m.session.AnyEstimated = s.Estimated
	m.sessionName = name
	m.episode = cloneEpisode(s.Episode)
	m.configureOperationLog()
	m.summary = ""
	m.resetEntities()
	m.workspaceSkillApprovals = nil
	m.approvalPolicy.Clear()
	// Restore session-scoped skills, re-resolving each against the current
	// registry. Missing or changed skills are surfaced, never substituted.
	if m.skillMgr != nil {
		if warns := m.skillMgr.RestoreSession(s.Skills); len(warns) > 0 {
			m.errText = "skills: " + strings.Join(warns, "; ")
		}
	}
}

func newEntityRegistry(cfg *config.Config) (*entity.Registry, string) {
	limits := entity.Limits{
		MaxEntities:       cfg.Entities.MaxSessionEntities,
		MaxPayloadBytes:   cfg.Entities.MaxPayloadBytes,
		MaxTotalPayload:   cfg.Entities.MaxTotalPayloadBytes,
		MaxFullExpansions: cfg.Entities.MaxFullExpansions,
		MaxBodyBytes:      cfg.Entities.MaxOutputBytes,
		MaxTotalBodyBytes: cfg.Entities.MaxTotalOutputBytes,
	}
	root := cfg.Entities.OutputStoragePath
	if root != "" {
		if expanded, err := history.ExpandHome(root); err == nil {
			root = expanded
		}
	}
	registry, err := entity.NewRegistryWithStorage(limits, entity.StorageOptions{
		Mode: cfg.Entities.OutputStorage, Root: root, MaxBytes: cfg.Entities.MaxTotalOutputBytes,
	})
	if err == nil {
		return registry, ""
	}
	return entity.NewRegistry(limits), fmt.Sprintf("entity disk storage unavailable; using memory: %v", err)
}

// rebuildFromConfig (re)derives the components that mirror the config:
// history dir, response cache, memory store, and model profiles. It runs at
// startup and after /config reload; session-scoped choices the user made at
// runtime (/profile, /context strategy, /memory on|off) are left alone.
func (m *Model) rebuildFromConfig() {
	cfg := m.cfg
	m.entities, m.entityStorageWarning = newEntityRegistry(cfg)
	if m.entityStorageWarning != "" {
		m.notice = m.entityStorageWarning
	}
	m.resetVisionObservations()
	if !m.reasoningDisplaySet {
		m.showReasoning = cfg.UI.ShowReasoning
	}

	m.historyDir = ""
	if cfg.Chat.SaveHistory && cfg.Chat.HistoryDir != "" {
		if dir, err := history.ExpandHome(cfg.Chat.HistoryDir); err == nil {
			m.historyDir = dir
		}
	}
	m.configureOperationLog()

	m.responseCache = nil
	if dir, err := history.ExpandHome(cfg.Cache.Path); err == nil && dir != "" {
		ttl, _ := time.ParseDuration(cfg.Cache.TTL)
		m.responseCache = cache.New(dir, ttl, cfg.Cache.MaxSizeMB, cfg.Cache.Enabled)
	}

	m.memStore = nil
	m.projectStore = nil
	m.projectID = ""
	if path, err := history.ExpandHome(cfg.Memory.Path); err == nil && path != "" {
		m.memStore = memory.NewStore(path, cfg.Memory.MaxSnippets)
		if wd, wdErr := os.Getwd(); wdErr == nil {
			project, projectErr := memoryindex.ResolveProject(wd)
			if projectErr != nil {
				m.errText = projectErr.Error()
			} else {
				projectDir := filepath.Join(filepath.Dir(path), "memory", "projects")
				store, storeErr := memoryindex.NewProjectStore(projectDir, project.ID)
				if storeErr != nil {
					m.errText = storeErr.Error()
				} else {
					m.projectStore = store
					m.projectID = project.ID
				}
			}
		}
	}

	m.toolRunner = nil
	if wd, err := os.Getwd(); err == nil {
		m.toolRunner = tools.NewRunner(wd, cfg.Tools.MaxFileKB)
		m.toolRunner.SetDefaultReadLines(cfg.Tools.Read.DefaultLines)
		m.toolRunner.SetSearchCaptureEnabled(m.outputStorageEnabled())
		m.toolRunner.SequentialThinking = cfg.Tools.SequentialThinking.Enabled
		// Always wired, independent of entities.enabled/output_storage: the
		// registry itself always exists (see m.entities above), and
		// read_file's resource_id path against an empty/disabled registry
		// already fails cleanly (resource_unavailable) with nothing ever
		// published to it — there is no separate "disabled" state for the
		// adapter itself to represent.
		m.toolRunner.Resources = newResourceAdapter(m.entities)
		m.webSnapshots.registry = m.entities
		m.toolRunner.WebSnapshots = m.webSnapshots
		if d, err := time.ParseDuration(cfg.Tools.CommandTimeout); err == nil && d > 0 {
			m.toolRunner.CommandTimeout = d
		}
		m.toolRunner.Isolation = cfg.Tools.Isolation.Policy()
		if tz := strings.TrimSpace(cfg.Context.Timezone); tz != "" {
			// An unloadable name is not silently downgraded here: the collector
			// returns a clear error for kind=time, and `llmtui doctor` flags it.
			m.toolRunner.LocalContext = tools.NewLocalContextCollector(wd, tools.WithTimezone(tz))
		}
		g := cfg.Tools.Guardrails
		m.toolRunner.Guardrails = tools.GuardrailPolicy{
			BlockGitDirWrites:             g.BlockGitDirWrites,
			BlockSymlinkEscape:            g.BlockSymlinkEscape,
			ProtectSecretFiles:            g.ProtectSecretFiles,
			ProtectShellStartupFiles:      g.ProtectShellStartupFiles,
			RequireApprovalForSecretReads: g.RequireApprovalForSecretReads,
		}
		wcfg := cfg.Tools.Web
		wtimeout, err := time.ParseDuration(wcfg.Timeout)
		if err != nil || wtimeout <= 0 {
			wtimeout = 20 * time.Second
		}
		m.webClient = web.NewClient(wtimeout, wcfg.MaxPageKB)
		m.toolRunner.WebMaxResults = wcfg.MaxResults
		m.webOn = wcfg.Enabled
		if m.webOn {
			m.toolRunner.Web = m.webClient
		}

		// Optional Apple Mail/Calendar integration: off by default, and
		// rebuilt fresh from config like the runner and web client above.
		// Rebuilding drops any live connection/prepared-plan state — the
		// same tradeoff every other subsystem here already accepts on a
		// config reload. Both adapters remain inert at construction time;
		// Calendar needs an explicitly configured EventKit companion path.
		m.personalApps = nil
		m.toolRunner.PersonalApps = nil
		if pcfg := cfg.PersonalApps; pcfg.Enabled {
			if m.personalAppsApprovals == nil {
				m.personalAppsApprovals = personalapps.NewApprovalLedger(nil)
			}
			limits := personalAppsLimitsFromConfig(pcfg.Limits)
			var mailBackend personalapps.MailBackend
			if pcfg.Mail.Enabled {
				// NewMailBackend returns nil on non-darwin builds regardless
				// of this gate; on darwin it is still gated on Mail being
				// enabled specifically, so enabling only Calendar never
				// launches the Mail bridge.
				mailBackend = personalapps.NewMailBackend(personalapps.MailBackendOptions{Timeout: limits.ReadTimeout})
			}
			var calendarBackend personalapps.CalendarBackend
			if pcfg.Calendar.Enabled {
				calendarBackend = personalapps.NewCalendarBackend(personalapps.CalendarBackendOptions{
					HelperPath: pcfg.Calendar.HelperPath,
					Timeout:    limits.ReadTimeout,
				})
			}
			// Mutators are gated on mutations.enabled specifically, on top of
			// each adapter's own gate: enabling Mail/Calendar reads must never
			// by itself turn on the ability to write. personalapps.NewMutator
			// returns nil when both halves are nil, so change_apply still
			// reports ErrUnsupportedPlatform exactly as it did before any
			// mutator existed, rather than a non-nil Mutator that fails every
			// call.
			var mailMutator, calendarMutator personalapps.Mutator
			if pcfg.Mutations.Enabled {
				if pcfg.Mail.Enabled {
					mailMutator = personalapps.NewMailMutator(personalapps.MailBackendOptions{Timeout: limits.MutationTimeout})
				}
				if pcfg.Calendar.Enabled {
					calendarMutator = personalapps.NewCalendarMutator(personalapps.CalendarBackendOptions{
						HelperPath: pcfg.Calendar.HelperPath,
						Timeout:    limits.MutationTimeout,
					})
				}
			}
			journal, journalErr := personalAppsJournalFromConfig(pcfg.Mutations)
			if journalErr != nil {
				m.errText = "personal_apps: " + journalErr.Error()
			} else {
				svc, err := personalapps.New(personalapps.Options{
					Scope:       personalAppsScopeFromConfig(pcfg),
					Limits:      limits,
					Mail:        mailBackend,
					Calendar:    calendarBackend,
					Mutator:     personalapps.NewMutator(mailMutator, calendarMutator),
					Journal:     journal,
					Approvals:   m.personalAppsApprovals,
					PrivacyGate: m.enterPersonalAppsPrivateSession,
				})
				if err != nil {
					m.errText = "personal_apps: " + err.Error()
				} else {
					m.personalApps = svc
					m.toolRunner.PersonalApps = svc
				}
			}
		}
	}

	// Optional RAG: prepare the store and load any existing index. Nothing is
	// indexed here; the user runs /rag index. Retrieval stays off unless both
	// the feature and the workspace are enabled in config.
	m.ragStore = nil
	m.ragIndex = nil
	m.ragRoot = ""
	m.ragBuiltAt = time.Time{}
	if dir, err := history.ExpandHome(cfg.RAG.IndexPath); err == nil && dir != "" {
		// The store is scoped to the configured workspace: an index built
		// for another project must never feed this project's prompts.
		m.ragStore = rag.NewStore(dir).ForRoot(m.ragWorkspaceRoot())
		if idx, root, builtAt, lerr := m.ragStore.Load(); lerr != nil {
			m.errText = lerr.Error()
		} else if idx != nil {
			m.ragIndex = idx
			m.ragRoot = root
			m.ragBuiltAt = builtAt
		}
	}
	m.ragOn = cfg.RAG.Enabled && cfg.RAG.Workspace.Enabled

	// Skills: discover skill and plugin packages from local directories.
	// Discovery only parses files — nothing runs and nothing is activated.
	// The manager is created once so runtime activations (/skills use,
	// model-driven skill_load) survive a /config reload.
	if m.skillMgr == nil {
		m.skillMgr = skill.NewManager(skillOptionsFromConfig(cfg))
	} else {
		m.skillMgr.Configure(skillOptionsFromConfig(cfg))
	}
	m.syncSkillLoader()

	// MCP: build the registry from config with the stdio transport. Nothing
	// is started here — a server is only launched when the user connects it
	// (/mcp connect), which runs the server's configured command.
	m.mcpRegistry = mcp.NewRegistry(mcpServerConfigs(cfg.MCP), mcp.StdioFactory())

	// Config-defined profiles are matched before built-ins.
	profiles := make([]modelprofile.Profile, 0, len(cfg.ModelProfiles)+4)
	for name, pc := range cfg.ModelProfiles {
		profiles = append(profiles, modelprofile.Profile{
			Name:                 name,
			Match:                pc.Match,
			ContextWindow:        pc.ContextWindow,
			PreferredTemperature: pc.PreferredTemperature,
			SupportsJSONMode:     pc.SupportsJSONMode,
			PromptStyle:          pc.PromptStyle,
			ReasoningHint:        pc.ReasoningHint,
		})
	}
	m.profiles = append(profiles, modelprofile.BuiltIn()...)
	m.configureAgentLoop()
	m.configureGraph()
	m.configureDecisionShadow()
}

// configureOperationLog keeps crash recovery independent from transcript
// saving: disabling chat.save_history must not make tool side effects
// unrecorded. The configured history root is reused when present; otherwise
// a private user-config location is used.
func (m *Model) configureOperationLog() {
	m.operationLog = nil
	m.operationLogErr = nil
	dir := strings.TrimSpace(m.cfg.Chat.HistoryDir)
	if dir == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			m.operationLogErr = fmt.Errorf("resolve operation log directory: %w", err)
			return
		}
		dir = filepath.Join(configDir, "llmtui", "history")
	}
	expanded, err := history.ExpandHome(dir)
	if err != nil {
		m.operationLogErr = err
		return
	}
	m.operationLog, m.operationLogErr = history.OpenOperationLog(expanded, m.sessionName)
}

// sessionRecord builds the persistable form of the current session.
// Session-scoped skill activations are saved as references (ID, scope,
// version, hash, source); run-scoped activations are never persisted.
func (m *Model) sessionRecord() history.Session {
	prof, _ := m.activeProfile()
	var skills []skill.Ref
	if m.skillMgr != nil {
		skills = m.skillMgr.SessionRefs()
	}
	return history.Session{
		Provider:   m.prov.Name(),
		Model:      m.model,
		Template:   m.template,
		PromptMode: m.effectivePromptMode(),
		Profile:    prof.Name,
		ProjectID:  m.projectID,
		Messages:   m.persistableMessages(),
		Prompt:     m.session.TotalPromptTokens,
		Reply:      m.session.TotalCompletionTokens,
		Estimated:  m.session.AnyEstimated,
		Episode:    cloneEpisode(m.episode),
		Skills:     skills,
	}
}

func cloneEpisode(episode *history.Episode) *history.Episode {
	if episode == nil {
		return nil
	}
	clone := *episode
	clone.Artifacts = append([]string(nil), episode.Artifacts...)
	clone.Checks = append([]string(nil), episode.Checks...)
	clone.Unresolved = append([]string(nil), episode.Unresolved...)
	return &clone
}

// Init starts the spinner (unless animations are disabled — then nothing
// ticks and idle re-renders cost exactly zero) and kicks off the provider
// health check.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{textarea.Blink, m.checkHealth(true)}
	if m.cfg.UI.Animations {
		cmds = append(cmds, m.spinner.Tick)
	}
	return tea.Batch(cmds...)
}

func (m *Model) checkHealth(initial bool) tea.Cmd {
	prov := m.prov
	model := m.model
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		err := prov.HealthCheck(ctx)
		var capInfo provider.ContextCapacity
		if err == nil {
			capInfo, _ = provider.ProbeContextCapacity(ctx, prov, model)
		}
		return healthMsg{err: err, provider: prov.Name(), model: model, capacity: capInfo, initial: initial}
	}
}

// recheckContextCapacity probes again, once per provider and model, after the
// first reply that ends while the capacity is still unconfirmed. A server
// such as LM Studio loads a model on its first request, so a probe at startup
// cannot see the loaded context length yet.
func (m *Model) recheckContextCapacity(msg tea.Msg) tea.Cmd {
	replied := false
	switch msg := msg.(type) {
	case streamEventMsg:
		replied = msg.ok && msg.event.Type == provider.EventDone
	case graphPlannedMsg:
		// A plan that failed validation still came from a loaded model.
		replied = msg.err == nil || msg.out.Used.ModelRequests > 0
	}
	if !replied || m.prov == nil || m.contextCapacity.Authoritative {
		return nil
	}
	key := m.prov.Name() + "\x00" + m.model
	if m.contextCapacityRechecked == key {
		return nil
	}
	m.contextCapacityRechecked = key
	return m.probeContextCapacityCmd()
}

func (m *Model) probeContextCapacityCmd() tea.Cmd {
	if m.prov == nil || m.demoMode || !m.connected {
		return nil
	}
	prov := m.prov
	model := m.model
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		capInfo, _ := provider.ProbeContextCapacity(ctx, prov, model)
		return contextCapacityMsg{provider: prov.Name(), model: model, capacity: capInfo}
	}
}

func waitForEvent(stream <-chan provider.ChatEvent, gen int) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-stream
		return streamEventMsg{event: ev, ok: ok, gen: gen}
	}
}

// Update handles all Bubble Tea messages.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(queueDrainMsg); ok {
		return m, m.drainQueue()
	}
	wasBusy := m.busy()
	model, cmd := m.update(msg)
	if next := m.advanceGraph(); next != nil {
		cmd = tea.Batch(cmd, next)
	}
	if probe := m.recheckContextCapacity(msg); probe != nil {
		cmd = tea.Batch(cmd, probe)
	}
	if drain := m.afterQueueUpdate(msg, wasBusy); drain != nil {
		cmd = tea.Batch(cmd, drain)
	}
	return model, cmd
}

// update is Update without the message-queue bookkeeping (see
// message_queue.go), which must run after every message whatever path
// handled it.
func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// A pending tool approval owns the keyboard until answered.
	if len(m.pendingCalls) > 0 {
		if key, ok := msg.(tea.KeyPressMsg); ok {
			return m.updateToolApproval(key)
		}
		// Modified keys arrive as terminal-specific CSI messages rather than
		// tea.KeyMsg values. Swallow them too: in particular, Shift+Enter
		// must never edit the composer behind an approval prompt.
		if _, ok := extendedKeySeq(msg); ok {
			return m, nil
		}
	}

	// The /keys inspector sees every input event when no approval is pending.
	if m.keys.keysMode {
		switch msg.(type) {
		case tea.KeyPressMsg:
			return m.updateKeysMode(msg)
		default:
			if _, ok := extendedKeySeq(msg); ok {
				return m.updateKeysMode(msg)
			}
		}
	}

	// Modified Enter (Shift+Enter etc.) arrives as a raw CSI sequence when
	// the terminal supports modifyOtherKeys; treat it as a newline.
	if seq, ok := extendedKeySeq(msg); ok {
		if isModifiedEnter(seq) && !m.overlayOpen {
			m.input.InsertString("\n")
			m.syncInputHeight()
		}
		return m, nil
	}

	switch msg := msg.(type) {
	case toolRegistrySnapshotMsg:
		select {
		case msg.reply <- m.toolRegistryCatalog():
		case <-msg.ctx.Done():
		}
		return m, nil

	case toolRegistryServerErrMsg:
		m.errText = "tool registry: " + msg.err.Error()
		m.refreshViewport()
		return m, nil

	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		return m, nil

	case tea.MouseClickMsg:
		return m.beginSelection(msg)

	case tea.MouseMotionMsg:
		return m.extendSelection(msg)

	case selectionScrollTickMsg:
		return m.autoScrollSelection(msg)

	case tea.MouseReleaseMsg:
		// Click-to-select on picker rows, additive to the existing
		// arrow+enter path (see updatePickerClick). A miss (click outside
		// every zone, or no picker open) falls through to the generic
		// mouse handling below, unchanged.
		if m.overlayOpen {
			if model, cmd, handled := m.updatePickerClick(msg); handled {
				return model, cmd
			}
		}
		if model, cmd, handled := m.updateApprovalClick(msg); handled {
			return model, cmd
		}
		if model, cmd, handled := m.updateStopButtonClick(msg); handled {
			return model, cmd
		}
		if model, cmd, handled := m.updateToolOutputClick(msg); handled {
			return model, cmd
		}
		if model, cmd, handled := m.updateReasoningClick(msg); handled {
			return model, cmd
		}
		// A text-selection drag that started in the chat viewport (see
		// beginSelection) finalizes here — copies to the clipboard if it
		// covers more than a single cell. A release that never started a
		// drag (m.sel.selecting false) is a no-op.
		return m.endSelection(msg)

	case tea.KeyPressMsg:
		if m.overlayOpen {
			return m.updateOverlay(msg)
		}
		// F6 toggles a keyboard-only transcript navigation mode: paging keys
		// scroll the chat instead of the composer, until F6 (or any other
		// key) returns them there. Checked before every other binding below
		// but after the overlay/approval checks above, which must still own
		// the keyboard first.
		if msg.String() == "f6" {
			m.transcriptFocused = !m.transcriptFocused
			return m, nil
		}
		if m.transcriptFocused {
			switch msg.String() {
			case "up", "down", "pgup", "pgdown":
				var cmd tea.Cmd
				m.viewport, cmd = m.viewport.Update(msg)
				return m, cmd
			case "home":
				m.viewport.GotoTop()
				return m, nil
			case "end":
				m.viewport.GotoBottom()
				return m, nil
			default:
				// Any other key exits transcript focus and falls through to
				// the normal handling below, so esc (busy-state
				// cancellation), enter (send), ctrl+c (quit), and ordinary
				// typing are never shadowed by this mode.
				m.transcriptFocused = false
			}
		}
		// Bubble Tea v2 decodes enhanced keyboard input itself, so supported
		// terminals deliver Shift+Enter as a regular KeyPressMsg instead of
		// the raw CSI fallback handled above.
		if msg.Code == tea.KeyEnter && msg.Mod.Contains(tea.ModShift) {
			m.input.InsertString("\n")
			m.syncInputHeight()
			return m, nil
		}
		// Shell-like composer-history recall on bare Up/Down. Returns false
		// (falls through to suggestions / textarea navigation) unless it fully
		// owns the key — see updateComposerHistory for the arbitration.
		// Up on an empty composer edits the newest queued message first,
		// ahead of history recall, the way the iOS app's queue panel does.
		if msg.String() == "up" && m.input.Value() == "" && len(m.attachments) == 0 &&
			len(m.queue.items) > 0 && !m.composerHistory.browsing {
			m.editQueued(len(m.queue.items) - 1)
			return m, nil
		}
		if m.updateComposerHistory(msg) {
			return m, nil
		}
		if m.handleSuggestionKey(msg) {
			return m, nil
		}
		switch msg.String() {
		case "ctrl+c":
			return m.handleCtrlC()
		case "ctrl+s":
			m.saveWithNotice()
			return m, nil
		case "ctrl+j":
			// Insert a newline; the input box grows with the content.
			m.input.InsertString("\n")
			m.syncInputHeight()
			return m, nil
		case "ctrl+l":
			if m.graph.active() {
				m.notice = "a task graph is running — /graph cancel stops it"
				return m, nil
			}
			m.resetQueue()
			m.session.Clear()
			m.resetToolOutput()
			m.resetAgentRunCards()
			m.refreshViewport()
			return m, nil
		case "ctrl+u":
			// Clear the whole prompt box in one keystroke (readline-style line
			// discard). Handy after pasting a large block you want to drop —
			// far quicker than holding backspace. The textarea's own ctrl+u
			// only kills the current line before the cursor; this clears all.
			if m.input.Value() != "" {
				m.input.Reset()
				m.updateSuggestions()
				m.syncInputHeight()
			}
			return m, nil
		case "ctrl+v":
			return m, m.pasteImage()
		case "ctrl+x":
			if len(m.attachments) > 0 {
				m.attachments = m.attachments[:len(m.attachments)-1]
				m.relayout()
			}
			return m, nil
		case "ctrl+y":
			return m, m.copyLastReply()
		case "ctrl+o":
			// Release the mouse so the terminal's native selection works;
			// press again to get wheel scrolling back. Mouse mode itself is
			// now a View() field (v2 removed the Enable/DisableMouse cmds),
			// so View() reads m.mouseEnabled on the next render.
			m.mouseEnabled = !m.mouseEnabled
			if m.mouseEnabled {
				m.notice = "mouse scrolling on — text selection captured by app"
				return m, nil
			}
			m.notice = "text selection on — select & copy with your terminal, ctrl+o to switch back"
			return m, nil
		case "esc":
			m.clearSelection()
			var agentSave tea.Cmd
			if m.graph.active() {
				agentSave = m.cancelGraph("cancelled by the user")
			} else if m.agentVerifying() {
				m.cancelVerifiedRun("verification cancelled by the user")
				m.endAgentRun()
				agentSave = m.persistAgentRun()
				m.errText = "agent verification stopped"
				m.refreshViewport()
			} else if m.thinking && m.cancelStream != nil {
				// Stop generation, keeping the partial reply.
				m.finishStream(nil, false)
				m.complete(turnOutcomeCancelled)
				m.cancelVerifiedRun("execution cancelled by the user")
				m.endAgentRun() // a cancelled run clears run-scoped skills
				agentSave = m.persistAgentRun()
				m.errText = "generation stopped"
				m.refreshViewport()
			} else if m.mcpBatchCancel != nil {
				agentSave, _ = m.userCancelToolBatch("tool batch cancelled by the user")
				m.errText = "tool batch cancelled"
				m.refreshViewport()
			} else if strings.HasPrefix(m.input.Value(), "/") {
				m.input.Reset()
				m.updateSuggestions()
				m.syncInputHeight()
			}
			return m, agentSave
		case "enter", "alt+enter":
			// Alt/Option+Enter inserts a newline (with "Option as Meta"
			// enabled on macOS terminals; see README).
			if msg.Mod.Contains(tea.ModAlt) {
				m.input.InsertString("\n")
				m.syncInputHeight()
				return m, nil
			}
			// Universal fallback: a trailing backslash continues the line.
			if val := m.input.Value(); strings.HasSuffix(val, "\\") {
				m.input.SetValue(strings.TrimSuffix(val, "\\"))
				m.input.CursorEnd()
				m.input.InsertString("\n")
				m.syncInputHeight()
				return m, nil
			}
			if m.pendingAsk != nil && strings.TrimSpace(m.input.Value()) == "/agent cancel" {
				return m, m.runSlashCommand()
			}
			if m.pendingAsk != nil && !m.busy() {
				return m, m.send()
			}
			if strings.HasPrefix(strings.TrimSpace(m.input.Value()), "/") {
				return m, m.runSlashCommand()
			}
			if m.busy() {
				// A message submitted while the model is working waits in
				// the queue and goes out when it is free (message_queue.go).
				if m.pendingAsk == nil {
					m.enqueueComposer()
				}
				return m, nil
			}
			if m.queueEnter() {
				return m, nil
			}
			return m, m.send()
		}

	case healthMsg:
		if msg.provider != m.prov.Name() {
			// Stale result from a provider we already switched away from.
			if msg.initial {
				m.releaseInitialPrompt(false)
				m.refreshViewport()
			}
			return m, nil
		}
		switch {
		case msg.err == nil:
			m.connected = true
			m.demoMode = false
			if msg.model == m.model {
				m.contextCapacity = msg.capacity
				m.contextCapacityModel = msg.model
			}
		case msg.initial:
			// Backend unreachable at startup: fall back to the demo provider.
			m.connected = false
			m.demoMode = true
			m.prov = mock.New()
			m.model = "demo-model"
			m.contextCapacity = provider.ContextCapacity{}
			m.contextCapacityModel = ""
		default:
			// A mid-session check (e.g. after /provider switch) must never
			// silently replace the user's chosen provider and model.
			m.connected = false
			m.errText = fmt.Sprintf("%s health check failed: %v", msg.provider, msg.err)
		}
		if msg.initial {
			m.releaseInitialPrompt(msg.err == nil)
		}
		m.refreshViewport()
		return m, nil

	case contextCapacityMsg:
		if m.prov != nil && msg.provider == m.prov.Name() && msg.model == m.model {
			m.contextCapacity = msg.capacity
			m.contextCapacityModel = msg.model
			m.refreshViewport()
		}
		return m, nil

	case graphPlannedMsg:
		return m.handleGraphPlanned(msg)
	case graphSavedMsg:
		return m.handleGraphSaved(msg)
	case graphLoadedMsg:
		return m.handleGraphLoaded(msg)
	case graphFreshnessMsg:
		return m.handleGraphFreshness(msg)

	case providerClosedMsg:
		if msg.err != nil {
			m.errText = fmt.Sprintf("closing provider %q: %v", msg.provider, msg.err)
			m.refreshViewport()
		}
		return m, nil

	case firstStreamMsg:
		if !m.adoptStream(msg.gen, msg.stream) {
			// A request the user already cancelled (Esc before its first event)
			// finally connected. Adopting its stream would splice a dead
			// request into whatever is running now; drain it instead so the
			// producer goroutine can exit.
			drainProviderStream(msg.stream)
			return m, nil
		}
		m.lastDebug.Retries = msg.retries
		m.noteAgentEpisodeRetries(msg.retries, msg.toolsFellBack)
		if msg.toolsFellBack && m.toolsNative {
			// The backend rejected native tool calling; use the fenced-block
			// prompt protocol for this provider/model from the next request on.
			m.rejectNativeToolCapability()
			m.notice = "⚒ model does not support native tool calls — using the prompt-based protocol"
		}
		if msg.episodeBudgetExhausted {
			m.thinking = false
			m.complete(turnOutcomeExecutionFailure)
			return m, m.terminateAgentModelRequestBudget(fmt.Sprintf("agent episode request budget exhausted (maximum %d)", m.cfg.Agent.Yield.MaxEpisodeRequests))
		}
		return m.handleStreamEvent(streamEventMsg{event: msg.event, ok: msg.ok, gen: msg.gen, requestFailed: msg.requestFailed})

	case streamEventMsg:
		return m.handleStreamEvent(msg)

	case toolCallProbeMsg:
		if msg.err != nil {
			m.errText = "tool-call conformance probe: " + msg.err.Error()
		} else {
			m.lastDebug.ToolCallConformance = &msg.report
			m.notice = fmt.Sprintf("tool-call probe: native %s · args %s · correlation %s — /debug tool-calls", msg.report.NativeCall, msg.report.Arguments, msg.report.ResultCorrelation)
		}
		m.refreshViewport()
		return m, nil

	case agentVerificationMsg:
		return m.handleAgentVerification(msg)

	case agentContractMsg:
		return m.handleAgentContract(msg)

	case agentDecisionShadowMsg:
		return m.handleAgentDecisionShadow(msg)

	case agentDecisionPreVerifierShadowMsg:
		return m.handleAgentDecisionPreVerifierShadow(msg)

	case agentYieldShadowMsg:
		return m.handleAgentYieldShadow(msg)

	case agentCriterionAssessmentMsg:
		return m.handleAgentCriterionAssessment(msg)

	case agentDecisionGuardedAssistMsg:
		return m.handleAgentDecisionGuardedAssist(msg)

	case agentPersistedMsg:
		if msg.err != nil && m.agentLoop != nil && msg.runID == m.agentRunID() {
			m.agentLoop.persistErr = msg.err
			m.errText = "agent memory: " + msg.err.Error()
			m.refreshViewport()
		}
		return m, nil

	case agentResumeMsg:
		return m.handleAgentResume(msg)

	case visionObservationMsg:
		return m, m.handleVisionObservation(msg)

	case clipboardImageMsg:
		if msg.err != nil {
			m.errText = msg.err.Error()
		} else {
			m.attachments = append(m.attachments, msg.img)
			m.errText = ""
		}
		m.relayout()
		m.refreshViewport()
		return m, nil

	case doctorResultMsg:
		m.notice = ""
		m.openModalOverlay("Doctor", scrollHint, func() string { return m.doctorOverlay(msg.report) })
		return m, nil

	case mcpConnectMsg:
		m.notice = ""
		if msg.err != nil {
			m.errText = fmt.Sprintf("MCP %q: %s", msg.server, msg.err.Error())
			m.refreshViewport()
		} else {
			m.notice = fmt.Sprintf("🔌 MCP server %q connected — %d tool(s) available (/mcp tools)", msg.server, msg.tools)
		}
		return m, nil

	case mcpDisconnectMsg:
		m.notice = ""
		if msg.err != nil {
			m.errText = fmt.Sprintf("MCP %q: %s", msg.server, msg.err.Error())
			m.refreshViewport()
		} else if msg.reenable {
			m.notice = fmt.Sprintf("🔌 MCP server %q disconnected", msg.server)
		} else {
			m.notice = fmt.Sprintf("🔌 MCP server %q disabled", msg.server)
		}
		return m, nil

	case sigQuitMsg:
		return m, m.quit()

	case quitDoneMsg:
		if msg.err != nil {
			m.errText = fmt.Sprintf("closing provider during shutdown: %v", msg.err)
		}
		return m, tea.Quit

	case mcpToolResultsMsg:
		if !m.acceptToolResults(msg.gen) {
			if m.acceptCancelledToolResults(msg.gen) {
				// The user cancelled this batch and nothing superseded it:
				// keep what already ran, paired with its calls, and stop.
				return m, m.adoptCancelledToolResults(msg)
			}
			// A superseded batch (a new submission or a newer batch began
			// before its results arrived): its results must never tally,
			// set notice/errText, or feed back into the model — that would
			// poison or corrupt the turn that's actually still running.
			return m, nil
		}
		m.relayout()
		// Cut the newest results to what the continuation has room for
		// before anything records or appends them.
		msg.results = m.boundToolResultsToBudget(msg.results)
		ok, failed := countToolOutcomes(msg.results)
		m.toolOK += ok
		m.toolErr += failed
		m.recordAgentToolResultsCount(msg.results, false, msg.statuses)
		if m.cfg.Tools.NoProgress.Enabled {
			m.progress.observeResults(msg.observed)
		}
		blocked := len(msg.results) - len(msg.observed)
		m.notice = fmt.Sprintf("⚒ ran %d tool call(s) — round %d/%d", len(msg.observed), m.toolDepth, m.toolMaxIter())
		if blocked > 0 {
			m.notice = fmt.Sprintf(
				"⚒ ran %d tool call(s), blocked %d repeat(s) — round %d/%d",
				len(msg.observed),
				blocked,
				m.toolDepth,
				m.toolMaxIter(),
			)
		}
		return m, m.sendToolResults(msg.results)

	case providerProbeMsg:
		m.handleProviderProbe(msg)
		return m, nil

	case modelsResultMsg:
		if msg.err != nil {
			m.errText = "list models: " + msg.err.Error()
			m.refreshViewport()
		} else {
			m.cacheVisionInfo(msg.models)
			m.openModelsPicker(msg.models)
		}
		return m, nil

	case copyResultMsg:
		if msg.err != nil {
			m.errText = "copy failed: " + msg.err.Error()
			m.refreshViewport()
		} else {
			m.notice = fmt.Sprintf("✓ copied %s (%d chars)", msg.label, msg.chars)
		}
		return m, nil

	case spinner.TickMsg:
		m.frame++
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}

	var cmd tea.Cmd
	if _, ok := msg.(tea.KeyPressMsg); ok {
		// Typed keys must never scroll the chat: the viewport's default
		// keymap binds letters (j/k/u/d/b/f/h/l) and space, so feeding it
		// keystrokes makes the screen jump around while typing. Everything,
		// including PgUp/PgDown, belongs to the input box — its own
		// bubbles/v2 textarea already pages through long pasted content
		// (PageUp/PageDown are in its default keymap); the chat transcript
		// stays reachable via the mouse wheel regardless (see below, which
		// keeps any text selection, which is anchored to content).
		before := m.input.Value()
		m.input, cmd = m.input.Update(msg)
		// Any key that changes the composer value while a history entry is
		// showing detaches from browsing, so editing behaves normally and the
		// suggestion popup regains Up/Down.
		if m.composerHistory.browsing && m.input.Value() != before {
			m.composerHistory.stopBrowsing()
		}
		m.updateSuggestions()
		m.syncInputHeight()
		return m, cmd
	}
	// Mouse wheel events scroll the chat transcript only (click/motion/
	// release are all handled above, for text selection and clicks — this
	// is reached only by tea.MouseWheelMsg). The input's textarea embeds
	// its own viewport that also scrolls on the wheel, so forwarding wheel
	// events to both made the prompt and the chat scroll in lockstep. Route
	// the mouse to the viewport alone; the input is navigated with the
	// keyboard (arrows auto-scroll it to keep the cursor visible).
	// A selection is anchored to content, so it survives the scroll; during
	// a drag the wheel extends it (see scrollWithSelection).
	if wheel, ok := msg.(tea.MouseWheelMsg); ok {
		return m, m.scrollWithSelection(wheel)
	}
	if _, isMouse := msg.(tea.MouseMsg); isMouse {
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd
	}
	// Other non-key events (cursor blink, …) go to both components.
	m.input, cmd = m.input.Update(msg)
	cmds = append(cmds, cmd)
	m.viewport, cmd = m.viewport.Update(msg)
	cmds = append(cmds, cmd)
	return m, tea.Batch(cmds...)
}

// updateOverlay handles keys while an overlay is open. Picker overlays use
// arrows to choose an item and Enter to apply it; regular overlays retain
// their scroll-and-close behavior.
func (m *Model) updateOverlay(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.picker.pickerKind != pickerNone {
		return m.updatePicker(msg)
	}
	switch msg.String() {
	case "ctrl+c":
		return m.handleCtrlC()
	case "esc", "enter":
		m.closeOverlay()
		return m, nil
	case "up", "down", "pgup", "pgdown":
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd
	case "r":
		if m.usageState.active {
			m.usageState.rangeSel = m.usageState.rangeSel.next()
			m.viewport.SetContent(m.overlayRender())
			return m, nil
		}
	case "left", "right":
		if m.usageState.active {
			if msg.String() == "left" {
				m.usageState.tab = m.usageState.tab.prev()
			} else {
				m.usageState.tab = m.usageState.tab.next()
			}
			m.viewport.SetContent(m.overlayRender())
			m.viewport.GotoTop()
			return m, nil
		}
	}
	if msg.String() == "q" {
		m.closeOverlay()
	}
	return m, nil
}

func (m *Model) updatePicker(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m.handleCtrlC()
	case "esc":
		if m.picker.pickerKind == pickerAgentQuestion && m.pendingAsk != nil && !m.pendingAsk.call.AllowText {
			m.notice = "choose one of the available answers"
			return m, nil
		}
		m.closeOverlay()
		if m.pendingAsk != nil {
			m.notice = "type an answer and press enter"
		}
		return m, nil
	case "up":
		if len(m.picker.pickerItems) > 0 {
			m.picker.pickerIdx = (m.picker.pickerIdx - 1 + len(m.picker.pickerItems)) % len(m.picker.pickerItems)
			m.renderPicker()
		}
		return m, nil
	case "down":
		if len(m.picker.pickerItems) > 0 {
			m.picker.pickerIdx = (m.picker.pickerIdx + 1) % len(m.picker.pickerItems)
			m.renderPicker()
		}
		return m, nil
	case "enter":
		if len(m.picker.pickerItems) == 0 {
			m.closeOverlay()
			return m, nil
		}
		selection := m.picker.pickerItems[m.picker.pickerIdx]
		kind := m.picker.pickerKind
		m.closeOverlay()
		if kind == pickerProfile {
			m.profileMode = selection
			m.notice = "profile pinned to " + selection
			return m, nil
		}
		if kind == pickerAgentQuestion {
			if m.pendingAsk != nil {
				return m, m.answerAskUser(selection)
			}
			return m, m.resumeVerifiedRunWithInput(selection, nil)
		}
		if kind == pickerEntity {
			m.inspectEntity(selection)
			return m, nil
		}
		if m.busy() {
			m.errText = "changing a provider, model, or active skill is unavailable while a reply is running — esc to stop it first"
			m.refreshViewport()
			return m, nil
		}
		if kind == pickerProvider {
			return m, m.switchProvider(selection)
		}
		if kind == pickerModel {
			m.setModel(selection)
			return m, m.probeContextCapacityCmd()
		}
		if kind == pickerPlugin {
			return m, m.togglePluginPicker(selection)
		}
		if kind == pickerHistory {
			return m, m.loadHistorySession(selection)
		}
		if kind == pickerTemplate {
			m.toggleTemplate(selection)
			return m, nil
		}
		if kind == pickerPersonalApps {
			return m, m.togglePersonalApp(selection)
		}
		return m, m.toggleSkillPicker(selection)
	}
	if msg.String() == "r" && m.picker.pickerKind == pickerProvider {
		return m, m.startProviderProbes()
	}
	if msg.String() == "q" {
		m.closeOverlay()
	}
	return m, nil
}

// pickerRowZoneID is the bubblezone ID for the i-th row of whichever picker
// is currently open. Index-based, not content-based: every picker kind
// (profile/model/provider/skill/plugin/agent-question) selects by
// m.picker.pickerIdx into the shared m.picker.pickerItems, so position is
// what identifies a row, not its label.
func pickerRowZoneID(i int) string {
	return "picker-row-" + strconv.Itoa(i)
}

// updatePickerClick handles a left-click release while any picker overlay
// is open, selecting whichever row's zone was clicked. It reuses
// updatePicker's Enter-key handling so a click does exactly what pressing
// Enter on the highlighted row does — not a second, parallel selection
// path. The bool return reports whether the click hit a zone at all, so
// the caller can fall through to normal mouse handling on a miss.
func (m *Model) updatePickerClick(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd, bool) {
	if msg.Button != tea.MouseLeft || m.picker.pickerKind == pickerNone {
		return m, nil, false
	}
	for i := range m.picker.pickerItems {
		if zone.Get(pickerRowZoneID(i)).InBounds(msg) {
			m.picker.pickerIdx = i
			model, cmd := m.updatePicker(tea.KeyPressMsg{Code: tea.KeyEnter})
			return model, cmd, true
		}
	}
	return m, nil, false
}

// reasoningZoneID is the bubblezone ID for a settled message's "+/- Thought"
// header, indexed like pickerRowZoneID since a long transcript can show
// several of them on screen at once.
func reasoningZoneID(i int) string {
	return "reasoning-" + strconv.Itoa(i)
}

// liveReasoningZoneID marks the in-progress turn's reasoning header (see
// renderLiveTail) — a single, fixed zone like stopButtonZoneID, since only
// one turn can be streaming at a time.
const liveReasoningZoneID = "reasoning-live"

// updateReasoningClick handles a left-click release on a "+/- Thought"
// header, toggling m.showReasoning exactly like /thoughts show|hide. A
// header sits inside the same viewport region beginSelection/extendSelection
// use for click-drag text selection, so a real drag that merely passes over
// a header must still finalize as a selection — only a plain click (release
// position equal to where the button went down) toggles.
func (m *Model) updateReasoningClick(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd, bool) {
	if msg.Button != tea.MouseLeft {
		return m, nil, false
	}
	hit := zone.Get(liveReasoningZoneID).InBounds(msg)
	if !hit {
		for i := range m.session.Messages {
			if zone.Get(reasoningZoneID(i)).InBounds(msg) {
				hit = true
				break
			}
		}
	}
	if !hit {
		return m, nil, false
	}
	if !m.isPlainClick(zone.Get(m.selectionZoneID()), msg) {
		return m, nil, false
	}
	m.clearSelection()
	m.showReasoning = !m.showReasoning
	m.refreshViewport()
	return m, nil, true
}

// stopButtonZoneID marks the stop button shown while generating (see
// components.StopButton) — a single, fixed zone, unlike the index-based
// picker rows, since only one is ever on screen at a time.
const stopButtonZoneID = "stop-button"

// updateStopButtonClick handles a left-click release on the stop button,
// reusing the exact same "esc" key handling a keyboard user gets in that
// state (agentVerifying/thinking/mcp-batch-cancel — whichever applies) —
// not a second, parallel cancellation path.
func (m *Model) updateStopButtonClick(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd, bool) {
	if msg.Button != tea.MouseLeft || !m.busy() || len(m.pendingCalls) != 0 {
		return m, nil, false
	}
	if !zone.Get(stopButtonZoneID).InBounds(msg) {
		return m, nil, false
	}
	model, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	return model, cmd, true
}

// busy reports whether the model is currently occupied by a streaming
// response or an in-flight async MCP tool batch — either way, starting a
// second, concurrent dispatch would corrupt session.Messages ordering and
// the in-flight request's own state (m.stream, m.cancelStream, m.toolDepth).
func (m *Model) busy() bool {
	// thinking is a rendering mirror of turnModelStreaming. Include it as a
	// fail-closed guard so an inconsistent adapter state can never permit a
	// second dispatch or a mutating slash command.
	return m.thinking || m.turnRuntime.busy() || m.agentVerifying() || m.visionCapture != nil || m.graph.active()
}

func (m *Model) send() tea.Cmd {
	if m.busy() {
		// Belt-and-suspenders: the Enter-key handler in Update already gates
		// on m.busy(), but send() must refuse on its own too so a concurrent
		// dispatch can never slip in and corrupt session.Messages ordering
		// (or the in-flight batch's own m.stream/m.cancelStream/m.toolDepth)
		// no matter how it gets called.
		return nil
	}
	text := strings.TrimSpace(m.input.Value())
	if text == "" && len(m.attachments) == 0 {
		if m.agentOn && m.agentCriteriaReviewPending() {
			// A bare Enter accepts the criteria under review.
			m.exit.sentCount++
			return m.resumeVerifiedRunWithInput("", nil)
		}
		return nil
	}
	// Record the submitted text for Up/Down recall before the box is cleared.
	// record ignores "" so an attachment-only send adds no entry.
	m.composerHistory.record(text)
	m.input.Reset()
	images := m.attachments
	m.attachments = nil
	m.queue.editing = false
	m.syncInputHeight()
	m.relayout()
	return m.submit(text, images)
}

// submit dispatches one user message: the composer's (send) or a queued one
// (drainQueue). The caller has already checked that the model is not busy.
func (m *Model) submit(text string, images []provider.Image) tea.Cmd {
	m.errText = ""
	m.notice = ""
	m.exit.sentCount++
	if m.pendingAsk != nil {
		m.exit.sentCount--
		return m.answerAskUser(text)
	}
	m.resetToolDisclosure()
	m.releasePendingVersionPins()
	m.restoreSuspendedNativeTools()
	// A new submission supersedes a cancelled batch still finishing.
	cancelSave, _ := m.finalizeCancelledToolBatch()
	m.resetTurn(m.cfg.Tools.NoProgress.Threshold, m.progressRoot())
	if m.agentOn {
		if m.agentNeedsUserInput() {
			// Resuming an in-progress run: it never replays incomplete work
			// and the ledger must keep the evidence it already collected in
			// this run, so a stuck pattern from before the input pause is
			// still recognized after it (docs/architecture/v1-agent-runtime.md §3).
			return tea.Batch(cancelSave, m.resumeVerifiedRunWithInput(text, images))
		}
		return tea.Batch(cancelSave, m.startVerifiedRun(text, images))
	}
	return tea.Batch(cancelSave, m.dispatch(text, images))
}

// maybeRunTools handles fenced ```tool blocks in the newest assistant reply.
// This is the fallback protocol for models without native function calling;
// native calls arrive structured on the Done event and skip the parsing.
func (m *Model) maybeRunTools() tea.Cmd {
	if !m.toolsOn || m.toolRunner == nil {
		return nil
	}
	n := len(m.session.Messages)
	if n == 0 || m.session.Messages[n-1].Role != provider.RoleAssistant {
		return nil
	}
	return m.startToolBatch(tools.Parse(m.session.Messages[n-1].Content))
}

// hasParsedFencedToolCalls mirrors maybeRunTools' own guard and parse target,
// without admitting anything. It lets a caller check, ahead of maybeRunTools,
// whether the last assistant message contains a fenced call it would try to
// run — used to block a truncated completion before that admission, exactly
// like the native truncatedToolCall guard blocks native calls.
func (m *Model) hasParsedFencedToolCalls() bool {
	if !m.toolsOn || m.toolRunner == nil {
		return false
	}
	n := len(m.session.Messages)
	if n == 0 || m.session.Messages[n-1].Role != provider.RoleAssistant {
		return false
	}
	return len(tools.Parse(m.session.Messages[n-1].Content)) > 0
}

// failTruncatedToolCall reports a tool call (native or fenced) cut off by
// max_tokens before completing. Shared by both truncation guards so the
// failure path — message, verified-run failure, run end, persistence — stays
// in exact lockstep between them.
func (m *Model) failTruncatedToolCall() tea.Cmd {
	m.errText = "Model's tool call was cut off by max_tokens before completing; it was not executed. Raise chat.max_tokens (and agent.verifier.max_tokens if applicable) or shorten the request."
	m.failVerifiedRun(errors.New(m.errText))
	m.complete(turnOutcomeExecutionFailure)
	m.endAgentRun()
	m.refreshViewport()
	return m.persistAgentRun()
}

// callNeedsApproval reports whether one call must be confirmed before it
// runs. The explicit global auto setting remains available, while approval
// menu grants are time-limited to one exact capability and target.
func (m *Model) callNeedsApproval(c tools.Call) bool {
	// A personal_apps mutation (change_apply) always asks, ahead of both a
	// standing capability grant and /tools auto: this is a personal-data
	// feature those generic bypasses were never meant to cover, and the
	// human approval must bind to the one exact plan the model is trying to
	// apply, not to "personal_apps" as a capability. Everything else about
	// personal_apps (status, reads, change_prepare) follows the ordinary
	// policy below, exactly like a connected MCP server's tools.
	if c.Tool == tools.ToolPersonalApps && personalapps.PeekOperation([]byte(c.Body)).Effect() == personalapps.EffectMutate {
		return true
	}
	// Neither a standing grant nor auto mode was given for repeating something
	// that may already have happened.
	if m.repeatsUnresolvedOperation(c) {
		return true
	}
	if m.approvalPolicy.Allows(c, time.Now()) {
		return false
	}
	if c.MCPServer == "" {
		if m.workspaceSkillNeedsApproval(c) {
			return true
		}
		if m.toolsAutoApprove {
			return false
		}
		return m.toolRunner.NeedsApproval(c)
	}
	srv, ok := m.mcpRegistry.Get(c.MCPServer)
	return !ok || srv.Config.ApproveMode() != mcp.ApproveAuto
}

// startToolBatch runs one batch of tool calls (native or parsed): read-only
// calls run immediately; mutating calls (writes, non-read-only commands) wait
// for the user's y/n unless approvals are set to auto. The loop is bounded by
// tools.max_iterations per user turn; when the budget is spent the *user*
// decides — grant more rounds or have the model wrap up — so a long task is
// never dead-ended by an error.
func (m *Model) startToolBatch(calls []tools.Call) tea.Cmd {
	if len(calls) == 0 {
		return nil
	}
	if cmd, handled := m.rejectOutsideNode(calls); handled {
		return cmd
	}
	m.bindInvocations(calls)
	calls = m.admitWebRefresh(calls)
	calls = m.bindObservedEditVersions(calls)
	for _, call := range calls {
		if call.ID == "" {
			continue // legacy fenced protocol is not provider-native evidence.
		}
		classification := provider.ToolCallNativeReceived
		stage := provider.ToolCallStageToolResolved
		detail := ""
		if call.InputErr != "" {
			classification = provider.ToolCallInvalidArguments
			stage = provider.ToolCallStageArgumentsInvalid
		} else if call.ArgumentNotes != "" {
			classification = provider.ToolCallArgumentsCoerced
			detail = call.ArgumentNotes
		}
		m.recordToolCallDiagnostics(provider.ToolCallDiagnostic{Stage: stage, Classification: classification, ToolCallID: call.ID, ToolName: call.Tool, Detail: detail})
	}
	if cmd, handled := m.handleAskUserBatch(calls); handled {
		return cmd
	}
	if cmd, handled := m.handleEntityDetailsBatch(calls); handled {
		return cmd
	}
	if cmd, handled := m.handleToolSearchBatch(calls); handled {
		return cmd
	}
	plan := newToolBatchPlan(calls)
	personalAppsDependencyBlocked := blockDependentPersonalAppsApply(&plan)
	if m.cfg.Tools.NoProgress.Enabled {
		progressPlan, terminal := m.progress.planBatch(calls)
		for i, reason := range plan.blocked {
			if reason != "" {
				progressPlan.block(i, reason)
			}
		}
		plan = progressPlan
		if !personalAppsDependencyBlocked && plan.blockedCount() == len(calls) {
			return m.handleBlockedProgress(calls, progressBlockReason(plan), terminal)
		}
	}
	if exceeded, reason := m.agentHardBudgetExceeded(len(plan.runnableCalls())); exceeded {
		return m.terminateAgentBudget(calls, reason)
	}
	if m.toolDepth >= m.toolMaxIter() {
		return m.startPlannedToolBatch(plan)
	}
	if cmd, handled := m.rejectUnavailableMCPBatch(calls); handled {
		return cmd
	}
	return m.startPlannedToolBatch(plan)
}

func (m *Model) startPlannedToolBatch(plan toolBatchPlan) tea.Cmd {
	runnable := plan.runnableCalls()
	if m.toolDepth >= m.toolMaxIter() {
		// A pending approval must own the next keypress and be visibly on
		// screen — an overlay left open from an earlier, non-blocking
		// command (e.g. /help) would otherwise still be "the thing on
		// screen" while Enter silently resolves this prompt underneath it.
		m.overlayOpen = false
		m.dropModal() // a pending prompt owns the full transcript area
		m.keys.keysMode = false
		m.pinPendingVersions(plan)
		m.waitForApproval(plan, true)
		m.refreshViewport()
		return nil
	}
	for _, c := range runnable {
		if m.callNeedsApproval(c) {
			if c.ID != "" {
				m.recordToolCallDiagnostics(provider.ToolCallDiagnostic{Stage: provider.ToolCallStageApprovalRequired, Classification: provider.ToolCallApprovalBlocked, ToolCallID: c.ID, ToolName: c.Tool})
			}
			m.overlayOpen = false
			m.dropModal() // a pending prompt owns the full transcript area
			m.keys.keysMode = false
			m.pinPendingVersions(plan)
			m.waitForApproval(plan, false)
			m.refreshViewport()
			return nil
		}
	}
	return m.runToolPlan(plan)
}

func (m *Model) toolMaxIter() int {
	if m.cfg.Tools.MaxIterations > 0 {
		return m.cfg.Tools.MaxIterations
	}
	return 10
}

// useNativeTools reports whether requests should offer the tools via native
// function calling (versus the fenced-block prompt protocol).
func (m *Model) useNativeTools() bool {
	return m.toolsOn && m.toolRunner != nil && m.toolsNative
}

func (m *Model) nativeToolCapabilityKey() string {
	if m.prov == nil {
		return "\x1f" + m.model
	}
	return m.prov.Name() + "\x1f" + m.model
}

// resetNativeToolMode re-resolves the current provider/model. Unknown keeps
// the existing optimistic one-shot attempt; only explicit unsupported
// capability or a rejection learned for this exact key selects fallback.
func (m *Model) resetNativeToolMode() {
	m.toolsNative = false
	if m.cfg == nil || m.cfg.Tools.Native == "off" || m.prov == nil {
		return
	}
	caps := provider.CapabilitiesFor(m.prov, m.model)
	if caps.NativeTools == provider.CapabilityUnsupported {
		return
	}
	m.toolsNative = !m.nativeToolRejections[m.nativeToolCapabilityKey()]
}

// suspendNativeToolsAfterMalformedCall answers a native call the backend
// could not parse. A one-off hiccup (Gemma 4 E4B on the embedded runtime,
// seen live) must not leave the whole session on the fenced protocol, which
// is not that model's trained format: it then wrote its native call syntax
// as plain text and the agent run failed. So the first time, the fenced
// retry lasts only for the current turn; restoreSuspendedNativeTools brings
// native calling back at the next user message or agent cycle. A second
// malformed turn for the same provider/model (a backend whose parser keeps
// failing, such as LM Studio's Harmony parser deep in a conversation)
// rejects native calling for the session, as before.
func (m *Model) suspendNativeToolsAfterMalformedCall() {
	if m.nativeToolMalformed == nil {
		m.nativeToolMalformed = make(map[string]int)
	}
	key := m.nativeToolCapabilityKey()
	m.nativeToolMalformed[key]++
	if m.nativeToolMalformed[key] > 1 {
		m.nativeToolsSuspended = false
		m.rejectNativeToolCapability()
		return
	}
	m.toolsNative = false
	m.nativeToolsSuspended = true
	m.lastDebug.CacheStatus = "bypass"
}

// restoreSuspendedNativeTools ends a turn-scoped suspension by re-resolving
// the native mode, which still honors a real rejection.
func (m *Model) restoreSuspendedNativeTools() {
	if !m.nativeToolsSuspended {
		return
	}
	m.nativeToolsSuspended = false
	m.resetNativeToolMode()
}

func (m *Model) rejectNativeToolCapability() {
	if m.nativeToolRejections == nil {
		m.nativeToolRejections = make(map[string]bool)
	}
	m.nativeToolRejections[m.nativeToolCapabilityKey()] = true
	m.toolsNative = false
	m.lastDebug.CacheStatus = "bypass"
}

// runToolPlan executes an approved batch asynchronously and feeds the results
// back. Native file and command operations can block just as MCP round-trips
// can; keeping every kind on one cancellable path prevents UI freezes and
// preserves ordering for mixed batches.
func (m *Model) runToolPlan(plan toolBatchPlan) tea.Cmd {
	calls := plan.runnableCalls()
	for _, call := range calls {
		if call.ID != "" {
			m.recordToolCallDiagnostics(provider.ToolCallDiagnostic{Stage: provider.ToolCallStageExecutionStarted, Classification: provider.ToolCallNativeReceived, ToolCallID: call.ID, ToolName: call.Tool})
		}
	}
	ctx, gen, err := m.beginToolBatch(m.agentContext(), calls)
	if err != nil {
		m.errText = err.Error()
		m.complete(turnOutcomeExecutionFailure)
		m.refreshViewport()
		return nil
	}
	m.relayout()
	m.refreshViewport() // suppress the batch's static ⚒ lines while it runs live
	m.notice = mcpBatchNotice(calls)
	cmd := runPlannedToolBatch(ctx, m.toolRunner, m.mcpRegistry, plan, operationGuard{
		log: m.operationLog,
		err: m.operationLogErr,
	})
	return func() tea.Msg {
		res := cmd()
		if resultsMsg, ok := res.(mcpToolResultsMsg); ok {
			resultsMsg.gen = gen
			return resultsMsg
		}
		return res
	}
}

// handleBlockedProgress handles a batch the progress ledger has blocked as
// a repeat with no new evidence (docs/architecture/v1-agent-runtime.md §3).
// A single block is fed back to the model as a forcing function to change
// strategy — legitimate repetition (polling, freshness, retries) never
// reaches here, since progressLedger.observe resets the streak whenever a
// result's digest actually changes. A second consecutive block on the same
// pattern (terminal) ends the turn or run instead of continuing to ask the
// provider for a completion that will just be blocked again — see
// progressLedger's blockedStreak doc comment for why that distinction
// matters for the token-burn failure this closes.
func (m *Model) handleBlockedProgress(calls []tools.Call, reason string, terminal bool) tea.Cmd {
	err := fmt.Errorf("%s. Use different arguments, a different approach, or report the observable state", reason)
	meta := tools.ResultMeta{
		Outcome: tools.OutcomeUnknown, Effect: tools.EffectUnknown,
		Error: &tools.ErrorInfo{Code: "repeat_block", Retry: tools.RetryCorrectInput, Message: err.Error()},
	}
	results := make([]tools.Result, len(calls))
	for i, call := range calls {
		results[i] = tools.Result{Call: call, Err: err, Meta: meta}
	}
	m.recordAgentToolResultsCount(results, false, uniformActionStatuses(len(results), agent.ActionBlocked))
	m.toolErr += len(results)
	m.notice = "Repeated tool call blocked: no new evidence"

	if !terminal {
		return m.sendToolResults(results)
	}
	m.appendTerminalToolResults(results)
	if m.agentRunActive() {
		run := m.agentLoop.run
		m.terminateAgentRun(agent.DecisionNoProgress, reason)
		m.notice = fmt.Sprintf("agent %s · no_progress: %s", shortRunID(run.ID), reason)
		m.endAgentRun()
		m.refreshViewport()
		return m.persistAgentRun()
	}
	m.errText = "Repeated tool call blocked twice in a row: no new evidence. Try a different approach."
	m.refreshViewport()
	return nil
}

// denyPendingTools rejects the pending batch and tells the model, so it can
// finish the task without the denied actions instead of waiting forever.
func (m *Model) denyPendingTools() tea.Cmd {
	plan := m.pendingPlan()
	calls := append([]tools.Call{}, m.pendingCalls...)
	m.releasePendingVersionPins()
	m.clearPendingTools()
	for _, call := range calls {
		if call.ID != "" {
			m.recordToolCallDiagnostics(provider.ToolCallDiagnostic{Stage: provider.ToolCallStageApprovalDenied, Classification: provider.ToolCallApprovalBlocked, ToolCallID: call.ID, ToolName: call.Tool})
		}
	}
	m.denyPersonalAppsCalls(calls)
	m.advanceToolRound()
	m.complete(turnOutcomeToolContinuation)
	denied := tools.DeniedResults(calls)
	results, _, _ := plan.mergeResults(denied)
	m.toolErr += len(results)
	m.notice = fmt.Sprintf("✗ denied %d tool call(s)", len(calls))
	m.recordAgentToolResultsCount(results, true, uniformActionStatuses(len(results), agent.ActionDenied))
	return m.sendToolResults(results)
}

func (m *Model) sendToolResults(results []tools.Result) tea.Cmd {
	results = m.registerResultEntities(results)
	// Results must reach the model, not a stale cached reply.
	m.bypassCache = true
	// Kept on the model, not directly on lastDebug: every path below
	// (continueChat, dispatch) replaces m.lastDebug wholesale with a fresh
	// debugInfo{} for the next request, which would erase an assignment made
	// here before it was ever displayed. Each debugInfo{} literal copies
	// this field back in instead.
	for _, r := range results {
		if r.Call.ID != "" {
			classification := provider.ToolCallNativeReceived
			stage := provider.ToolCallStageExecutionSucceeded
			if r.Err != nil {
				classification, stage = provider.ToolCallExecutionFailed, provider.ToolCallStageExecutionFailed
				if errors.Is(r.Err, tools.ErrUnknownTool) {
					classification, stage = provider.ToolCallUnknownTool, provider.ToolCallStageToolResolved
				}
			}
			m.recordToolCallDiagnostics(
				provider.ToolCallDiagnostic{Stage: stage, Classification: classification, ToolCallID: r.Call.ID, ToolName: r.Call.Tool},
				provider.ToolCallDiagnostic{Stage: provider.ToolCallStageResultCorrelated, Classification: provider.ToolCallNativeReceived, ToolCallID: r.Call.ID, ToolName: r.Call.Tool},
			)
		}
		if r.Call.Tool == tools.ToolPersonalApps && r.Output != "" {
			m.lastPersonalAppsResult = truncatePersonalAppsDebugResult(r.Output, 2048)
		}
	}
	// Native calls (they carry IDs) answer with role:"tool" messages per the
	// function-calling protocol; parsed fenced blocks keep the text protocol.
	if len(results) > 0 && results[0].Call.ID != "" {
		for _, msg := range tools.NativeResults(results) {
			m.session.AddMessage(msg)
		}
		m.recordDeliveredFileVersions(results)
		return m.continueChat()
	}
	var references []provider.MessageReference
	for _, result := range results {
		references = appendMessageReferences(references, result.References...)
	}
	cmd := m.dispatchWithReferences(tools.FormatResults(results), nil, references)
	m.recordDeliveredFileVersions(results)
	// Attach the write diffs to the just-added results message so the TUI
	// can show what changed (display only; the model sees FormatResults).
	if diff := tools.CollectDiffs(results); diff != "" {
		if n := len(m.session.Messages); n > 0 && m.session.Messages[n-1].Role == provider.RoleUser {
			m.session.SetLastDisplay(diff)
		}
	}
	return cmd
}

// appendTerminalToolResults preserves exactly one result for every accepted
// call when the controller terminates without another model round. Native
// calls remain role:"tool" messages; fenced calls retain the protocol's
// single [tool results] user message.
//
// Registers entities/publishes captures first, exactly like sendToolResults
// does for the continuing-conversation path: the terminal path is the last
// batch of an agent run, so skipping this step would silently lose the
// resource_id for a capped result's retained body — the model never gets
// another turn to ask for it after this. registerResultEntities already
// no-ops for Err != nil results and for entities/output_storage being off,
// so this is safe to call unconditionally, matching every existing caller
// of this function (agent-run termination, budget blocks, ask_user).
func (m *Model) appendTerminalToolResults(results []tools.Result) {
	if len(results) == 0 {
		return
	}
	results = m.registerResultEntities(results)
	if results[0].Call.ID != "" {
		for _, msg := range tools.NativeResults(results) {
			m.session.AddMessage(msg)
		}
		m.recordDeliveredFileVersions(results)
		return
	}
	m.session.AddMessage(provider.Message{
		Role:       provider.RoleUser,
		Content:    tools.FormatResults(results),
		Display:    tools.CollectDiffs(results),
		References: resultReferences(results),
	})
	m.recordDeliveredFileVersions(results)
}

func resultReferences(results []tools.Result) []provider.MessageReference {
	var references []provider.MessageReference
	for _, result := range results {
		references = appendMessageReferences(references, result.References...)
	}
	return references
}

func appendMessageReferences(dst []provider.MessageReference, refs ...provider.MessageReference) []provider.MessageReference {
	for _, ref := range refs {
		if ref.ID == "" {
			continue
		}
		duplicate := false
		for _, existing := range dst {
			if existing.ID == ref.ID && existing.Kind == ref.Kind {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dst = append(dst, ref)
		}
	}
	return dst
}

// Approval menu rows, Claude-Code style: pick with ↑/↓ + Enter, or jump
// straight there with 1/2/3 (y/a/n still work as shortcuts).
const (
	approvalYes = iota
	approvalAlways
	approvalNo
	approvalCount
)

// updateToolApproval owns the keyboard while an approval or budget prompt is
// showing. Ctrl+C still quits; everything else is swallowed so stray typing
// cannot approve anything by accident.
func (m *Model) updateToolApproval(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	rowCount := approvalCount
	if m.pendingBudget {
		rowCount = 2 // Yes, continue / No, wrap up
	}
	moveUp := func() {
		m.approvalIdx = (m.approvalIdx + rowCount - 1) % rowCount
		m.refreshViewport()
	}
	moveDown := func() {
		m.approvalIdx = (m.approvalIdx + 1) % rowCount
		m.refreshViewport()
	}
	switch msg.String() {
	case "ctrl+c":
		return m.handleCtrlC()
	case "up":
		moveUp()
		return m, nil
	case "down", "tab":
		moveDown()
		return m, nil
	case "enter":
		if m.pendingBudget {
			return m, m.resolveBudget(m.approvalIdx)
		}
		return m, m.resolveApproval(m.approvalIdx)
	case "esc":
		if m.pendingBudget {
			return m, m.resolveBudget(1)
		}
		return m, m.resolveApproval(approvalNo)
	}
	if m.pendingBudget {
		switch msg.String() {
		case "1", "y", "Y":
			return m, m.resolveBudget(0)
		case "2", "n", "N":
			return m, m.resolveBudget(1)
		case "k":
			moveUp()
		case "j":
			moveDown()
		}
		return m, nil
	}
	switch msg.String() {
	case "1", "y", "Y":
		return m, m.resolveApproval(approvalYes)
	case "2", "a", "A":
		return m, m.resolveApproval(approvalAlways)
	case "3", "n", "N":
		return m, m.resolveApproval(approvalNo)
	case "k":
		moveUp()
	case "j":
		moveDown()
	}
	return m, nil
}

// approvalRowZoneID is the bubblezone ID for the i-th row of the tool
// approval / budget prompt. A separate namespace from pickerRowZoneID even
// though both are index-based rows, since the two are conceptually
// different prompts (they're never shown at the same time, so there's no
// collision risk either way, but the distinct name keeps intent clear).
func approvalRowZoneID(i int) string {
	return "approval-row-" + strconv.Itoa(i)
}

// updateApprovalClick handles a left-click release while a tool approval or
// budget prompt is showing, selecting whichever row's zone was clicked. It
// reuses updateToolApproval's Enter-key handling so a click does exactly
// what pressing Enter on the highlighted row does.
func (m *Model) updateApprovalClick(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd, bool) {
	if msg.Button != tea.MouseLeft || len(m.pendingCalls) == 0 {
		return m, nil, false
	}
	rowCount := approvalCount
	if m.pendingBudget {
		rowCount = 2
	}
	for i := 0; i < rowCount; i++ {
		if zone.Get(approvalRowZoneID(i)).InBounds(msg) {
			m.approvalIdx = i
			model, cmd := m.updateToolApproval(tea.KeyPressMsg{Code: tea.KeyEnter})
			return model, cmd, true
		}
	}
	return m, nil, false
}

// resolveApproval executes the chosen menu row for the pending batch.
func (m *Model) resolveApproval(choice int) tea.Cmd {
	switch choice {
	case approvalYes:
		plan := m.pendingPlan()
		calls := append([]tools.Call{}, m.pendingCalls...)
		m.releasePendingVersionPins()
		m.clearPendingTools()
		m.approveWorkspaceSkills(calls)
		m.approvePersonalAppsCalls(calls)
		m.confirmRepeats(plan)
		return m.runToolPlan(plan)
	case approvalAlways:
		var granted []string
		now := time.Now()
		for _, c := range m.pendingCalls {
			if scope := m.approvalPolicy.GrantCall(c, now, scopedApprovalTTL); scope != "" {
				granted = append(granted, scope)
			}
		}
		plan := m.pendingPlan()
		calls := append([]tools.Call{}, m.pendingCalls...)
		m.releasePendingVersionPins()
		m.clearPendingTools()
		m.approveWorkspaceSkills(calls)
		m.approvePersonalAppsCalls(calls)
		m.confirmRepeats(plan)
		if len(granted) == 0 {
			m.notice = "◈ workspace skill approved for this session"
		} else {
			m.notice = fmt.Sprintf("⚒ matching approval granted for 15 minutes: %s (/tools ask to revoke)", strings.Join(granted, " + "))
		}
		return m.runToolPlan(plan)
	default:
		return m.denyPendingTools()
	}
}

// resolveBudget executes the chosen row of the budget prompt: 0 grants a
// fresh round budget and continues, 1 asks the model to answer with what it
// already has (the pending calls are not executed).
func (m *Model) resolveBudget(choice int) tea.Cmd {
	plan := m.pendingPlan()
	calls := append([]tools.Call{}, m.pendingCalls...)
	m.releasePendingVersionPins()
	m.clearPendingTools()
	if choice == 0 {
		m.renewToolBudget()
		m.notice = fmt.Sprintf("⚒ tool budget renewed — up to %d more rounds", m.toolMaxIter())
		if len(calls) == 1 && calls[0].Tool == tools.ToolSearch {
			return m.startToolBatch(calls)
		}
		return m.startPlannedToolBatch(plan)
	}
	limited := tools.LimitResults(calls, m.toolMaxIter())
	results, _, _ := plan.mergeResults(limited)
	m.toolErr += len(results)
	m.notice = "⚒ asking the model for its final answer without tools"
	return m.sendToolResults(results)
}

// retryLast re-sends the last user message with current settings.
func (m *Model) retryLast() tea.Cmd {
	if m.lastUserMsg == "" {
		m.errText = "nothing to retry yet"
		m.refreshViewport()
		return nil
	}
	if m.busy() {
		m.errText = "a request is already running (esc to stop it first)"
		m.refreshViewport()
		return nil
	}
	// Drop the previous attempt's user message if it got no reply, so the
	// conversation doesn't contain the question twice.
	if n := len(m.session.Messages); n > 0 {
		last := m.session.Messages[n-1]
		if last.Role == provider.RoleUser && last.Content == m.lastUserMsg {
			m.session.DropLast()
		}
	}
	m.releasePendingVersionPins()
	cancelSave, _ := m.finalizeCancelledToolBatch()
	m.resetTurn(m.cfg.Tools.NoProgress.Threshold, m.progressRoot())
	m.errText = ""
	m.notice = "retrying last message"
	m.exit.sentCount++
	// Mirror send()'s agent-mode routing exactly: retrying while /agent on is
	// active must go through the same run/cycle-stage machinery a fresh
	// Enter keypress would, not the bare dispatch() used for ordinary chat.
	// dispatch() never calls run.BeginCycle, so agentDirective() (which
	// requires run.Stage == StageExecutor) would silently return "" — the
	// model would then be genuinely correct in saying no bounded objective
	// reached it, because retryLast() had skipped attaching one.
	if m.agentOn {
		if m.agentNeedsUserInput() {
			return tea.Batch(cancelSave, m.resumeVerifiedRunWithInput(m.lastUserMsg, m.lastImages))
		}
		return tea.Batch(cancelSave, m.startVerifiedRun(m.lastUserMsg, m.lastImages))
	}
	return tea.Batch(cancelSave, m.dispatch(m.lastUserMsg, m.lastImages))
}

type firstStreamMsg struct {
	stream  <-chan provider.ChatEvent
	event   provider.ChatEvent
	ok      bool
	retries int
	// toolsFellBack reports that the backend rejected native tool specs and
	// the request was retried without them.
	toolsFellBack bool
	// Terminal pre-stream errors also return through this message so every
	// attempted provider call is accounted for without replaying the request.
	requestFailed          bool
	episodeBudgetExhausted bool
	// gen is Model.streamGen at dispatch time; a mismatch marks this as the
	// first message of a request that was cancelled before it produced output.
	gen int
}

// cacheVisionInfo remembers model metadata from a ListModels call so it
// survives after pickerModels is cleared.
func (m *Model) cacheVisionInfo(models []provider.ModelInfo) {
	if m.visionInfoByID == nil {
		m.visionInfoByID = make(map[string]provider.ModelInfo, len(models))
	}
	for _, mi := range models {
		m.visionInfoByID[mi.ID] = mi
	}
}

// supportsVision reports whether the currently selected model accepts image
// input. Provider capability resolution prefers backend-reported data and
// falls back to model-ID heuristics only when that data is unavailable.
func (m *Model) supportsVision() bool {
	info, ok := m.visionInfoByID[m.model]
	if !ok {
		info.ID = m.model
	}
	return provider.ResolveVision(info)
}

func (m *Model) pasteImage() tea.Cmd {
	if !m.supportsVision() && !m.cfg.Chat.ForceVision {
		m.errText = fmt.Sprintf("model %q does not appear to support images (set chat.force_vision: true to override)", m.model)
		m.refreshViewport()
		return nil
	}
	return func() tea.Msg {
		data, mime, err := clipboard.ReadImage(context.Background())
		if err != nil {
			return clipboardImageMsg{err: err}
		}
		return clipboardImageMsg{img: provider.Image{Data: data, MIME: mime}}
	}
}

func (m *Model) hasUserContent() bool {
	for _, msg := range m.session.Messages {
		if msg.Role == provider.RoleUser {
			return true
		}
	}
	return false
}

// saveSession writes the conversation to the history directory. The same
// session name is reused for the whole chat, so repeated saves update
// one file instead of scattering copies.
func (m *Model) saveSession(captureEpisode bool) (string, error) {
	if m.historyDir == "" {
		return "", fmt.Errorf("history saving is disabled (chat.save_history)")
	}
	if m.personalAppsPrivate.Load() {
		return "", fmt.Errorf("session saving is disabled for this conversation: personal Mail/Calendar content was read (private session)")
	}
	record := m.sessionRecord()
	if captureEpisode {
		record.Episode = history.BuildEpisode(record)
		m.episode = cloneEpisode(record.Episode)
	}
	return history.Save(m.historyDir, m.sessionName, record)
}

func (m *Model) saveWithNotice() {
	path, err := m.saveSession(true)
	if err != nil {
		m.errText = "save failed: " + err.Error()
		m.refreshViewport()
		return
	}
	m.exit.savedPath = path
	m.notice = "✓ session saved to " + path
}

// ctrlCWindow is how long the first Ctrl+C stays armed for the second.
const ctrlCWindow = 2 * time.Second

// handleCtrlC implements two-step quit: the first press stops generation or
// clears the input, the second press within the window exits (auto-saving).
func (m *Model) handleCtrlC() (tea.Model, tea.Cmd) {
	if time.Since(m.ctrlCAt) < ctrlCWindow {
		return m, m.quit()
	}
	m.ctrlCAt = time.Now()
	m.releasePendingVersionPins()
	var agentSave tea.Cmd
	switch {
	case m.graph.active():
		agentSave = m.cancelGraph("cancelled by the user")
		m.notice = "task graph cancelled — press ctrl+c again to exit"
	case m.agentVerifying() || m.agentContracting():
		m.cancelVerifiedRun("verification cancelled by the user")
		m.endAgentRun()
		agentSave = m.persistAgentRun()
		m.errText = "agent verification stopped"
		m.notice = "press ctrl+c again to exit"
		m.refreshViewport()
	case m.thinking && m.cancelStream != nil:
		m.finishStream(nil, false)
		m.complete(turnOutcomeCancelled)
		m.cancelVerifiedRun("execution cancelled by the user")
		m.endAgentRun()
		agentSave = m.persistAgentRun()
		m.errText = "generation stopped"
		m.notice = "press ctrl+c again to exit"
		m.refreshViewport()
	case m.mcpBatchCancel != nil:
		agentSave, _ = m.userCancelToolBatch("tool batch cancelled by the user")
		m.errText = "mcp tool batch cancelled"
		m.notice = "press ctrl+c again to exit"
		m.refreshViewport()
	case m.visionCapture != nil:
		m.visionCapture.cancel()
		m.visionCapture = nil
		m.afterVisionCapture = false
		m.visionObservationStatus = "capture cancelled; image retained"
		m.notice = "vision observation capture cancelled — image retained"
		m.refreshViewport()
	case m.input.Value() != "":
		m.input.Reset()
		m.updateSuggestions()
		m.syncInputHeight()
		m.notice = "input cleared — press ctrl+c again to exit"
	case m.personalAppsPrivate.Load():
		m.notice = "press ctrl+c again to exit (private session: history will not be saved)"
	default:
		m.notice = "press ctrl+c again to exit (session auto-saves)"
	}
	return m, agentSave
}

type sigQuitMsg struct{}
type quitDoneMsg struct{ err error }

// quit stops any stream and starts potentially blocking teardown off the
// Update goroutine. Model-owned session state is saved synchronously first.
func (m *Model) quit() tea.Cmd {
	if m.quitting {
		return nil
	}
	m.quitting = true
	m.stopStream()
	m.cancelToolBatch()
	m.complete(turnOutcomeCancelled)
	// The checkpoint keeps the running node as it is, so it can be resumed.
	if m.graph.active() {
		m.graph.phase = graphIdle
	}
	m.cancelVerifiedRun("application shutdown")
	m.completePendingAskForShutdown()
	if m.historyDir != "" && m.hasUserContent() {
		if path, err := m.saveSession(m.cfg.Memory.Episodic.Capture); err == nil { // best effort on exit
			m.exit.savedPath = path
		}
	}
	m.notice = "shutting down…"
	reg := m.mcpRegistry
	prov := m.prov
	decisionSvc := m.decisionShadow
	persist := m.persistAgentRun()
	return func() tea.Msg {
		var persistErr error
		if persist != nil {
			if msg, ok := persist().(agentPersistedMsg); ok {
				persistErr = msg.err
			}
		}
		reg.Close()
		_ = decisionSvc.Close()
		return quitDoneMsg{err: errors.Join(persistErr, provider.CloseProvider(prov))}
	}
}

// syncInputHeight grows and shrinks the input box with its content,
// using bubbles' own visual-line calculation so Unicode width, tabs, and
// wrapping always agree with the component that renders the prompt.
func (m *Model) syncInputHeight() {
	lines := m.input.Height()
	if lines != m.inputLines {
		m.inputLines = lines
		m.relayout()
	}
}

// maxInputLines is the largest the input box may grow to. It mirrors the
// layout budget in resize() so a tall prompt never starves the chat viewport
// below minChatRows (which would overflow and break the layout). On a tall
// terminal the box can grow generously; on a short one it stays modest.
func (m *Model) maxInputLines() int {
	if m.layout.inputMaxLines > 0 {
		return m.layout.inputMaxLines
	}
	return 1
}

// copyLastReply copies the most recent assistant text (or the in-flight
// stream) to the system clipboard as raw Markdown.
func (m *Model) copyLastReply() tea.Cmd {
	text := ""
	if m.thinking && m.streamBuf.Len() > 0 {
		text = m.streamBuf.String()
	} else {
		for i := len(m.session.Messages) - 1; i >= 0; i-- {
			if m.session.Messages[i].Role == provider.RoleAssistant {
				text = m.session.Messages[i].Content
				break
			}
		}
	}
	if text == "" {
		m.notice = "nothing to copy yet"
		return nil
	}
	return func() tea.Msg {
		err := clipboard.WriteText(context.Background(), text)
		return copyResultMsg{chars: len(text), label: "last reply", err: err}
	}
}

// resetThinkFilter arms a fresh filter for the next stream (nil when the
// user disabled stripping).
func (m *Model) resetThinkFilter() {
	if m.cfg.Chat.StripLeakedThinking {
		m.thinkFilter = &provider.ThinkFilter{}
	} else {
		m.thinkFilter = nil
	}
}

// flushThinkFilter drains the filter into streamBuf at end of stream. An
// unclosed think block is salvaged as the visible reply rather than dropped.
func (m *Model) flushThinkFilter() {
	if m.thinkFilter == nil {
		return
	}
	answer, unclosed := m.thinkFilter.Flush()
	m.thinkFilter = nil
	if answer != "" {
		m.streamBuf.WriteString(answer)
	}
	if m.streamBuf.Len() == 0 && unclosed != "" {
		// Feed already copied the emitted portion of this unclosed block into
		// reasoningBuf. Since the recovery below promotes the whole block to
		// the visible answer, remove that portion to avoid showing it twice.
		captured := m.reasoningBuf.String()
		keep := len(captured) - m.filteredReasoningLen
		if keep < 0 {
			keep = 0
		}
		m.reasoningBuf.Reset()
		m.reasoningBuf.WriteString(captured[:keep])
		m.streamBuf.WriteString("_(the model spent its reply inside an unclosed <think> block — showing it as-is)_\n\n")
		m.streamBuf.WriteString(unclosed)
	}
}

func (m *Model) handleStreamEvent(msg streamEventMsg) (tea.Model, tea.Cmd) {
	if !m.acceptStreamEvent(msg.gen) {
		// An event from an abandoned request (Esc-cancelled, then a new one
		// dispatched). It must not touch the stream that's running now.
		return m, nil
	}
	if !m.thinking {
		// Stream already finalized (e.g. stopped with Esc); drop late events.
		return m, nil
	}
	if !msg.ok {
		// Channel closed without a terminal event. An agent request or a
		// plain-chat tool continuation is replayed once; otherwise, if the
		// inactivity watchdog tripped, say so, else treat it as a clean finish.
		if cmd, ok := m.replayInterruptedStream(provider.ErrStreamInterrupted, false); ok {
			return m, cmd
		}
		if m.streamCanceledByIdle() {
			m.streamFailed(m.idleError())
			return m, m.persistAgentRun()
		} else if m.agentRunActive() {
			m.streamFailed(errors.New("provider stream closed without a terminal event"))
			return m, m.persistAgentRun()
		} else {
			m.finishStream(nil, false)
			m.complete(turnOutcomeFinalAnswer)
		}
		return m, nil
	}
	switch msg.event.Type {
	case provider.EventProgress:
		m.progressText = terminaltext.Sanitize(msg.event.Delta)
		m.touchStream()
		m.refreshViewport()
		return m, waitForEvent(m.stream, m.streamGen)
	case provider.EventReasoning:
		// The model is thinking (reasoning_content). It produces no visible
		// answer yet, but it is active — reset the idle deadline and show a
		// live indicator so a long thinking phase never looks frozen or times
		// out.
		reasoning := terminaltext.Sanitize(msg.event.Delta)
		reasoningBytes := msg.event.ReasoningBytes
		if reasoningBytes == 0 {
			reasoningBytes = len(reasoning)
		}
		if reasoningBytes > 0 && m.reasoningStart.IsZero() {
			m.reasoningStart = time.Now()
		}
		m.reasoningLen += reasoningBytes
		// Raw provider reasoning is activity and ephemeral continuation data,
		// never transcript content. A provider-supplied safe summary would use
		// a separate semantic field/event.
		if reasoning != "" {
			m.reasoningBuf.WriteString(reasoning)
		}
		m.touchStream()
		m.refreshViewport()
		return m, waitForEvent(m.stream, m.streamGen)
	case provider.EventDelta:
		delta := terminaltext.Sanitize(msg.event.Delta)
		if m.thinkFilter != nil {
			answer, reasoning := m.thinkFilter.Feed(delta)
			if reasoning != "" {
				if m.reasoningStart.IsZero() {
					m.reasoningStart = time.Now()
				}
				m.reasoningLen += len(reasoning)
				m.filteredReasoningLen += len(reasoning)
				m.reasoningBuf.WriteString(reasoning)
			}
			delta = answer
		}
		if delta != "" {
			if !m.reasoningStart.IsZero() && m.reasoningEnd.IsZero() {
				m.reasoningEnd = time.Now()
			}
			m.streamBuf.WriteString(delta)
		}
		// A token arrived: the stream is healthy, so push the idle deadline out.
		m.touchStream()
		m.refreshViewport()
		return m, waitForEvent(m.stream, m.streamGen)
	case provider.EventDone:
		// A clean terminal event ends this model round; the next round gets
		// its own single interruption replay.
		m.clearStreamReplay()
		m.recordToolCallDiagnostics(msg.event.ToolCallDiagnostics...)
		pseudoRecovery := m.visiblePseudoCallRecoveryDecision(
			msg.event.ToolCallDiagnostics, msg.event.ToolCalls, msg.event.Truncated, msg.event.MalformedToolCall,
		)
		m.recordToolRecovery(pseudoRecovery)
		// A backend can fail to parse the model's tool-call attempt into
		// structured ToolCalls and instead leak the raw, still-tokenized
		// attempt into content (see openai.looksLikeUnparsedToolCall). That
		// text is not a real answer and must never enter conversation
		// history: kept there it re-confuses the model on every later turn,
		// which is worse than the one-off glitch that produced it. Checked
		// (and streamBuf cleared) before emptyToolContinuation because a
		// non-streaming leak looks identical to an empty completion once
		// content is suppressed at the source.
		malformedToolCall := msg.event.MalformedToolCall && len(msg.event.ToolCalls) == 0
		if malformedToolCall {
			m.streamBuf.Reset()
		}
		if pseudoRecovery.Reason != "" {
			// A pseudo-call is diagnostic evidence only. Drop the provider text
			// before finishStream can persist it. A scheduled retry receives one
			// schema-bound reminder; an exhausted budget still never promotes raw
			// text, inferred arguments, or approval into execution state.
			m.streamBuf.Reset()
		}
		emptyToolContinuation := !malformedToolCall && m.toolDepth > 0 && m.streamBuf.Len() == 0 && len(msg.event.ToolCalls) == 0
		// A tool call truncated by max_tokens must never be executed: the
		// backend's own grammar usually can't emit a structured ToolCalls
		// entry from incomplete JSON, so this mainly guards a backend that
		// reports finish_reason=length while still returning what looks
		// like a complete call — treat it as untrustworthy either way
		// (docs/architecture/v1-agent-runtime.md §2). This previously only
		// applied inside /agent on (via recordAgentTruncation feeding the
		// verifier); the ordinary tool loop had no equivalent check at all.
		truncatedToolCall := msg.event.Truncated && len(msg.event.ToolCalls) > 0
		// Backfill IDs a backend omitted (Ollama never sends any) before the
		// calls are stored on the assistant message, so the stored message and
		// the tool results always carry the same IDs.
		tools.EnsureToolCallIDs(msg.event.ToolCalls, &m.toolCallSeq)
		m.lastDebug.ToolCalls = diagnoseToolCalls(msg.event.ToolCalls)
		for _, call := range msg.event.ToolCalls {
			m.recordToolCallDiagnostics(provider.ToolCallDiagnostic{
				Stage: provider.ToolCallStageNormalized, Classification: provider.ToolCallNativeReceived,
				ToolCallID: call.ID, ToolName: call.Name, NativeCallCount: len(msg.event.ToolCalls), Streaming: m.lastDebug.Stream,
			})
		}
		if hasSuspectedToolCensoring(msg.event.ToolCallDiagnostics) {
			m.notice = "provider returned no structured tool call but response had tool markers — nothing was executed; /debug last"
		}
		m.streamToolCalls = msg.event.ToolCalls
		if msg.event.Turn != nil {
			m.streamContinuation = msg.event.Turn.Continuation
		}
		// Captured before finishStream resets reasoningBuf: an empty-completion
		// round never reaches session.AddMessage (reply == "" and no tool
		// calls), so its reasoning text would otherwise vanish with nothing to
		// diagnose why the round produced no usable output.
		roundReasoningChars := m.reasoningLen
		m.finishStream(msg.event.Usage, msg.event.Truncated)
		if msg.event.Truncated {
			m.recordAgentTruncation()
		}
		if pseudoRecovery.Allowed() {
			m.toolRecoveryFeedback = visiblePseudoCallRecoveryFeedback
			if !m.useNativeTools() {
				m.toolRecoveryFeedback = visibleFencedCallRecoveryFeedback
			}
			m.notice = "provider emitted a visible tool envelope without a structured call — retrying once through the normal tool path"
			m.refreshViewport()
			return m, m.continueChat()
		}
		if pseudoRecovery.Reason != "" {
			m.errText = "Model repeated a visible tool envelope without an executable tool call; nothing was executed."
			m.notice = "tool-call recovery exhausted — nothing was executed"
			m.failVerifiedRun(errors.New(m.errText))
			m.complete(turnOutcomeExecutionFailure)
			m.endAgentRun()
			m.refreshViewport()
			return m, m.persistAgentRun()
		}
		if malformedToolCall {
			// This is usually a one-off backend parsing hiccup (observed:
			// LM Studio's Harmony parser losing track partway through a
			// gpt-oss tool call deep in a long conversation). If it happened
			// while using native tools, retry through the fenced protocol so
			// the attempt does not repeat the same failing backend conversion.
			// Otherwise give it exactly one fresh attempt at the same round.
			malformedRecovery := m.claimToolRecovery(provider.ToolRecoveryMalformedCall)
			m.recordToolRecovery(malformedRecovery)
			if malformedRecovery.Allowed() {
				if m.toolsNative {
					m.suspendNativeToolsAfterMalformedCall()
					m.notice = "model's native tool call could not be parsed by the backend — retrying with the prompt-based protocol"
				} else {
					m.notice = "model's tool call could not be parsed by the backend — retrying once"
				}
				m.refreshViewport()
				return m, m.continueChat()
			}
			m.errText = "Model's tool call could not be parsed by the backend, twice in a row (retry did not help). " +
				"This is typically the backend (e.g. LM Studio) failing to convert the model's tool-call attempt into a structured call — check for a backend/runtime update for this model, or try again."
			m.failVerifiedRun(errors.New(m.errText))
			m.complete(turnOutcomeExecutionFailure)
			m.endAgentRun()
			m.refreshViewport()
			return m, m.persistAgentRun()
		}
		if emptyToolContinuation {
			// A model can occasionally sample straight to EOS right after a
			// tool result lands, especially deep into a long tool-heavy
			// conversation on a small/quantized local model. That can be a
			// one-off sampling event, so give it exactly one fresh attempt
			// at the same round (same accumulated history, nothing resent)
			// before treating it as a real failure.
			emptyRecovery := m.claimToolRecovery(provider.ToolRecoveryEmptyContinuation)
			m.recordToolRecovery(emptyRecovery)
			if emptyRecovery.Allowed() {
				m.notice = "model returned an empty completion after tool execution — retrying once"
				m.refreshViewport()
				return m, m.continueChat()
			}
			completionTokens := -1
			if msg.event.Usage != nil {
				completionTokens = msg.event.Usage.CompletionTokens
			}
			// In an /agent run where the executor already did real tool work
			// this cycle, an empty closing completion is not a run failure —
			// some small local models sample straight to EOS after a tool
			// result that has nothing interesting to summarise (e.g. a
			// write_file that reported "no changes"). Let verification judge
			// the cycle from its observable evidence, exactly as for any other
			// executor turn; a genuinely incomplete cycle still fails there.
			if m.agentRunActive() && m.agentCycleHasSuccessfulTool() {
				m.complete(turnOutcomeFinalAnswer)
				// handleAgentYield sets its own notice (continuing, verifying,
				// or terminal) — this path's own value would go stale the
				// moment yield continuation decides anything but "verify".
				return m, m.handleAgentYield()
			}
			m.errText = fmt.Sprintf(
				"Model returned an empty completion after tool execution, twice in a row (retry did not help). This round generated %d completion token(s) — 0-1 suggests the model stopped immediately, a larger count means real output was generated but not recognized as text or a tool call; %d reasoning char(s) this round; finish reason reported truncated=%t.",
				completionTokens, roundReasoningChars, msg.event.Truncated)
			m.failVerifiedRun(errors.New(m.errText))
			m.complete(turnOutcomeExecutionFailure)
			m.endAgentRun()
			m.refreshViewport()
			return m, m.persistAgentRun()
		}
		// This round passed every recovery check, so each category's retry
		// is available again for the next failure.
		m.renewToolRecovery()
		if truncatedToolCall {
			return m, m.failTruncatedToolCall()
		}
		// Tools only run on a clean finish, never on Esc/Ctrl+C partials.
		// Native calls arrive structured on the Done event; otherwise fall
		// back to parsing fenced blocks out of the reply text.
		if len(msg.event.ToolCalls) > 0 && m.toolsOn && m.toolRunner != nil {
			if cmd := m.startToolBatch(tools.CallsFromNative(msg.event.ToolCalls)); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
		// The guard above only sees native ToolCalls; a fenced call is parsed
		// separately, out of the just-appended assistant message, by
		// maybeRunTools. A truncated completion can still contain a properly
		// *closed* fence (the truncation notice lands after the closing
		// fence), so it must be blocked here too, before maybeRunTools ever
		// parses and admits it — the same guarantee truncatedToolCall gives
		// native calls above.
		if msg.event.Truncated && m.hasParsedFencedToolCalls() {
			return m, m.failTruncatedToolCall()
		}
		if cmd := m.maybeRunTools(); cmd != nil {
			return m, cmd
		}
		// A fenced ask_user can pause synchronously without returning a
		// command. Keep the original turn alive until the answer arrives,
		// just as the native-tool branch above does.
		if m.pendingAsk != nil {
			return m, nil
		}
		// No tool continuation and no pending approval: the run reached its
		// final answer, so run-scoped skills deactivate. (A pending approval
		// means the run is still in flight — cleanup happens on its own
		// completion or denial path.)
		if len(m.pendingCalls) == 0 {
			m.complete(turnOutcomeFinalAnswer)
			captureCmd := m.maybeStartVisionCapture()
			if captureCmd != nil {
				m.afterVisionCapture = true
				return m, captureCmd
			}
			if m.agentRunActive() {
				return m, m.handleAgentYield()
			}
			m.endAgentRun()
			return m, captureCmd
		}
		return m, nil
	case provider.EventError:
		if name, ok := m.hiddenMCPToolRecoveryName(msg.event.Err); ok {
			decision := m.claimToolRecovery(provider.ToolRecoveryHiddenMCPTool)
			m.recordToolRecovery(decision)
			if !decision.Allowed() {
				m.streamFailed(msg.event.Err)
				return m, m.persistAgentRun()
			}
			if disclosed := m.discloseTools([]string{name}); len(disclosed) == 0 {
				m.streamFailed(fmt.Errorf("MCP tool %q could not be disclosed within the current context budget; use tool_search to refine the capability", name))
				return m, m.persistAgentRun()
			}
			m.discardFailedStreamForRecovery()
			m.notice = fmt.Sprintf("model requested hidden MCP tool %q — retrying with its schema", name)
			m.refreshViewport()
			return m, m.continueChat()
		}
		if cmd, ok := m.replayInterruptedStream(msg.event.Err, msg.requestFailed); ok {
			return m, cmd
		}
		// A cancellation caused by the idle watchdog surfaces here as
		// context.Canceled; report it as a stall, not a raw cancel.
		if m.streamCanceledByIdle() {
			m.streamFailed(m.idleError())
		} else {
			m.streamFailed(msg.event.Err)
		}
		return m, m.persistAgentRun()
	}
	return m, nil
}

// replayInterruptedStream resends the current request once when its stream
// was interrupted after it started — a dropped connection, a stream that
// ended without a terminal signal, or an inactivity stall. Without this, one
// transient backend hiccup (common with local servers) failed the whole
// multi-cycle agent run, or ended a plain-chat turn halfway through its tool
// work. The replay is side-effect free: providers emit tool calls only on
// EventDone, so nothing from the interrupted generation ran, and its partial
// text is discarded rather than entering history. It is bounded to one
// replay per model round (see turnRuntime.claimStreamReplay) and never
// applies to cancellation, the run's own deadline, a request whose
// pre-stream retries were already exhausted, or a non-transport error.
//
// It applies to every request of an active agent run, and in ordinary chat
// only to a native-tool continuation: that request resends tool results the
// user already approved and ran, so failing it throws that work away. The
// first request of an ordinary turn is the user's own message; its partial
// reply is kept and retrying is left to the user.
func (m *Model) replayInterruptedStream(err error, requestFailed bool) (tea.Cmd, bool) {
	if requestFailed {
		return nil, false
	}
	if m.agentRunActive() {
		if m.agentLoop.ctx != nil && m.agentLoop.ctx.Err() != nil {
			return nil, false
		}
	} else if !m.useNativeTools() || m.toolDepth == 0 {
		return nil, false
	}
	stalled := m.streamCanceledByIdle()
	if !stalled && !provider.RetryableStreamError(err) {
		return nil, false
	}
	if !m.claimStreamReplay() {
		return nil, false
	}
	cause := "was interrupted"
	if stalled {
		cause = "stalled"
	}
	m.discardFailedStreamForRecovery()
	m.notice = fmt.Sprintf("provider stream %s — replaying the request once", cause)
	m.refreshViewport()
	return m.continueChat(), true
}

// discardFailedStreamForRecovery finalizes a provider generation whose tool
// call was rejected before it became an executable call. The failed attempt
// contributes no assistant/tool message; the original user turn and all prior
// correlated tool history remain intact for a fresh inference.
func (m *Model) discardFailedStreamForRecovery() {
	m.thinking = false
	m.streamBuf.Reset()
	m.reasoningBuf.Reset()
	m.reasoningStart = time.Time{}
	m.reasoningEnd = time.Time{}
	m.filteredReasoningLen = 0
	m.reasoningLen = 0
	m.progressText = ""
	m.thinkFilter = nil
	m.streamToolCalls = nil
	m.streamContinuation = nil
	stream, _ := m.turnRuntime.finishStream(turnOutcomeToolContinuation)
	drainProviderStream(stream)
}

// streamCanceledByIdle reports whether the current stream's context was
// canceled by the inactivity watchdog rather than by the user.
func (m *Model) streamCanceledByIdle() bool {
	return m.turnRuntime.streamCanceledByIdle()
}

func (m *Model) idleError() error {
	return fmt.Errorf("no response from %s for %s — the model may be stuck, or raise network.timeout if it just needs more time",
		m.prov.Name(), m.idleTimeout)
}

// streamFailed finalizes a failed stream, preserving partial output.
func (m *Model) streamFailed(err error) {
	m.thinking = false
	m.flushThinkFilter()
	m.errText = err.Error()
	// Preserve partial streamed output instead of discarding it.
	if partial := m.streamBuf.String(); partial != "" {
		m.session.AddMessage(provider.Message{
			Role:              provider.RoleAssistant,
			Content:           partial,
			Reasoning:         m.reasoningBuf.String(),
			ReasoningDuration: m.reasoningDuration(),
		})
		m.exit.replyCount++
		m.streamBuf.Reset()
		m.errText += " (partial reply kept)"
	}
	m.reasoningBuf.Reset()
	m.reasoningStart = time.Time{}
	m.reasoningEnd = time.Time{}
	m.filteredReasoningLen = 0
	m.clearProviderContinuations()
	m.progressText = ""
	stream, _ := m.turnRuntime.finishStream(turnOutcomeExecutionFailure)
	drainProviderStream(stream)
	if m.agentRunActive() && m.agentLoop.ctx != nil && errors.Is(m.agentLoop.ctx.Err(), context.DeadlineExceeded) {
		m.terminateAgentRun(agent.DecisionBudgetExhausted, "maximum elapsed time reached")
	} else {
		m.failVerifiedRun(err)
	}
	m.endAgentRun() // a failed run clears run-scoped skills
	m.refreshViewport()
}

// complete closes the lifecycle boundary owned by Model. Raw provider
// continuation data is useful only while tools are still advancing the same
// turn; every terminal outcome drops it before another turn can be prepared.
func (m *Model) complete(outcome turnOutcome) turnTransition {
	switch outcome {
	case turnOutcomeFinalAnswer, turnOutcomeExecutionFailure, turnOutcomeCancelled:
		m.clearProviderContinuations()
	}
	return m.turnRuntime.complete(outcome)
}

func (m *Model) cancelToolBatch() bool {
	cancelled := m.turnRuntime.cancelToolBatch()
	if cancelled {
		m.clearProviderContinuations()
	}
	return cancelled
}

const abandonedStreamDrainTimeout = 250 * time.Millisecond

// drainProviderStream gives a conforming provider a bounded opportunity to
// observe cancellation, finish its send, and close. A broken provider that
// never closes cannot leave an unbounded TUI drain goroutine behind.
func drainProviderStream(stream <-chan provider.ChatEvent) <-chan struct{} {
	done := make(chan struct{})
	if stream == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		timer := time.NewTimer(abandonedStreamDrainTimeout)
		defer timer.Stop()
		for {
			select {
			case _, ok := <-stream:
				if !ok {
					return
				}
			case <-timer.C:
				return
			}
		}
	}()
	return done
}

// truncatedResponseNotice is appended to a reply that the backend cut off by
// max_tokens (finish_reason/done_reason == "length") instead of stopping
// naturally. It lands in the transcript and saved history, not just a
// transient status line, since a truncated reply — especially a dropped,
// half-emitted tool call reduced to garbled text — can otherwise look like a
// deliberate, complete answer.
const truncatedResponseNotice = "\n\n_(response was cut off by max_tokens — raise max_tokens or ask again; the answer above may be incomplete or broken)_"

// reasoningDuration reports how long the current turn's reasoning phase has
// taken. It returns 0 if no reasoning was captured this turn. While
// reasoning is still in progress (reasoningEnd not yet set) it measures up
// to now, so a live re-render ticks the number up instead of freezing it.
func (m *Model) reasoningDuration() time.Duration {
	if m.reasoningStart.IsZero() {
		return 0
	}
	end := m.reasoningEnd
	if end.IsZero() {
		end = time.Now()
	}
	if end.Before(m.reasoningStart) {
		return 0
	}
	return end.Sub(m.reasoningStart)
}

func (m *Model) finishStream(usage *provider.Usage, truncated bool) {
	m.replySeq++
	m.thinking = false
	m.flushThinkFilter()
	reply := m.streamBuf.String()
	m.streamBuf.Reset()
	reasoning := m.reasoningBuf.String()
	reasoningDuration := m.reasoningDuration()
	m.reasoningBuf.Reset()
	m.reasoningStart = time.Time{}
	m.reasoningEnd = time.Time{}
	m.filteredReasoningLen = 0
	m.progressText = ""
	toolCalls := m.streamToolCalls
	m.streamToolCalls = nil
	continuation := m.streamContinuation
	m.streamContinuation = nil
	stream, _ := m.turnRuntime.finishStream(turnOutcomeToolContinuation)
	drainProviderStream(stream)
	if truncated && reply != "" {
		reply += truncatedResponseNotice
	}
	if reply != "" || len(toolCalls) > 0 {
		if len(toolCalls) == 0 {
			continuation = nil
			m.clearProviderContinuations()
		}
		m.session.AddMessage(provider.Message{
			Role:              provider.RoleAssistant,
			Content:           reply,
			ToolCalls:         toolCalls,
			Reasoning:         reasoning,
			ReasoningDuration: reasoningDuration,
			Continuation:      continuation,
		})
		m.exit.replyCount++
	}
	// Cache the successful response (never failures, empty replies,
	// truncated/incomplete replies, or tool-calling turns — those depend on
	// live workspace state or are known-incomplete).
	if reply != "" && !truncated && len(toolCalls) == 0 && usage != nil && m.responseCache != nil && m.responseCache.Enabled() &&
		m.lastDebug.CacheStatus != "bypass" &&
		len(m.lastImages) == 0 && (!m.lastDebug.Stream || m.cfg.Cache.CacheStreamedResponses) {
		if err := m.responseCache.Put(m.lastDebug.CacheKey, cache.Entry{
			Response:         reply,
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			Estimated:        usage.Estimated,
			Provider:         m.lastDebug.Provider,
			Model:            m.lastDebug.Model,
		}); err != nil {
			m.lastDebug.CacheStatus = "write error"
			m.errText = "cache write failed; response was kept: " + err.Error()
		} else {
			m.lastDebug.CacheStatus = "write"
		}
	}

	if usage != nil {
		if m.agentRunActive() {
			m.agentLoop.run.RecordUsage(usage.PromptTokens, usage.CompletionTokens, time.Now())
		}
		duration := time.Since(m.streamStart)
		st := m.session.RecordUsage(*usage, duration)
		m.lastTPS = st.TokensPerSec
		m.lastDebug.Duration = duration
		m.lastDebug.Usage = usage
		// Attribute to the dispatch-time provider/model for the exit summary.
		m.recordModelUsage(m.lastDebug.Provider, m.lastDebug.Model, *usage, duration)
		if m.debugMode {
			m.notice = fmt.Sprintf("debug: %s · prompt %d%s · reply %d · cache %s · retries %d — /debug last",
				duration.Round(10*time.Millisecond), usage.PromptTokens, reusedPromptNote(*usage), usage.CompletionTokens,
				m.lastDebug.CacheStatus, m.lastDebug.Retries)
		}
		if m.historyDir != "" {
			// Best effort: stats must never interrupt the chat. Attribution
			// uses the dispatch-time snapshot, not the current selection.
			_ = history.AppendUsage(m.historyDir, history.UsageRecord{
				Time:             time.Now(),
				Provider:         m.lastDebug.Provider,
				Model:            m.lastDebug.Model,
				PromptTokens:     usage.PromptTokens,
				CompletionTokens: usage.CompletionTokens,
				DurationMS:       duration.Milliseconds(),
				Estimated:        usage.Estimated,
			})
		}
	}
	m.refreshViewport()
}

// clearProviderContinuations deterministically drops raw reasoning after a
// completed final response. Continuations are never serialized, but clearing
// in-memory state also prevents accidental reuse by later turns.
func (m *Model) clearProviderContinuations() {
	for index := range m.session.Messages {
		m.session.Messages[index].Continuation = nil
	}
}

// relayout recomputes panel heights after non-resize layout changes
// (e.g. attachment chips appearing above the input).
func (m *Model) relayout() {
	if m.ready {
		m.resize(m.width, m.height)
	}
}

func (m *Model) resize(w, h int) {
	m.width, m.height = w, h
	m.layout = m.layoutFor(w, h, m.statusLines)
	// Let the textarea calculate its height from the same cell-width-aware
	// wrapping it uses to render. SetWidth triggers that recalculation.
	m.input.MaxHeight = m.maxInputLines()
	m.input.SetWidth(max(1, w-m.theme.InputPanel.GetHorizontalFrameSize()-2))
	m.inputLines = m.input.Height()
	statusLines := statusLineCount(m.statusView())
	m.statusLines = statusLines
	m.layout = m.layoutFor(w, h, statusLines)
	m.input.MaxHeight = m.maxInputLines()
	m.inputLines = m.input.Height()
	vpHeight := m.viewportHeightFor(m.inputLines)
	if !m.ready {
		m.viewport = viewport.New(viewport.WithWidth(w), viewport.WithHeight(vpHeight))
		m.ready = true
	} else {
		m.viewport.SetWidth(w)
		m.viewport.SetHeight(vpHeight)
	}
	if m.overlayOpen && m.modal.title != "" {
		m.applyModalSize(w, vpHeight)
	}

	renderWidth := w - 4
	if renderWidth < 20 {
		renderWidth = 20
	}
	if renderWidth != m.renderWidth {
		m.renderWidth = renderWidth
		// Rewrapping moves text between content lines, so a
		// content-anchored selection would no longer cover what was picked.
		m.clearSelection()
		// A fixed standard style avoids WithAutoStyle's terminal query,
		// which can stall the update loop on terminals that never answer.
		// styles.IsDark caches its own query so this doesn't pay for a
		// second terminal round-trip on top of the theme's.
		style := "light"
		if styles.IsDark() {
			style = "dark"
		}
		styleOpt := glamour.WithStandardStyle(style)
		if m.theme.Markdown != nil {
			styleOpt = glamour.WithStyles(*m.theme.Markdown)
		}
		r, err := glamour.NewTermRenderer(
			styleOpt,
			glamour.WithWordWrap(renderWidth),
		)
		if err == nil {
			m.renderer = r
		}
	}
	// refreshViewport() is a no-op while an overlay owns the viewport (see
	// its own guard), so a resize would otherwise leave overlay content
	// stale at whatever width it was opened at. Reflow it explicitly:
	// picker overlays rebuild through renderPicker (which also keeps the
	// selection visible), static overlays through the render func openOverlay
	// stored for exactly this.
	if m.overlayOpen {
		if m.picker.pickerKind != pickerNone {
			m.renderPicker()
		} else if m.overlayRender != nil {
			content := m.overlayRender()
			m.viewport.SetContent(content)
			m.fitModalHeight(content)
		}
		return
	}
	m.refreshViewport()
}

func (m *Model) renderMarkdown(s string) string {
	s = terminaltext.Sanitize(s)
	if !m.cfg.UI.Markdown || m.renderer == nil {
		return s
	}
	if m.cfg.UI.Math.Enabled {
		// Display-only LaTeX → Unicode expansion, then re-sanitize as
		// defense in depth: termtex is invoked without ANSI colour so it
		// cannot emit escapes, but the security boundary must not depend on
		// that. terminaltext.Sanitize is idempotent on clean text.
		s = terminaltext.Sanitize(terminalmath.ExpandMarkdown(s))
	}
	out, err := m.renderer.Render(s)
	if err != nil {
		return s
	}
	return strings.TrimRight(out, "\n") + "\n"
}

func (m *Model) refreshViewport() {
	// While an overlay is showing, the viewport belongs to it; async events
	// (health results, stream deltas) must not stomp its content. The chat
	// re-renders when the overlay closes.
	if !m.ready || m.overlayOpen {
		return
	}
	followingBottom := m.viewport.AtBottom()
	previousOffset := m.viewport.YOffset()

	live := m.renderLiveTail()
	settledLines := m.settledTranscriptViewportLinesCached()
	lines := settledLines
	// The outer Width render is line-local. Rendering only this mutable
	// section preserves the old layout while avoiding a second pass over the
	// complete settled transcript on every provider delta. SetContentLines also
	// avoids joining the immutable lines into one large temporary string.
	if live != "" {
		liveLines := strings.Split(renderViewportWidth(m.viewport.Width(), live), "\n")
		settledCount := len(settledLines)
		if settledCount > 0 {
			// The final settled line is the padded empty line produced by the
			// second trailing newline in renderSettledTranscript. Once live
			// content follows, the single Width render would use that line as
			// the separator before live, so drop only the terminal empty row.
			settledCount--
		}
		lines = make([]string, 0, settledCount+len(liveLines))
		lines = append(lines, settledLines[:settledCount]...)
		lines = append(lines, liveLines...)
	}

	m.viewport.SetContentLines(lines)
	if followingBottom {
		m.viewport.GotoBottom()
	} else {
		m.viewport.SetYOffset(previousOffset)
	}
}

// transcriptCacheKey covers everything renderSettledTranscript's output can
// depend on. Any field left out here is a correctness bug: the cache would
// go stale and show old content. session.Rev() alone is not enough — it
// only tells us the message set changed, not how the change should render.
type transcriptCacheKey struct {
	model              string
	rev                int
	width              int
	theme              string
	markdown           bool
	math               bool
	showReasoning      bool
	toolsShowOutput    bool
	toolOutputRevision int
	agentCardRevision  int
	demoMode           bool
	toolsOn            bool
	toolsRoot          string
	toolsAutoApprove   bool
	ragOn              bool
	ragLen             int
	activityLive       bool
}

func (m *Model) settledTranscriptKey() transcriptCacheKey {
	toolsOn := m.toolsOn && m.toolRunner != nil
	root := ""
	if toolsOn {
		root = m.toolRunner.Root()
	}
	ragOn := m.ragOn && m.ragIndex != nil
	ragLen := 0
	if ragOn {
		ragLen = m.ragIndex.Len()
	}
	return transcriptCacheKey{
		model:              m.model,
		rev:                m.session.Rev(),
		width:              m.width,
		theme:              m.theme.Name,
		markdown:           m.cfg.UI.Markdown,
		math:               m.cfg.UI.Math.Enabled,
		showReasoning:      m.showReasoning,
		toolsShowOutput:    m.toolsShowOutput,
		toolOutputRevision: m.toolOutputRevision,
		agentCardRevision:  m.agentCardRevision,
		demoMode:           m.demoMode,
		toolsOn:            toolsOn,
		toolsRoot:          root,
		toolsAutoApprove:   m.toolsAutoApprove,
		ragOn:              ragOn,
		ragLen:             ragLen,
		activityLive:       m.activity != nil,
	}
}

// settledTranscriptCached returns the rendered settled history (every
// completed message plus the standing banners), reusing the previous
// render whenever nothing it depends on has changed. Settled history is
// re-rendered on every streaming delta otherwise — at a few hundred
// messages that costs hundreds of milliseconds and tens of thousands of
// allocations per keystroke-equivalent tick (see BenchmarkRefreshViewport).
func (m *Model) settledTranscriptCached() string {
	key := m.settledTranscriptKey()
	if m.transcriptCacheValid && key == m.transcriptCacheKey {
		return m.transcriptCache
	}
	out := m.renderSettledTranscript()
	m.transcriptCache = out
	m.transcriptCacheKey = key
	m.transcriptCacheValid = true
	return out
}

// settledTranscriptViewportCached returns the settled history after the
// layout pass that used to be applied to the entire settled-plus-live
// transcript. The semantic render and the width render have separate caches:
// a live streaming delta invalidates neither one.
func (m *Model) settledTranscriptViewportCached() string {
	key := m.settledTranscriptKey()
	if m.transcriptViewportCacheValid && key == m.transcriptViewportCacheKey {
		return m.transcriptViewportCache
	}
	out := renderViewportWidth(m.viewport.Width(), m.settledTranscriptCached())
	m.transcriptViewportCache = out
	m.transcriptViewportLines = strings.Split(out, "\n")
	m.transcriptViewportCacheKey = key
	m.transcriptViewportCacheValid = true
	return out
}

func (m *Model) settledTranscriptViewportLinesCached() []string {
	_ = m.settledTranscriptViewportCached()
	return m.transcriptViewportLines
}

// renderViewportWidth preserves the old whole-document Width render for a
// non-empty section. Lip Gloss renders an empty string as one full-width blank
// line, which would create an artificial leading/trailing row when settled
// history and live content are rendered independently.
func renderViewportWidth(width int, content string) string {
	if content == "" {
		return ""
	}
	return lipgloss.NewStyle().Width(width).Render(content)
}

// renderSettledTranscript renders every completed message plus the
// standing banners (demo mode, tools/RAG disclosures). It must depend only
// on state covered by transcriptCacheKey — nothing here should read a field
// that key doesn't capture.
func (m *Model) renderSettledTranscript() string {
	var b strings.Builder
	appendReasoning := func(zoneID, reasoning string, streaming bool, duration time.Duration) {
		b.WriteString(m.renderReasoning(zoneID, reasoning, streaming, duration))
		b.WriteString("\n\n")
	}

	if m.demoMode {
		b.WriteString(m.theme.SystemNote.Render("⚠ no backend reachable — running in offline demo mode (mock provider)"))
		b.WriteString("\n\n")
	}

	if !m.hasConversation() {
		b.WriteString(m.renderWelcomePanel())
		b.WriteString("\n\n")
	} else if m.toolsOn && m.toolRunner != nil {
		b.WriteString(m.renderWorkspacePanel())
		b.WriteString("\n\n")
	}

	if m.ragOn && m.ragIndex != nil {
		b.WriteString(m.theme.SystemNote.Render(fmt.Sprintf(
			"🔎 RAG on — keyword-matched snippets from %d indexed files inform prompts as\n  labeled reference context — /rag off to disable", len(m.ragIndex.Sources()))))
		b.WriteString("\n\n")
	}

	// Settled tool-call glyphs: map each call id to whether its result (a
	// RoleTool message) reported an error, so completed calls render ●/✗
	// instead of the neutral ⚒.
	toolCallErr := map[string]bool{}
	for _, msg := range m.session.Messages {
		if msg.Role == provider.RoleTool && msg.ToolCallID != "" {
			toolCallErr[msg.ToolCallID] = strings.HasPrefix(msg.Content, "error:")
		}
	}
	okGlyph := lipgloss.NewStyle().Foreground(m.theme.Good)
	errGlyph := lipgloss.NewStyle().Foreground(m.theme.Bad)

	for i, msg := range m.session.Messages {
		if i > 0 {
			m.writeAgentRunCards(&b, i-1, false)
		}
		switch msg.Role {
		case provider.RoleUser:
			// The agent controller's own "continue" turn travels as a user
			// message too (it must reach the model in the user slot), but it
			// is machinery, not something the human typed — showing it under
			// the "you" label would let a model that gets stuck repeating
			// this exact turn look like the human was the one stuck, not the
			// model. The actual message content sent to the model is
			// unchanged; only its rendering here differs.
			if msg.Content == agentContinueDirective {
				b.WriteString(m.theme.SystemNote.Render("⚙ agent — continuing to the next bounded objective"))
				b.WriteString("\n\n")
				continue
			}
			// Tool results travel as user messages; style them as machinery,
			// not as something the human typed. Compact by default — the
			// model sees everything, the human sees one line per call
			// (/tools output shows the full text).
			if strings.HasPrefix(msg.Content, tools.ResultsPrefix) {
				b.WriteString(m.renderToolOutput(i, msg))
				if msg.Display != "" {
					b.WriteString(m.renderToolDiff(msg.Display))
				}
				b.WriteString("\n")
				continue
			}
			var body strings.Builder
			body.WriteString(lipgloss.NewStyle().Foreground(m.theme.Text).Render(terminaltext.Sanitize(msg.Content)))
			for i := range msg.Images {
				if i == 0 && msg.Content != "" {
					body.WriteString(" ")
				}
				body.WriteString(m.theme.SystemNote.Render(fmt.Sprintf("⌗ [image %d] ", i+1)))
			}
			b.WriteString(m.renderPrompt(body.String()))
			b.WriteString("\n\n")
		case provider.RoleAssistant:
			if msg.Reasoning != "" {
				appendReasoning(reasoningZoneID(i), msg.Reasoning, false, msg.ReasoningDuration)
			}
			content := msg.Content
			if !m.toolsShowOutput {
				// Compact mode: fenced tool blocks (file bodies, scripts)
				// render as one-line actions instead of full payloads.
				content = tools.CollapseBlocks(content)
			}
			if content != "" {
				b.WriteString(m.renderAnswer(m.renderMarkdown(content)))
				b.WriteString("\n\n")
			}
			// While an async batch runs, its parent message is the last one
			// and its calls render as live animated lines below the viewport
			// (renderActivity) — rendering them here too would duplicate them.
			liveBatch := m.activity != nil && i == len(m.session.Messages)-1
			if !liveBatch {
				for _, c := range tools.CallsFromNative(msg.ToolCalls) {
					line, style := "⚒ Tool: "+c.Describe(), m.transcriptCaptionStyle()
					if hasErr, ok := toolCallErr[c.ID]; ok {
						if hasErr {
							line, style = "✗ Tool: "+c.Describe(), errGlyph.Bold(true)
						} else {
							line, style = "● Tool: "+c.Describe(), okGlyph.Bold(true)
						}
					}
					b.WriteString(style.Render(terminaltext.Sanitize(line)))
					b.WriteString("\n")
				}
			}
			if len(msg.ToolCalls) > 0 {
				b.WriteString("\n")
			}
		case provider.RoleTool:
			b.WriteString(m.renderToolOutput(i, msg))
			if msg.Display != "" {
				b.WriteString(m.renderToolDiff(msg.Display))
			}
			b.WriteString("\n")
		}
	}
	m.writeAgentRunCards(&b, len(m.session.Messages)-1, true)

	return b.String()
}

// renderLiveTail renders everything that changes on every streaming delta:
// the in-progress reasoning/answer, error text, pending questions, and the
// approval prompt. Deliberately not cached — it is already small (at most
// one message's worth of content), so re-rendering it every call is cheap
// and keeps it always current.
func (m *Model) renderLiveTail() string {
	var b strings.Builder
	appendReasoning := func(reasoning string, streaming bool, duration time.Duration) {
		b.WriteString(m.renderReasoning(liveReasoningZoneID, reasoning, streaming, duration))
		b.WriteString("\n\n")
	}

	if m.thinking {
		if m.progressText != "" {
			b.WriteString(m.theme.SystemNote.Render("provider · " + m.progressText))
			b.WriteString("\n\n")
		}
		if m.reasoningBuf.Len() > 0 {
			appendReasoning(m.reasoningBuf.String(), true, m.reasoningDuration())
		} else if m.reasoningLen > 0 {
			// Reasoning model is still thinking; show progress so the wait
			// is visible rather than a frozen screen.
			appendReasoning(fmt.Sprintf("thinking… (%s of reasoning so far)", components.FormatTokens(m.reasoningLen/4)), true, m.reasoningDuration())
		}
		if m.streamBuf.Len() > 0 {
			b.WriteString(m.renderAnswer(terminaltext.Sanitize(m.streamBuf.String())))
			b.WriteString("\n")
		}
	}

	if m.errText != "" {
		b.WriteString(m.theme.ErrorText.Render(terminaltext.Sanitize("✗ " + m.errText)))
		b.WriteString("\n")
	}
	if m.pendingAsk != nil && !m.overlayOpen {
		b.WriteString(m.theme.Badge.Render("? assistant needs your input"))
		b.WriteString("\n")
		b.WriteString(m.theme.UserLabel.Render(terminaltext.Sanitize(m.pendingAsk.call.Question)))
		b.WriteString("\n\n")
	} else if m.agentCriteriaReviewPending() && !m.overlayOpen {
		b.WriteString(m.renderAgentCriteriaReview())
	} else if question := m.agentContractInputQuestion(); question != "" && !m.overlayOpen {
		b.WriteString(m.theme.Badge.Render("? agent needs your input"))
		b.WriteString("\n")
		b.WriteString(m.theme.UserLabel.Render(terminaltext.Sanitize(question)))
		b.WriteString("\n\n")
	}

	// Approval prompt: list exactly what the model wants to do before any
	// of it happens.
	if len(m.pendingCalls) > 0 {
		b.WriteString(m.renderApprovalPrompt())
	}

	return b.String()
}

// renderToolDiff colorizes a write_file display diff: Create()/Update()
// headers get the accent color, added lines green, removed lines red,
// context dim. In compact mode long diffs are capped; /tools output lifts
// the cap.
func (m *Model) renderToolDiff(display string) string {
	display = terminaltext.Sanitize(display)
	lines := strings.Split(display, "\n")
	const maxRows = 24
	truncated := 0
	if !m.toolsShowOutput && len(lines) > maxRows {
		truncated = len(lines) - maxRows
		lines = lines[:maxRows]
	}
	add := lipgloss.NewStyle().Foreground(m.theme.Good)
	del := lipgloss.NewStyle().Foreground(m.theme.Bad)
	var b strings.Builder
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "Create(") || strings.HasPrefix(l, "Update("):
			b.WriteString(m.theme.ReasoningText.Render("  ⎿  ") + m.theme.StatusValue.Render(l))
		case strings.HasPrefix(l, "+"):
			b.WriteString(add.Render("      " + l))
		case strings.HasPrefix(l, "-"):
			b.WriteString(del.Render("      " + l))
		default:
			b.WriteString(m.theme.SystemNote.Render("      " + l))
		}
		b.WriteString("\n")
	}
	if truncated > 0 {
		b.WriteString(m.theme.SystemNote.Render(
			fmt.Sprintf("      … +%d more diff lines (/tools output to show all)", truncated)))
		b.WriteString("\n")
	}
	return b.String()
}

// renderApprovalPrompt draws the confirmation block, Claude-Code style:
// what the model wants to do (commands shown verbatim), then a selectable
// menu driven by ↑/↓ + Enter. The same block doubles as the budget prompt
// when tools.max_iterations is spent.
func (m *Model) renderApprovalPrompt() string {
	var b strings.Builder
	text := lipgloss.NewStyle().Foreground(m.theme.Text)

	if m.pendingBudget {
		b.WriteString(m.theme.BadgeWarn.Render(fmt.Sprintf(
			"⚒ tool budget spent — %d round(s) used this turn (tools.max_iterations)", m.toolMaxIter())))
		b.WriteString("\n")
		b.WriteString(text.Render("  the model wants to keep going:"))
		b.WriteString("\n")
		for _, c := range m.pendingCalls {
			b.WriteString(text.Render("    " + terminaltext.Sanitize(c.Describe())))
			b.WriteString("\n")
		}
		b.WriteString("\n")
		b.WriteString(text.Render("Continue with more tool rounds?"))
		b.WriteString("\n")
		rows := []string{
			fmt.Sprintf("1. Yes, allow up to %d more rounds", m.toolMaxIter()),
			"2. No, ask for the final answer now",
		}
		for i, row := range rows {
			var styled string
			if i == m.approvalIdx {
				styled = m.theme.StatusValue.Render("❯ " + row)
			} else {
				styled = m.theme.SystemNote.Render("  " + row)
			}
			b.WriteString(zone.Mark(approvalRowZoneID(i), styled))
			b.WriteString("\n")
		}
		b.WriteString(m.theme.HelpFooter.Render("↑/↓ select · enter confirm · esc = final answer · y/n shortcuts"))
		b.WriteString("\n")
		return b.String()
	}

	for _, c := range m.pendingCalls {
		switch c.Tool {
		case tools.ToolSkillLoad:
			if s, ok := m.workspaceSkillForCall(c); ok {
				b.WriteString(m.theme.BadgeWarn.Render("◈ load workspace skill"))
				b.WriteString("\n")
				b.WriteString(text.Render("    " + terminaltext.Sanitize(s.Meta.Name) + " (" + s.QualifiedID() + ")"))
				b.WriteString("\n")
				b.WriteString(text.Render("    source: " + terminaltext.Sanitize(s.Path)))
				b.WriteString("\n")
				continue
			}
			b.WriteString(m.theme.BadgeWarn.Render("⚒ " + terminaltext.Sanitize(c.Describe())))
			b.WriteString("\n")
		case tools.ToolRunCommand:
			b.WriteString(m.theme.BadgeWarn.Render("⚒ run command"))
			b.WriteString("\n")
			b.WriteString(text.Render("    " + terminaltext.Sanitize(strings.TrimSpace(c.Body))))
			b.WriteString("\n")
		case tools.ToolWriteFile:
			b.WriteString(m.theme.BadgeWarn.Render("⚒ write file"))
			b.WriteString("\n")
			b.WriteString(text.Render(fmt.Sprintf("    %s (%d bytes)", terminaltext.Sanitize(c.Path), len(c.Body))))
			b.WriteString("\n")
		case tools.ToolEditFile:
			label := "⚒ edit file"
			if c.DryRun {
				label = "⚒ preview edit (dry run, reads a secret file)"
			}
			b.WriteString(m.theme.BadgeWarn.Render(label))
			b.WriteString("\n")
			if pairs := tools.EditPairs(c); len(pairs) > 1 {
				b.WriteString(text.Render(fmt.Sprintf("    %s (%d exact replacements)", terminaltext.Sanitize(c.Path), len(pairs))))
			} else {
				b.WriteString(text.Render(fmt.Sprintf("    %s (replace %d bytes with %d)", terminaltext.Sanitize(c.Path), len(c.OldText), len(c.NewText))))
			}
			b.WriteString("\n")
		case tools.ToolPersonalApps:
			header, lines := m.personalAppsApprovalLines(c)
			b.WriteString(m.theme.BadgeWarn.Render("⚒ " + terminaltext.Sanitize(header)))
			b.WriteString("\n")
			for _, line := range lines {
				b.WriteString(text.Render("    " + terminaltext.Sanitize(line)))
				b.WriteString("\n")
			}
		default:
			b.WriteString(m.theme.BadgeWarn.Render("⚒ " + terminaltext.Sanitize(c.Describe())))
			b.WriteString("\n")
		}
	}

	if m.pendingRepeatsUnresolved() {
		b.WriteString("\n")
		b.WriteString(m.theme.BadgeWarn.Render("⚠ an identical action was interrupted earlier and may already have taken effect"))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(text.Render("Do you want to proceed?"))
	b.WriteString("\n")
	rows := []string{
		"1. Yes",
		"2. Yes, allow these exact actions for 15 minutes",
		"3. No",
	}
	for i, row := range rows {
		var styled string
		if i == m.approvalIdx {
			styled = m.theme.StatusValue.Render("❯ " + row)
		} else {
			styled = m.theme.SystemNote.Render("  " + row)
		}
		b.WriteString(zone.Mark(approvalRowZoneID(i), styled))
		b.WriteString("\n")
	}
	b.WriteString(m.theme.HelpFooter.Render("↑/↓ select · enter confirm · esc cancels · y/a/n shortcuts"))
	b.WriteString("\n")
	return b.String()
}

// render builds the full-screen frame as a plain string. View() wraps it
// into the tea.View the v2 runtime expects; tests call render() directly
// when they just need the rendered text.
func (m *Model) render() string {
	if !m.ready {
		return "loading…"
	}

	usage := ""
	if m.layout.showUsage {
		usage = components.UsagePanel(m.theme, components.UsagePanelData{
			TokenHistory: m.session.TokenHistory(),
			PromptTotal:  m.session.TotalPromptTokens,
			ReplyTotal:   m.session.TotalCompletionTokens,
			Estimated:    m.session.AnyEstimated,
		}, m.width)
	}

	inputContent := m.input.View()
	if len(m.attachments) > 0 {
		if m.layout.compact && len(m.attachments) > 1 {
			inputContent = m.theme.Badge.Render(fmt.Sprintf("⌗ %d images", len(m.attachments))) +
				m.theme.HelpFooter.Render(" · ctrl+x remove last") + "\n" + inputContent
		} else {
			chips := make([]string, len(m.attachments))
			for i, img := range m.attachments {
				chips[i] = m.theme.Badge.Render(fmt.Sprintf("⌗ image %d", i+1)) +
					m.theme.HelpFooter.Render(fmt.Sprintf(" %.0f KB · ctrl+x remove", float64(len(img.Data))/1024))
			}
			inputContent = strings.Join(chips, "   ") + "\n" + inputContent
		}
	}
	if panel := m.queuePanelView(max(1, m.width-m.theme.InputPanel.GetHorizontalFrameSize()-2)); panel != "" {
		inputContent = panel + "\n" + inputContent
	}
	inputView := m.theme.InputPanel.Width(m.width - 2).Render(inputContent)
	status := m.statusView()

	help := m.theme.HelpFooter.Render("/ commands · /help shortcuts · enter send · ctrl+y copy · ctrl+o select · ctrl+c ×2 quit · F6 transcript")
	if m.transcriptFocused {
		help = m.theme.HelpFooter.Render("↑/↓ · pgup/pgdn · home/end scroll transcript · F6 composer")
	}
	if m.notice != "" {
		help = noticeBadge(m.theme, m.notice).Render(terminaltext.Sanitize(m.notice))
	}
	if len(m.pendingCalls) > 0 {
		if m.pendingBudget {
			help = m.theme.BadgeWarn.Render("⚒ tool budget spent — continue?") +
				m.theme.HelpFooter.Render("  ↑/↓ + enter · y more rounds · n final answer")
		} else {
			help = m.theme.BadgeWarn.Render(fmt.Sprintf("⚒ approve %d tool action(s)?", len(m.pendingCalls))) +
				m.theme.HelpFooter.Render("  ↑/↓ + enter · y allow · a always · n deny")
		}
	}
	// A pending approval owns the footer; otherwise any busy state (streaming
	// or an async tool batch) shows the live working line.
	if m.busy() && len(m.pendingCalls) == 0 {
		verb, start := m.workingVerb, m.streamStart
		if verb == "" {
			verb = "Working"
		}
		tokens := ""
		if m.visionCapture != nil {
			verb, start = "Observing image", m.visionCapture.startedAt
		} else if m.agentVerifying() && m.verifierActivityHeight() > 0 {
			verb, start = "Verifying", m.agentLoop.verifierStartedAt
		} else if m.thinking {
			if n := (m.streamBuf.Len() + m.reasoningLen) / 4; n > 0 {
				tokens = "↓ " + components.FormatTokens(n) + " tokens"
			}
		} else if m.activity != nil {
			verb, start = "Running tools", m.activity.startedAt
		} else if g := m.graph; g != nil && (g.phase == graphPlanning || g.phase == graphChecking) {
			verb, start = map[graphPhase]string{graphPlanning: "Planning task graph", graphChecking: "Checking graph results"}[g.phase], g.since
		}
		elapsed := ""
		if !start.IsZero() {
			elapsed = components.FormatElapsed(time.Since(start))
		}
		help = components.WorkingLine(m.theme, m.frame, verb,
			elapsed, tokens, false, m.cfg.UI.Animations) +
			"  " + zone.Mark(stopButtonZoneID, components.StopButton(m.theme, m.frame))
	}

	chatView := m.applySelectionHighlight(m.viewport.View())
	if m.modalActive() {
		chatView = m.renderModal()
	}
	sections := []string{zone.Mark(chatViewportZoneID, chatView)}
	if m.activity != nil {
		sections = append(sections, m.renderActivity())
	}
	if verifierActivity := m.renderVerifierActivity(); verifierActivity != "" {
		sections = append(sections, verifierActivity)
	}
	if usage != "" {
		sections = append(sections, usage)
	}
	if m.layout.suggestionRows > 0 {
		sections = append(sections, m.suggestionsView())
	}
	sections = append(sections, inputView, status,
		lipgloss.NewStyle().MaxWidth(m.width).Render(help))
	return lipgloss.JoinVertical(lipgloss.Left, sections...)
}

// View renders the full screen. Alt-screen and mouse reporting used to be
// tea.NewProgram options (tea.WithAltScreen(), tea.WithMouseCellMotion())
// plus runtime tea.EnableMouseCellMotion/tea.DisableMouse commands from
// ctrl+o; v2 removed both in favor of fields read fresh on every render, so
// MouseMode here just mirrors m.mouseEnabled instead of a Cmd toggling it.
func (m *Model) View() tea.View {
	// zone.Scan must run exactly once, at the outermost render — it
	// strips every zone.Mark() marker (and registers their positions)
	// from the fully composed frame. Nothing below this may re-wrap or
	// re-sanitize the result, or the markers/positions would be lost.
	v := tea.NewView(zone.Scan(m.render()))
	v.AltScreen = true
	if m.mouseEnabled {
		v.MouseMode = tea.MouseModeCellMotion
	} else {
		v.MouseMode = tea.MouseModeNone
	}
	return v
}

// Run starts the chat TUI and blocks until it exits.
func Run(opts Options) error {
	m := New(opts)
	// Belt and braces against every exit path (normal return, error, panic
	// unwinding through here, or the signal handler below): whatever happens,
	// don't leave MCP subprocesses running past the TUI's lifetime. Close is
	// nil-safe and idempotent, so this is harmless alongside quit()'s own
	// m.mcpRegistry.Close() on the happy path.
	defer m.mcpRegistry.Close()
	// Same belt-and-braces guarantee for the optional Laya decision engine's
	// MLX worker subprocess, if one was ever constructed.
	defer func() { _ = m.decisionShadow.Close() }()
	// Stops the zone manager's background worker goroutine. New() already
	// guaranteed it's initialized.
	defer zone.Close()

	// Ask the terminal to report modified Enter (Shift+Enter, Ctrl+Enter)
	// via modifyOtherKeys; unsupported terminals ignore this sequence.
	fmt.Print(enableModifyOtherKeys)
	defer fmt.Print(disableModifyOtherKeys)

	p := tea.NewProgram(m)

	var registryServer *toolapi.Server
	if opts.Config.ToolRegistry.Enabled {
		var err error
		registryServer, err = toolapi.Start(toolapi.Options{
			Listen:   opts.Config.ToolRegistry.Listen,
			TokenEnv: opts.Config.ToolRegistry.TokenEnv,
			Source:   toolRegistrySource(p),
		})
		if err != nil {
			return err
		}
		defer func() {
			timeout, err := time.ParseDuration(opts.Config.ToolRegistry.ShutdownTimeout)
			if err != nil || timeout <= 0 {
				timeout = 5 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_ = registryServer.Shutdown(ctx)
		}()
		go func() {
			if err, ok := <-registryServer.Errors(); ok {
				p.Send(toolRegistryServerErrMsg{err: err})
			}
		}()
	}

	// Route terminal/process-manager shutdown through the same graceful path
	// as Ctrl+C. A second signal or a wedged shutdown escalates after a grace.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigCh:
			p.Send(sigQuitMsg{})
		case <-done:
			return
		}
		select {
		case <-sigCh:
		case <-time.After(10 * time.Second):
		case <-done:
			return
		}
		m.mcpRegistry.Close()
		_ = m.decisionShadow.Close()
		p.Kill()
	}()
	defer signal.Stop(sigCh)

	final, err := p.Run()
	if err != nil {
		if errors.Is(err, tea.ErrProgramKilled) {
			return nil
		}
		return fmt.Errorf("run TUI: %w", err)
	}
	// The alt screen is gone now; leave the session report in the scrollback,
	// the way modern agent CLIs sign off.
	if fm, ok := final.(*Model); ok {
		fmt.Println(renderExitSummary(fm.theme, fm.exitSummary()))
	}
	return nil
}
