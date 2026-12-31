package agent

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/patrikcze/llmtui/internal/terminaltext"
)

// NewID returns a random, log-friendly run identifier.
func NewID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate agent run ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// NewRun validates limits and starts a run at the trigger stage.
func NewRun(id, request string, limits Limits, now time.Time) (*AgentRun, error) {
	id = strings.TrimSpace(id)
	request = strings.TrimSpace(request)
	if id == "" || request == "" {
		return nil, fmt.Errorf("%w: run ID and request are required", ErrInvalidTransition)
	}
	if err := validateLimits(limits); err != nil {
		return nil, err
	}
	r := &AgentRun{
		Version:   SchemaVersion,
		ID:        id,
		CreatedAt: now.UTC(),
		UpdatedAt: now.UTC(),
		Stage:     StageTrigger,
		Status:    DecisionRunning,
		Request:   request,
		Limits:    limits,
	}
	r.addEvent(now, "run_started", "agent run started")
	return r, nil
}

func validateLimits(l Limits) error {
	if l.MaxCycles <= 0 || l.MaxToolCalls <= 0 || l.MaxTokens <= 0 || l.MaxElapsed <= 0 || l.MaxRepeatedFailures <= 0 {
		return fmt.Errorf("%w: all limits must be positive", ErrBudgetExhausted)
	}
	return nil
}

// BeginContract enters the bounded, tool-free task-contract phase. A run with
// pinned criteria already has a controller-owned contract and must proceed to
// the executor through BeginCycle instead.
func (r *AgentRun) BeginContract(now time.Time) error {
	if r == nil || r.Status != DecisionRunning || (r.Stage != StageTrigger && r.Stage != StageStopCheck) || r.HasCriteria() {
		return r.transitionError(StageContract)
	}
	if r.Elapsed(now) >= r.Limits.MaxElapsed {
		return fmt.Errorf("%w: maximum elapsed time %s reached", ErrBudgetExhausted, r.Limits.MaxElapsed)
	}
	r.Stage = StageContract
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "contract_started", "tool-free task contract started")
	return nil
}

// CompleteContract pins the sole controller-owned task contract before any
// executor request can start. Empty or malformed control data cannot fall
// through to execution.
func (r *AgentRun) CompleteContract(criteria []string, now time.Time) error {
	return r.CompleteContractWithAssessments(criteria, nil, now)
}

// CompleteContractWithAssessments pins the task contract and optional
// evaluation-only metadata in one operation. A malformed optional extension
// cannot partially pin criteria or change the run stage.
func (r *AgentRun) CompleteContractWithAssessments(criteria []string, assessments map[int]CriterionAssessmentSpec, now time.Time) error {
	if r == nil || r.Status != DecisionRunning || r.Stage != StageContract {
		return r.transitionError(StageContract)
	}
	for index := range assessments {
		if index < 0 || index >= len(criteria) {
			return fmt.Errorf("%w: assessment criterion index %d is out of range", ErrMalformedControl, index)
		}
	}
	specs := make([]CriterionSpec, 0, len(criteria))
	for index, text := range criteria {
		spec := CriterionSpec{Text: text}
		if assessment, ok := assessments[index]; ok {
			assessmentCopy := assessment
			spec.Assessment = &assessmentCopy
		}
		specs = append(specs, spec)
	}
	if err := r.PinTypedCriteriaWithAssessments(specs); err != nil {
		return err
	}
	if !r.HasCriteria() {
		return fmt.Errorf("%w: task contract has no acceptance criteria", ErrMalformedControl)
	}
	r.Stage = StageTrigger
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "contract_established", fmt.Sprintf("pinned %d acceptance criteria", len(r.Criteria)))
	return nil
}

// WaitForContractInput pauses before execution when required user information
// is missing. No provider, tool, or partial executor state is resumed.
func (r *AgentRun) WaitForContractInput(reason string, now time.Time) error {
	if r == nil || r.Status != DecisionRunning || r.Stage != StageContract {
		return r.transitionError(StageContract)
	}
	r.setStatus(DecisionNeedsUserInput, now)
	r.StopReason = truncate(strings.TrimSpace(reason), 1024)
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "run_needs_user_input", r.StopReason)
	return nil
}

// maxContractInputBytes bounds all clarifications of one run together.
const maxContractInputBytes = 16 * 1024

// AddContractInput records a user clarification after the earlier ones,
// without changing the immutable original request. Each reply may only make
// sense together with those before it, so one that no longer fits is refused
// and nothing is cut. The store redacts the text on disk.
func (r *AgentRun) AddContractInput(input string, now time.Time) error {
	input = strings.TrimSpace(input)
	if r == nil || input == "" {
		return nil
	}
	combined := input
	if r.ContractInput != "" {
		combined = r.ContractInput + "\n\n" + input
	}
	if len(combined) > maxContractInputBytes {
		return fmt.Errorf("the clarifications for this run would exceed %d KB together; shorten this one or start a new run", maxContractInputBytes/1024)
	}
	r.ContractInput = combined
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "contract_input_received", "user supplied contract clarification")
	return nil
}

// MaxStoredRequestBytes bounds the request in a stored record.
const MaxStoredRequestBytes = 16 * 1024

// RequestExcerpt returns the request within limit bytes, see ExcerptEnds. It
// is for places that repeat the request next to the message itself.
func (r *AgentRun) RequestExcerpt(limit int) string {
	if r == nil {
		return ""
	}
	return ExcerptEnds(r.Request, limit)
}

// ExcerptEnds shortens text to its beginning and end with the gap marked. A
// long message is usually a document with the question before or after it, so
// both ends are kept.
func ExcerptEnds(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const markerReserve = 64
	half := (limit - markerReserve) / 2
	head, _ := terminaltext.TruncateBytes(text, half)
	start := len(text) - half
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return fmt.Sprintf("%s\n[… %d bytes omitted …]\n%s", head, start-len(head), text[start:])
}

// BeginCycle records deterministic context provenance and enters the executor.
func (r *AgentRun) BeginCycle(objective string, sources []string, now time.Time) error {
	if r == nil || r.Status != DecisionRunning || (r.Stage != StageTrigger && r.Stage != StageStopCheck) {
		return r.transitionError(StageRulesLoad)
	}
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return fmt.Errorf("%w: cycle objective is empty", ErrInvalidTransition)
	}
	if r.Cycle >= r.Limits.MaxCycles {
		return fmt.Errorf("%w: maximum %d cycles reached", ErrBudgetExhausted, r.Limits.MaxCycles)
	}
	if r.Elapsed(now) >= r.Limits.MaxElapsed {
		return fmt.Errorf("%w: maximum elapsed time %s reached", ErrBudgetExhausted, r.Limits.MaxElapsed)
	}
	r.Cycle++
	r.Objective = truncate(objective, 4096)
	r.Stage = StageRulesLoad
	r.UpdatedAt = now.UTC()
	r.Cycles = append(r.Cycles, Cycle{
		Number:         r.Cycle,
		Objective:      r.Objective,
		ContextSources: boundedStrings(sources, 32, 128),
		StartedAt:      now.UTC(),
	})
	r.addEvent(now, "rules_loaded", fmt.Sprintf("loaded %d context source(s)", len(sources)))
	r.addEvent(now, "objective_selected", r.Objective)
	r.Stage = StageExecutor
	r.addEvent(now, "execution_started", "bounded cycle execution started")
	return nil
}

// CompleteExecution records observable executor output and enters verification.
func (r *AgentRun) CompleteExecution(result ExecutionResult, now time.Time) error {
	cycle, err := r.currentCycle(StageExecutor)
	if err != nil {
		return err
	}
	result.Objective = truncate(strings.TrimSpace(result.Objective), 4096)
	if result.Objective == "" {
		result.Objective = r.Objective
	}
	boundExecution(&result)
	cycle.Execution = &result
	r.ToolCalls += ExecutedToolCalls(result.ToolCalls)
	r.AppendEvidence(CollectEvidence(cycle.Number, result))
	r.Stage = StageVerifier
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "execution_completed", result.Summary)
	r.addEvent(now, "verification_started", "fresh-context verification started")
	return nil
}

// CompleteVerification records a structured verdict and enters memory write.
func (r *AgentRun) CompleteVerification(result VerificationResult, now time.Time) error {
	cycle, err := r.currentCycle(StageVerifier)
	if err != nil {
		return err
	}
	if !validVerdict(result.Verdict) {
		return fmt.Errorf("%w: unknown verdict %q", ErrMalformedControl, result.Verdict)
	}
	boundVerification(&result)
	// New evidence is a mechanical fact, not a verifier claim: a semantic
	// verdict may not assert progress the executor's observable record does
	// not contain. (It may still under-claim; that direction is harmless.)
	if cycle.Execution != nil {
		result.NewEvidence = result.NewEvidence && cycle.Execution.NewEvidence
	}
	// Criteria are controller state: proposals pin exactly once, updates
	// apply only to pinned IDs, and both happen before the failure
	// fingerprint so repeated-failure detection sees the updated set.
	r.PinCriteria(result.ProposedCriteria)
	if cycle.Execution != nil {
		r.constrainRequiredReadVerification(&result, *cycle.Execution)
	}
	r.ApplyCriteriaUpdates(result.CriteriaUpdates, cycle.Number)
	cycle.Verification = &result
	r.AppendEvidence([]EvidenceItem{{
		Cycle: cycle.Number, Kind: EvidenceSemantic, Source: "verifier",
		Summary: string(result.Verdict) + ": " + result.Summary,
		Success: result.Verdict == VerificationPassed,
	}})
	r.updateFailureCount(result)
	r.Stage = StageMemoryWrite
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "verification_completed", string(result.Verdict)+": "+result.Summary)
	return nil
}

// maxMemorySummaryBytes bounds MemoryEntry.ExecutionSummary. The full
// (4 KiB-bounded) summary already lives on the cycle's ExecutionResult;
// the memory entry is a concise recap, and duplicating the full text there
// doubled the largest per-cycle contribution to persisted record size.
const maxMemorySummaryBytes = 1024

// WriteMemory creates one concise cycle entry and enters the stop check.
func (r *AgentRun) WriteMemory(now time.Time) error {
	cycle, err := r.currentCycle(StageMemoryWrite)
	if err != nil {
		return err
	}
	if cycle.Execution == nil || cycle.Verification == nil {
		return fmt.Errorf("%w: cycle is missing execution or verification", ErrInvalidTransition)
	}
	r.Memory = append(r.Memory, MemoryEntry{
		Cycle:             cycle.Number,
		Objective:         cycle.Objective,
		ExecutionSummary:  truncate(cycle.Execution.Summary, maxMemorySummaryBytes),
		Verdict:           cycle.Verification.Verdict,
		Verification:      cycle.Verification.Summary,
		ToolCalls:         boundedStrings(formatToolCalls(cycle.Execution.ToolCalls), 32, 256),
		FailedCriteria:    append([]string(nil), cycle.Verification.FailedCriteria...),
		RemainingCriteria: append([]string(nil), cycle.Verification.RemainingCriteria...),
		Artifacts:         append([]string(nil), cycle.Execution.Artifacts...),
		RecommendedNext:   cycle.Verification.RecommendedNext,
		RecordedAt:        now.UTC(),
	})
	if len(r.Memory) > r.Limits.MaxCycles {
		r.Memory = r.Memory[len(r.Memory)-r.Limits.MaxCycles:]
	}
	r.Stage = StageStopCheck
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "memory_written", "bounded cycle summary recorded")
	return nil
}

// ApplyStop records a stop-policy outcome. Continue and retry keep the run
// active at the stop-check boundary; every other outcome is terminal.
func (r *AgentRun) ApplyStop(stop StopResult, now time.Time) error {
	if r == nil || r.Stage != StageStopCheck || r.Status != DecisionRunning {
		return r.transitionError(StageStopCheck)
	}
	if stop.Decision == DecisionRunning || stop.Decision == "" {
		return fmt.Errorf("%w: stop decision is not explicit", ErrInvalidTransition)
	}
	r.StopReason = truncate(stop.Reason, 1024)
	r.UpdatedAt = now.UTC()
	cycle := &r.Cycles[len(r.Cycles)-1]
	cycle.CompletedAt = now.UTC()
	if stop.Decision == DecisionContinue || stop.Decision == DecisionRetry {
		r.Objective = truncate(strings.TrimSpace(stop.NextObjective), 4096)
		r.addEvent(now, string(stop.Decision), r.StopReason)
		return nil
	}
	r.setStatus(stop.Decision, now)
	r.addEvent(now, "run_"+string(stop.Decision), r.StopReason)
	return nil
}

// Cancel marks a non-terminal run cancelled at any stage.
func (r *AgentRun) Cancel(reason string, now time.Time) {
	if r == nil || (r.Status != DecisionRunning && r.Status != DecisionNeedsUserInput) {
		return
	}
	r.setStatus(DecisionCancelled, now)
	r.StopReason = truncate(reason, 1024)
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "run_cancelled", r.StopReason)
}

// WaitForUserInput pauses an active executor cycle without completing or
// verifying it. The incomplete provider/tool exchange is intentionally not
// serialized in AgentRun; a persisted resume starts a fresh cycle instead.
func (r *AgentRun) WaitForUserInput(reason string, now time.Time) error {
	if r == nil || r.Status != DecisionRunning || r.Stage != StageExecutor {
		return r.transitionError(StageExecutor)
	}
	r.setStatus(DecisionNeedsUserInput, now)
	r.StopReason = truncate(strings.TrimSpace(reason), 1024)
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "run_needs_user_input", r.StopReason)
	return nil
}

// ContinueExecutorWithUserInput resumes only a live, process-local executor
// pause. Persisted runs must use Resume, which begins a fresh cycle and never
// reconstructs an incomplete tool protocol exchange.
func (r *AgentRun) ContinueExecutorWithUserInput(now time.Time) error {
	if r == nil || r.Status != DecisionNeedsUserInput || r.Stage != StageExecutor {
		return r.transitionError(StageExecutor)
	}
	r.setStatus(DecisionRunning, now)
	r.StopReason = ""
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "user_input_received", "live executor continuation resumed")
	return nil
}

// AbandonCycle ends the run with a terminal decision from inside an executor
// cycle, first committing the cycle's bounded observable execution as a
// Partial record. Without this, a run stopped mid-cycle (no-progress block,
// budget ceiling, provider failure) persisted only its status: the tool
// receipts, typed errors, and changed files of that cycle were lost. The
// partial record also contributes to ToolCalls and the evidence ledger,
// exactly as a completed cycle's execution would. It never verifies,
// decides, or writes memory.
func (r *AgentRun) AbandonCycle(result ExecutionResult, decision Decision, reason string, now time.Time) error {
	if !isTerminal(decision) {
		return fmt.Errorf("%w: cannot abandon a cycle as %s", ErrInvalidTransition, decision)
	}
	cycle, err := r.currentCycle(StageExecutor)
	if err != nil {
		return err
	}
	result = cloneExecution(result)
	result.Objective = truncate(strings.TrimSpace(result.Objective), 4096)
	if result.Objective == "" {
		result.Objective = r.Objective
	}
	boundExecution(&result)
	result.Partial = true
	cycle.Execution = &result
	cycle.CompletedAt = now.UTC()
	r.ToolCalls += ExecutedToolCalls(result.ToolCalls)
	r.AppendEvidence(CollectEvidence(cycle.Number, result))
	r.addEvent(now, "execution_abandoned", fmt.Sprintf("partial execution recorded: %d tool call(s), %d changed file(s)", len(result.ToolCalls), len(result.ChangedFiles)))
	return r.Terminate(decision, reason, now)
}

// CheckpointExecution records the executor's bounded observable progress so
// far as a Partial record without changing stage, status, or accounting —
// used before a live pause so a process exit during the wait does not lose
// what already ran. A later CompleteExecution replaces it and does the
// accounting once; Resume marks it interrupted.
func (r *AgentRun) CheckpointExecution(result ExecutionResult, now time.Time) error {
	cycle, err := r.currentCycle(StageExecutor)
	if err != nil {
		return err
	}
	result = cloneExecution(result)
	if result.Objective = strings.TrimSpace(result.Objective); result.Objective == "" {
		result.Objective = r.Objective
	}
	result.Objective = truncate(result.Objective, 4096)
	boundExecution(&result)
	result.Partial = true
	cycle.Execution = &result
	r.UpdatedAt = now.UTC()
	return nil
}

// Terminate records an exceptional terminal outcome from any active stage.
// Normal cycle completion must still use Decide and ApplyStop.
func (r *AgentRun) Terminate(decision Decision, reason string, now time.Time) error {
	if r == nil || r.Status != DecisionRunning || !isTerminal(decision) {
		return fmt.Errorf("%w: cannot terminate as %s", ErrInvalidTransition, decision)
	}
	r.setStatus(decision, now)
	r.StopReason = truncate(reason, 1024)
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "run_"+string(decision), r.StopReason)
	return nil
}

// Resume normalizes a persisted parked, input-blocked, or interrupted run to
// the stop-check boundary so the caller can begin a fresh cycle. It never
// replays an incomplete executor or tool call.
func (r *AgentRun) Resume(nextObjective string, now time.Time) error {
	if r == nil {
		return fmt.Errorf("%w: cannot resume a nil run", ErrInvalidTransition)
	}
	switch r.Status {
	case DecisionRunning, DecisionParked, DecisionNeedsUserInput, DecisionVerificationUnavailable:
	default:
		return fmt.Errorf("%w: run status %s is terminal", ErrInvalidTransition, r.Status)
	}
	if r.Cycle >= r.Limits.MaxCycles {
		return fmt.Errorf("%w: maximum %d cycles reached", ErrBudgetExhausted, r.Limits.MaxCycles)
	}
	if r.Elapsed(now) >= r.Limits.MaxElapsed {
		return fmt.Errorf("%w: maximum elapsed time %s reached", ErrBudgetExhausted, r.Limits.MaxElapsed)
	}
	if cycle := r.LatestCycle(); cycle != nil && cycle.Episode != nil && (cycle.Execution == nil || cycle.Execution.Partial) {
		// This cycle's executor episode never reached CompleteExecution, so
		// its live counters/progress describe abandoned, unfinished work —
		// mark that explicitly rather than leaving the persisted record
		// looking like an ordinary completed checkpoint. Resume below never
		// reconstructs or replays it; a fresh cycle starts with Episode nil.
		cycle.Episode.Interrupted = true
	}
	r.setStatus(DecisionRunning, now)
	r.Stage = StageStopCheck
	r.StopReason = ""
	if nextObjective = strings.TrimSpace(nextObjective); nextObjective != "" {
		r.Objective = truncate(nextObjective, 4096)
	}
	r.UpdatedAt = now.UTC()
	r.addEvent(now, "run_resumed", "resumed with a fresh cycle; incomplete execution was not replayed")
	return nil
}

// RecordUsage accounts provider usage for hard or diagnostic budgets.
func (r *AgentRun) RecordUsage(prompt, completion int, now time.Time) {
	if r == nil {
		return
	}
	r.PromptTokens += max(prompt, 0)
	r.CompletionTokens += max(completion, 0)
	r.UpdatedAt = now.UTC()
}

// RecordContextCompression appends a diagnostic event noting that a
// request in this cycle triggered context-budget compression: the strategy,
// how many older messages were compacted out of the verbatim window, and
// the estimated used/budget token counts. Without this, whether truncation
// or summarization ate evidence the executor needed can only be
// reconstructed after the fact from message sizes. Every compacting request
// — including tool-round continuations, where long episodes actually
// compact — reports here, so consecutive identical compactions in one cycle
// (same strategy and compacted count) are recorded once to keep the
// bounded event log from filling with repeats.
func (r *AgentRun) RecordContextCompression(strategy string, compacted, used, budget int, now time.Time) {
	if r == nil {
		return
	}
	key := fmt.Sprintf("strategy=%s compacted=%d", strategy, compacted)
	for i := len(r.Events) - 1; i >= 0; i-- {
		event := r.Events[i]
		if event.Cycle != r.Cycle {
			break
		}
		if event.Kind == "context_compressed" {
			if strings.HasPrefix(event.Detail, key+" ") {
				return
			}
			break
		}
	}
	r.addEvent(now, "context_compressed", fmt.Sprintf("%s used=%d budget=%d", key, used, budget))
}

// LatestCycle returns the current cycle or nil before the first cycle.
func (r *AgentRun) LatestCycle() *Cycle {
	if r == nil || len(r.Cycles) == 0 {
		return nil
	}
	return &r.Cycles[len(r.Cycles)-1]
}

func (r *AgentRun) currentCycle(stage Stage) (*Cycle, error) {
	if r == nil || r.Status != DecisionRunning || r.Stage != stage || len(r.Cycles) == 0 {
		return nil, r.transitionError(stage)
	}
	return &r.Cycles[len(r.Cycles)-1], nil
}

func (r *AgentRun) transitionError(want Stage) error {
	if r == nil {
		return fmt.Errorf("%w: nil run cannot enter %s", ErrInvalidTransition, want)
	}
	return fmt.Errorf("%w: run %s is %s/%s, cannot enter %s", ErrInvalidTransition, r.ID, r.Stage, r.Status, want)
}

func (r *AgentRun) addEvent(now time.Time, kind, detail string) {
	e := Event{Time: now.UTC(), RunID: r.ID, Cycle: r.Cycle, Stage: r.Stage, Kind: kind, Detail: truncate(detail, 512)}
	r.Events = append(r.Events, e)
	if len(r.Events) > MaxEvents {
		r.Events = r.Events[len(r.Events)-MaxEvents:]
	}
}

// NoteDiagnostic appends one bounded observability event without changing the
// run's status or stage. It exists so the controller can persist a decisive
// piece of evidence (e.g. the raw model control output that caused a contract
// park) into the run record for later inspection. detail is truncated to the
// standard 512-byte event bound and must carry no credential, tool output, or
// hidden reasoning — the same contract as every other Event.
func (r *AgentRun) NoteDiagnostic(now time.Time, kind, detail string) {
	if r == nil || strings.TrimSpace(detail) == "" {
		return
	}
	r.addEvent(now, kind, detail)
}

func (r *AgentRun) updateFailureCount(v VerificationResult) {
	if v.Verdict == VerificationPassed {
		r.FailureKey = ""
		r.RepeatedFailures = 0
		return
	}
	key := r.failureKey(v)
	if key == r.FailureKey {
		r.RepeatedFailures++
	} else {
		r.FailureKey = key
		r.RepeatedFailures = 1
	}
}

// failureKey fingerprints a non-passed cycle for repeated-failure detection.
// With pinned criteria it keys on the verdict plus the unresolved criterion
// IDs — immune to phrasing drift in verifier prose. Without criteria it
// falls back to the historical text-based key.
func (r *AgentRun) failureKey(v VerificationResult) string {
	if r.HasCriteria() {
		return string(v.Verdict) + "\x00" + r.unresolvedCriteriaKey()
	}
	return strings.Join([]string{
		string(v.Verdict),
		strings.ToLower(strings.TrimSpace(v.Summary)),
		strings.Join(v.FailedCriteria, "\x00"),
		strings.ToLower(strings.TrimSpace(v.RecommendedNext)),
	}, "\x00")
}

func validVerdict(v VerificationVerdict) bool {
	switch v {
	case VerificationPassed, VerificationFailed, VerificationInconclusive, VerificationBlocked:
		return true
	}
	return false
}

// cloneExecution copies every slice in an execution result, so bounding and
// storing the copy can never alias the caller's live, still-growing record.
func cloneExecution(in ExecutionResult) ExecutionResult {
	out := in
	out.ToolCalls = append([]ToolCallRecord(nil), in.ToolCalls...)
	out.Artifacts = append([]string(nil), in.Artifacts...)
	out.ChangedFiles = append([]string(nil), in.ChangedFiles...)
	out.TestsRun = append([]TestResult(nil), in.TestsRun...)
	out.Errors = append([]RunError(nil), in.Errors...)
	out.ReadObservations = append([]ReadObservation(nil), in.ReadObservations...)
	return out
}

func boundExecution(r *ExecutionResult) {
	r.Summary = truncate(r.Summary, 4096)
	r.SuggestedNext = truncate(r.SuggestedNext, 2048)
	if len(r.ToolCalls) > 128 {
		r.ToolCalls = r.ToolCalls[:128]
	}
	for i := range r.ToolCalls {
		r.ToolCalls[i].ID = truncate(r.ToolCalls[i].ID, 128)
		r.ToolCalls[i].Name = truncate(r.ToolCalls[i].Name, 256)
		r.ToolCalls[i].Summary = truncate(r.ToolCalls[i].Summary, 512)
		if !ValidToolErrorCode(r.ToolCalls[i].ErrorCode) {
			r.ToolCalls[i].ErrorCode = ""
		}
	}
	r.Artifacts = boundedStrings(r.Artifacts, 64, 512)
	r.ChangedFiles = boundedStrings(r.ChangedFiles, 64, 512)
	if len(r.TestsRun) > 64 {
		r.TestsRun = r.TestsRun[:64]
	}
	if len(r.Errors) > 32 {
		r.Errors = r.Errors[:32]
	}
}

func boundVerification(r *VerificationResult) {
	r.Summary = truncate(r.Summary, 4096)
	r.Evidence = boundedStrings(r.Evidence, 64, 512)
	r.FailedCriteria = boundedStrings(r.FailedCriteria, 64, 512)
	r.RemainingCriteria = boundedStrings(r.RemainingCriteria, 64, 512)
	// 16/256 keeps a question overlay usable — a picker list of hundreds of
	// entries or paragraph-length options would not be, regardless of what a
	// model returns.
	r.UserOptions = boundedStrings(r.UserOptions, 16, 256)
	r.RecommendedNext = truncate(r.RecommendedNext, 2048)
	r.ProposedCriteria = boundedStrings(r.ProposedCriteria, MaxCriteria, 256)
	if len(r.CriteriaUpdates) > MaxCriteria {
		r.CriteriaUpdates = r.CriteriaUpdates[:MaxCriteria]
	}
	for i := range r.CriteriaUpdates {
		r.CriteriaUpdates[i].ID = truncate(strings.TrimSpace(r.CriteriaUpdates[i].ID), 32)
		r.CriteriaUpdates[i].Note = truncate(r.CriteriaUpdates[i].Note, 256)
	}
	if r.Confidence < 0 {
		r.Confidence = 0
	}
	if r.Confidence > 1 {
		r.Confidence = 1
	}
}

// formatToolCalls renders one compact "name(detail) succeeded|failed: kind"
// line per call, for MemoryEntry.ToolCalls.
func formatToolCalls(calls []ToolCallRecord) []string {
	if len(calls) == 0 {
		return nil
	}
	lines := make([]string, 0, len(calls))
	for _, call := range calls {
		outcome := "succeeded"
		if !call.Succeeded {
			outcome = "failed"
			if call.ErrorKind != "" {
				outcome += ": " + string(call.ErrorKind)
				if call.ErrorCode != "" {
					outcome += "/" + call.ErrorCode
				}
			}
		}
		if call.Detail != "" {
			lines = append(lines, fmt.Sprintf("%s(%s) %s", call.Name, call.Detail, outcome))
		} else {
			lines = append(lines, fmt.Sprintf("%s %s", call.Name, outcome))
		}
	}
	return lines
}

func boundedStrings(values []string, count, width int) []string {
	if len(values) > count {
		values = values[:count]
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, truncate(value, width))
		}
	}
	return out
}

func truncate(value string, maxBytes int) string {
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	prefix, _ := terminaltext.TruncateBytes(value, maxBytes)
	return prefix + "…"
}

func hasErrorKind(errorsIn []RunError, kinds ...ErrorKind) bool {
	for _, item := range errorsIn {
		for _, kind := range kinds {
			if item.Kind == kind {
				return true
			}
		}
	}
	return false
}

// setStatus is the only writer of Status. It keeps human-wait accounting:
// entering needs_user_input opens a pause, and leaving it (answer, resume,
// cancel) adds the pause to PausedFor.
func (r *AgentRun) setStatus(status Decision, now time.Time) {
	waiting := status == DecisionNeedsUserInput
	switch {
	case waiting && r.PausedAt.IsZero():
		r.PausedAt = now.UTC()
	case !waiting && !r.PausedAt.IsZero():
		r.PausedFor += max(now.Sub(r.PausedAt), 0)
		r.PausedAt = time.Time{}
	}
	r.Status = status
}

// Elapsed is the run's active time: wall-clock time since CreatedAt minus
// time spent waiting for the human, including a pause still in progress.
// Limits.MaxElapsed bounds this, not raw wall-clock time (audit P3-9).
func (r *AgentRun) Elapsed(now time.Time) time.Duration {
	if r == nil {
		return 0
	}
	paused := r.PausedFor
	if !r.PausedAt.IsZero() {
		paused += max(now.Sub(r.PausedAt), 0)
	}
	return max(now.Sub(r.CreatedAt)-paused, 0)
}

// RemainingElapsed is how much of Limits.MaxElapsed is left at now; it is
// zero or negative once the budget is spent.
func (r *AgentRun) RemainingElapsed(now time.Time) time.Duration {
	if r == nil {
		return 0
	}
	return r.Limits.MaxElapsed - r.Elapsed(now)
}

func isTerminal(d Decision) bool {
	return d != DecisionRunning && d != DecisionContinue && d != DecisionRetry
}

var _ error = RunError{}
