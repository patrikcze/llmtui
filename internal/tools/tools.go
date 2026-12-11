// Package tools lets the assistant work with files in the directory llmtui
// was launched from. Tool calls are fenced blocks the model emits in its
// reply — no native function-calling support is required, so this works
// with any local model:
//
//	```tool write_file scripts/hello.sh
//	#!/bin/sh
//	echo hello
//	```
//
// Execution is confined to the workspace root: absolute paths and anything
// escaping the root are rejected.
//
// There is deliberately no delete tool. move_file renames within the
// workspace but never replaces an existing destination, and every mutating
// tool (write_file, edit_file, create_directory, move_file) shares one
// write admission: the write guardrails, symlink-evaluated confinement, and
// refusal to act through a symlink path component. sequential_thinking is
// the one stateful non-filesystem tool; its bounded log lives on the Runner
// and is never persisted.
package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/patrikcze/llmtui/internal/entity"
	"github.com/patrikcze/llmtui/internal/isolation"
	"github.com/patrikcze/llmtui/internal/personalapps"
	"github.com/patrikcze/llmtui/internal/procutil"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/terminaltext"
	"github.com/patrikcze/llmtui/internal/web"
)

// ResultsPrefix marks the follow-up message that carries tool output back to
// the model. The TUI also uses it to restyle those messages in the viewport.
const ResultsPrefix = "[tool results]"

// Known tool names.
const (
	ToolListDir      = "list_dir"
	ToolReadFile     = "read_file"
	ToolGlob         = "glob"
	ToolGrep         = "grep"
	ToolWriteFile    = "write_file"
	ToolRunCommand   = "run_command"
	ToolWebSearch    = "web_search"
	ToolWebFetch     = "web_fetch"
	ToolLocalContext = "local_context"
	ToolSearch       = "tool_search"
	// ToolAskUser pauses the current tool loop until the human supplies one
	// answer. The TUI controller handles the pause; Runner never executes it.
	ToolAskUser = "ask_user"
	// ToolSkillLoad activates a skill (declarative task instructions) for the
	// current agent run. It executes no code and grants no permissions: the
	// skill body is included by the prompt composer on the next inference.
	ToolSkillLoad = "skill_load"
	// ToolEditFile replaces one exact, unique text fragment in an existing
	// workspace file. It shares write_file's guardrails and approval class and
	// adds a stale-content precondition; it never creates a file.
	ToolEditFile = "edit_file"
	// ToolPersonalApps is the optional Apple Mail/Calendar integration. The
	// block body (fenced) or function arguments (native) are one JSON
	// envelope {"operation":"...","arguments":{...}} that internal/personalapps
	// decodes and validates in full; Runner does no parsing of its own beyond
	// a size check. See personal_apps.go.
	ToolPersonalApps = "personal_apps"
	// ToolGetEntityDetails is a read-only controller capability. The TUI
	// resolves it against its session-local entity registry.
	ToolGetEntityDetails = "get_entity_details"
	// ToolReadMultipleFiles reads several workspace files in one call; a
	// failing path is reported inline and never aborts the others.
	ToolReadMultipleFiles = "read_multiple_files"
	// ToolGetFileInfo returns one path's metadata (type, size, permissions,
	// timestamps) without reading its content.
	ToolGetFileInfo = "get_file_info"
	// ToolDirectoryTree returns a bounded recursive JSON tree of a directory.
	ToolDirectoryTree = "directory_tree"
	// ToolCreateDirectory creates a workspace directory and any missing
	// parents; an existing directory is success with no change.
	ToolCreateDirectory = "create_directory"
	// ToolMoveFile moves or renames a file or directory inside the
	// workspace. It never replaces an existing destination and never
	// deletes anything.
	ToolMoveFile = "move_file"
)

// read_file optional line-range bounds. DefaultReadLimit applies when a range
// is requested with only an offset; MaxReadLimit is the hard ceiling so one
// call cannot pull an unbounded slice of a large file into model context.
const (
	DefaultReadLimit = 200
	MaxReadLimit     = 500
	// MaxReadScanBytes bounds how far a ranged read may scan while looking
	// for a late line window. The returned body remains bounded by maxKB;
	// this separate ceiling prevents a request for a far-away range from
	// turning into an unbounded full-file traversal.
	MaxReadScanBytes = 64 << 20
)

// CanonicalReadRange normalizes read_file's optional line range. ranged is
// false for a whole-file read (both arguments omitted or non-positive), which
// keeps the legacy behavior byte-for-byte. When ranged, start is the 1-based
// first line and count the bounded number of lines. It never reports an
// error — call ValidateReadRange first for the model-facing checks.
func CanonicalReadRange(offset, limit int) (start, count int, ranged bool) {
	if offset <= 0 && limit <= 0 {
		return 0, 0, false
	}
	start = offset
	if start < 1 {
		start = 1
	}
	count = limit
	if count <= 0 {
		count = DefaultReadLimit
	}
	if count > MaxReadLimit {
		count = MaxReadLimit
	}
	return start, count, true
}

// ValidateReadRange rejects a read_file range a model can correct from: a
// negative bound, or a limit past the hard ceiling. Omitted (zero) bounds are
// valid — they select the legacy whole-file read or the default line count.
func ValidateReadRange(offset, limit int) error {
	if offset < 0 {
		return fmt.Errorf("read_file offset must be 1 or greater (1-based line number)")
	}
	if limit < 0 {
		return fmt.Errorf("read_file limit must be 1 or greater")
	}
	if limit > MaxReadLimit {
		return fmt.Errorf("read_file limit %d exceeds the maximum of %d lines; page through the file with successive offset values", limit, MaxReadLimit)
	}
	return nil
}

// ValidateReadArguments validates mutually exclusive line and byte
// continuations before any filesystem or resource I/O.
func ValidateReadArguments(offset, limit int, byteOffset *int64) error {
	if err := ValidateReadRange(offset, limit); err != nil {
		return err
	}
	if byteOffset != nil {
		if *byteOffset < 0 {
			return fmt.Errorf("read_file byte_offset must be zero or greater")
		}
		if offset != 0 || limit != 0 {
			return fmt.Errorf("read_file byte_offset cannot be combined with offset or limit")
		}
	}
	return nil
}

// ValidateReadSelectors enforces the protocol-level exactly-one selector
// contract before a read reaches filesystem or resource I/O.
func ValidateReadSelectors(path, resourceID string) error {
	hasPath := strings.TrimSpace(path) != ""
	hasResource := strings.TrimSpace(resourceID) != ""
	if hasPath == hasResource {
		return fmt.Errorf("read_file requires exactly one of path or resource_id")
	}
	return nil
}

// Call is one tool invocation: parsed from a fenced block in an assistant
// reply, or converted from a native function call (in which case ID is set
// and the results must go back as role:"tool" messages).
type Call struct {
	ID   string
	Tool string
	Path string
	Body string
	// Filter optionally narrows search tools (for example grep's file glob).
	Filter string
	// Search options are shared by native and fenced grep forms. A nil
	// CaseSensitive preserves legacy regex-body behavior and resolves to true.
	SearchLiteral       bool
	SearchCaseSensitive *bool
	SearchContext       int
	SearchLimit         int
	SearchCursor        string
	// Offset and Limit are read_file's optional 1-based line range. Both zero
	// (or negative) means a whole-file read, preserving the legacy behavior.
	// See CanonicalReadRange / ValidateReadRange.
	Offset int
	Limit  int
	// ByteOffset is an optional raw-byte continuation. A pointer preserves
	// presence so offset zero is distinct from omission.
	ByteOffset *int64
	// ResourceID is read_file's alternative selector: a previously published
	// entity.Registry body (Registry.Publish/OpenBody) to recover instead of
	// a workspace path. Exactly one of Path/ResourceID may be set for read_file;
	// ToolGrep also uses it as its retained-body search target.
	ResourceID string
	// OldText and NewText carry edit_file's single exact replacement. OldText
	// must match the target file exactly once; NewText may be empty (a
	// controlled deletion of that exact fragment).
	OldText string
	NewText string
	// Edits and EditCount carry edit_file's optional multi-replacement form
	// (EditCount 0 means the single OldText/NewText pair). DryRun previews
	// an edit as a diff without writing. See EditPairs and EditIdentity.
	Edits     [MaxEditFileEdits]EditPair
	EditCount int
	DryRun    bool
	// Destination is move_file's target path; Path is its source.
	Destination string
	// Thinking carries sequential_thinking's step metadata; the thought text
	// itself is in Body.
	Thinking ThinkingStep
	// Paths and PathCount carry read_multiple_files' workspace paths. A
	// fixed array keeps Call comparable.
	Paths     [MaxReadMultipleFiles]string
	PathCount int
	// ExpectedResourceID is the model-facing opaque snapshot selector for an
	// edit. ExpectedVersion is controller-resolved metadata and never comes
	// from provider JSON directly.
	ExpectedResourceID string
	ExpectedVersion    *entity.FileVersion
	// InputErr records malformed native JSON arguments. The call remains in
	// the batch so the model receives a correlated tool error, but Execute
	// must not run a zero-valued approximation of the requested operation.
	InputErr string
	// ArgumentNotes names the properties the native argument decoder
	// coerced from an unambiguous scalar spelling (e.g. "limit=integer" for
	// "limit":"200"), comma-joined, for content-free diagnostics only — it
	// never holds an argument value. The call executes with the coerced
	// values. A string, not a slice, keeps Call comparable.
	ArgumentNotes string
	// Max caps web_search results (native max_results argument) and
	// web_research's pages read (max_sources).
	Max int
	// WebQueries and WebQueryCount carry web_research's optional search
	// queries. A fixed array keeps Call comparable.
	WebQueries    [MaxWebResearchQueries]string
	WebQueryCount int
	// WebCacheMode and WebRefreshEpoch control web_fetch freshness admission.
	// Empty mode is auto; refresh epochs are controller-owned opaque values.
	WebCacheMode    string
	WebRefreshEpoch string
	WebCacheMaxAge  int
	// Freshness is an explicit caller-supplied observation epoch for volatile
	// read tools. Reusing the same token remains the same operation; changing
	// it deliberately requests a new poll without disguising it through
	// incidental argument variation.
	Freshness string
	// ContextKind selects local_context's bounded read-only collector.
	ContextKind string
	// SearchQuery carries a local tool_search or get_entity_details query.
	SearchQuery string
	// EntityIDs and EntityLevel carry get_entity_details' controller-only
	// request. They are validated before the TUI resolves them.
	EntityIDs       [MaxEntityDetailsIDs]string
	EntityIDCount   int
	EntityLevel     string
	EntityKinds     [MaxEntityDetailsKinds]string
	EntityKindCount int
	// Question, Choices, and AllowText carry ask_user's bounded interaction
	// request. They are controller state, not approval or execution authority.
	Question    string
	Choices     [MaxAskUserChoices]string
	ChoiceCount int
	AllowText   bool

	// MCPServer, when non-empty, marks this as a call to an MCP server's
	// tool rather than a built-in one. MCPTool is the tool's name on that
	// server, and MCPArgs is the raw JSON arguments to pass through
	// unparsed — MCP tool schemas are arbitrary and unknown to this
	// package, unlike the built-in tools' hand-mapped Path/Body/Max.
	MCPServer string
	MCPTool   string
	MCPArgs   string
}

// Result is the outcome of executing one call. Diff is a display-only
// rendering of what a write_file changed (see RenderWriteDiff); it is shown
// in the TUI but never sent to the model.
//
// Meta is the additive typed outcome/coverage/window envelope (see
// result.go). It is populated by every in-package producer and by the
// controller-only producers in internal/tui that build a Result directly
// (ask_user, tool_search, get_entity_details, MCP). A Result built before
// Phase 1a landed, or by a path this phase did not reach, carries a
// zero-value Meta (Meta.Outcome == "") — callers that read Meta must treat
// that as "not classified," not as OutcomeUnknown, which is a distinct,
// explicit value.
type Result struct {
	Call     Call
	Output   string
	Diff     string
	Err      error
	Entities []entity.Candidate
	// Captures is an additive, unpublished set of bounded bodies this result's
	// producer retained beyond what Output shows (e.g. run_command's full
	// bounded-capture buffer when its preview was truncated). It is nil for
	// every producer this phase does not wire (everything except a capped
	// run_command) and for a run_command result whose output was not capped —
	// there is nothing beyond Output to retain in that case. The TUI layer
	// (internal/tui/entity_context.go) publishes these into the entity
	// registry; this package never publishes anything itself.
	Captures []Capture
	// References are ephemeral controller metadata attached to the message
	// carrying this result. They identify entities/resources registered after
	// successful delivery; providers ignore them and history does not persist
	// them.
	References []provider.MessageReference
	// ResourceID is filled by the controller when a Capture is published.
	ResourceID string
	Meta       ResultMeta
}

// fenceOpen matches a tool block opener: 3+ backticks, "tool", name, optional path.
var fenceOpen = regexp.MustCompile("^(`{3,})tool[ \t]+([A-Za-z0-9_.-]+)(?:[ \t]+(.+?))?[ \t]*$")

// Parse extracts tool calls from an assistant reply. A block opens with a
// fence whose info string is "tool <name> [path]" and closes at a line of at
// least as many backticks; longer fences may wrap bodies that themselves
// contain code fences.
func Parse(reply string) []Call {
	var calls []Call
	lines := strings.Split(reply, "\n")
	for i := 0; i < len(lines); i++ {
		open := fenceOpen.FindStringSubmatch(strings.TrimRight(lines[i], "\r"))
		if open == nil {
			continue
		}
		closing := regexp.MustCompile("^`{" + fmt.Sprint(len(open[1])) + ",}[ \t]*$")
		var body []string
		closed := false
		for j := i + 1; j < len(lines); j++ {
			if closing.MatchString(strings.TrimRight(lines[j], "\r")) {
				call := Call{Tool: open[2], Path: strings.TrimSpace(open[3]), Body: joinBody(body)}
				liftFenceLineJSON(&call)
				if op := personalapps.Operation(call.Tool); op.Valid() {
					// Fenced personal_apps tools are named one-per-operation
					// (PersonalAppsFencedForms), matching native tool-calling's
					// own one-per-operation schema, so a model calls them like
					// every other fenced tool. internal/personalapps.ParseRequest
					// still requires the combined {"operation","arguments"}
					// envelope; that reshaping happens here, once, built from
					// data this file fully controls — the tool name the fence
					// marker itself named — never inferred from the model's own
					// body shape. See personalAppsEnvelope's own doc comment for
					// why that distinction matters.
					body := call.Body
					call.Path = ""
					if len(body) > MaxPersonalAppsPayloadBytes {
						call.InputErr = fmt.Sprintf("%s arguments exceed the %d byte limit", op, MaxPersonalAppsPayloadBytes)
					} else if env, err := personalAppsEnvelope(op, body); err != nil {
						call.InputErr = fmt.Sprintf("%s arguments are not valid JSON: %v", op, err)
					} else {
						call.Body = env
					}
					call.Tool = ToolPersonalApps
				} else {
					switch call.Tool {
					case ToolAskUser:
						decodeAskUserBody(&call)
					case ToolLocalContext:
						decodeLocalContextBody(&call)
					case ToolSearch:
						decodeToolSearchBody(&call)
					case ToolGetEntityDetails:
						decodeEntityDetailsBody(&call)
					case ToolReadFile:
						decodeReadFileBody(&call)
					case ToolGrep:
						decodeSearchBody(&call)
					case ToolGlob, ToolListDir:
						decodeListingBody(&call)
					case ToolReadMultipleFiles:
						decodeReadMultipleBody(&call)
					case ToolDirectoryTree:
						decodeDirectoryTreeBody(&call)
					case ToolMoveFile:
						decodeMoveFileBody(&call)
					case ToolSequentialThinking:
						decodeThinkingArgs(&call, call.Body)
					case ToolEditFile:
						decodeEditFileBody(&call)
					case ToolWriteFile:
						decodeWriteFileBody(&call)
					case ToolWebFetch:
						decodeWebFetchBody(&call)
					case ToolWebResearch:
						decodeWebResearchBody(&call)
					case ToolPersonalApps:
						decodePersonalAppsBody(&call)
					}
				}
				if server, tool, ok := SplitMCPToolName(call.Tool); ok {
					call.MCPServer, call.MCPTool = server, tool
					call.MCPArgs = strings.TrimSpace(call.Body)
					if call.MCPArgs == "" {
						call.MCPArgs = "{}"
					}
				}
				calls = append(calls, call)
				i = j
				closed = true
				break
			}
			body = append(body, strings.TrimRight(lines[j], "\r"))
		}
		if !closed {
			break // unterminated block: ignore it and everything after
		}
	}
	if len(calls) == 0 {
		if call := parseGemmaFallbackPersonalAppsCall(reply); call != nil {
			calls = append(calls, *call)
		}
	}
	return calls
}

// liftFenceLineJSON moves a JSON object written on the fence line into the
// empty block body. Models generalize the documented `web_fetch {"url":…}`
// form to every JSON-bodied tool; reproduced live with Gemma 4 E4B, which
// wrote ```tool move_file {"source":"…","destination":"…"} with an empty
// body and got "move_file needs one JSON object … in the block body". A
// workspace path never parses as a JSON object, so the lift cannot capture
// a real path, and an explicit body always wins.
func liftFenceLineJSON(call *Call) {
	arg := strings.TrimSpace(call.Path)
	if !strings.HasPrefix(arg, "{") || strings.TrimSpace(call.Body) != "" {
		return
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(arg), &object) != nil {
		return
	}
	call.Path, call.Body = "", arg
}

func joinBody(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// Runner executes calls against a workspace directory.
type Runner struct {
	root             string
	maxKB            int
	defaultReadLines int
	// execution serializes every call that is not ConcurrentSafe, and lets
	// concurrent-safe reads overlap only each other. Cancellation/resend
	// can briefly leave an old command goroutine alive while a new batch
	// starts; allowing it to overlap another call would make their effects
	// race.
	execution *executionGate

	// CommandTimeout bounds run_command execution (default 30s).
	CommandTimeout time.Duration
	// Isolation is the user's run_command boundary. The zero value runs
	// commands with the application guardrails only.
	Isolation isolation.Policy

	// Web enables web_search/web_fetch when non-nil; WebMaxResults caps
	// search hits per call.
	Web           WebClient
	WebMaxResults int
	WebSnapshots  WebSnapshotStore

	// Guardrails governs write blocks (.git, key material, shell startup
	// files), command classification, and secret-read approval. Defaults to
	// DefaultGuardrails (everything on).
	Guardrails GuardrailPolicy

	// Skills enables the skill_load tool when non-nil (mirrors Web). The
	// implementation validates the ID and marks the skill active for the
	// current run; it must not execute anything.
	Skills SkillLoader
	// LocalContext collects bounded machine/workspace facts without network
	// access. Tests replace it with a fixture collector.
	LocalContext LocalContextCollector

	// PersonalApps enables the personal_apps tool (optional Apple
	// Mail/Calendar integration) when non-nil, mirroring Web. The Runner
	// itself decides nothing about scope, connection, or approval — every
	// one of those decisions lives in the Service and is re-checked there
	// on every call, so this field only wires the entry point.
	PersonalApps PersonalAppsService

	// Resources enables read_file's resource_id selector when non-nil,
	// mirroring Web/Skills/PersonalApps above. It never enables a producer
	// to retain bytes on its own — that decision is the TUI layer's
	// (entities.output_storage); Resources only lets read_file recover a
	// body some other path already published.
	Resources ResourceReader

	// SequentialThinking enables the sequential_thinking tool
	// (tools.sequential_thinking.enabled). Its log lives in thinking and is
	// reset by ResetThinking; it is never persisted.
	SequentialThinking bool
	thinking           thinkingLog

	searchMu             sync.Mutex
	searchCursors        map[string]searchCursor
	searchCaptureEnabled bool
}

// WebSnapshotStore is the controller-owned metadata index for retained web
// bodies. Implementations store bytes in the entity registry and keep only
// references here; tools never persist or share snapshots across sessions.
type WebSnapshotStore interface {
	GetWebSnapshot(ctx context.Context, requestedURL, mode, refreshEpoch string, maxAge time.Duration) (web.Page, bool, error)
	PutWebSnapshot(ctx context.Context, requestedURL string, page web.Page) (string, error)
}

// WebSnapshotIndexer lets the controller associate a published entity body
// with the metadata-only URL index after normal result publication.
type WebSnapshotIndexer interface {
	IndexWebSnapshot(requestedURL string, id entity.ID, metadata entity.ResourceMetadata)
}

// readFileBeforeContentHook is a package-local test seam. Production leaves it
// nil; tests use it to deterministically model a source mutation after the
// descriptor was opened but before content was consumed.
var readFileBeforeContentHook func(*os.File)

// PersonalAppsService is what the runner needs from
// internal/personalapps.Service: parse and execute one raw request against
// its own configured scope, limits, and adapters. The interface exists so
// tests can stub it without constructing a real Service, and so this
// package never imports personalapps.Options or its adapter interfaces.
type PersonalAppsService interface {
	ExecuteRaw(ctx context.Context, raw []byte) personalapps.Result
}

// SkillLoader activates one skill for the current agent run. Implemented by
// the TUI's skill manager adapter; the tools package stays unaware of skill
// storage and prompt composition.
type SkillLoader interface {
	// LoadSkillForRun validates and activates the skill, returning the
	// confirmation text sent back to the model as the tool result.
	LoadSkillForRun(id string) (string, error)
}

// NewRunner confines execution to root; maxKB caps file reads and writes.
func NewRunner(root string, maxKB int) *Runner {
	if maxKB <= 0 {
		maxKB = 512
	}
	return &Runner{
		root:                 root,
		maxKB:                maxKB,
		execution:            newExecutionGate(),
		CommandTimeout:       30 * time.Second,
		Guardrails:           DefaultGuardrails(),
		LocalContext:         NewLocalContextCollector(root),
		searchCursors:        make(map[string]searchCursor),
		searchCaptureEnabled: true,
	}
}

// SetSearchCaptureEnabled controls whether search may advertise retained
// result-set cursors. The TUI disables it together with output storage; direct
// Runner users retain the historical in-memory default.
func (r *Runner) SetSearchCaptureEnabled(enabled bool) { r.searchCaptureEnabled = enabled }

// ResetSearchCursors invalidates all immutable search pages at a session
// boundary. Existing bodies may remain available through their own resource
// IDs, but an old cursor must never silently restart a source scan.
func (r *Runner) ResetSearchCursors() {
	if r == nil {
		return
	}
	r.searchMu.Lock()
	r.searchCursors = make(map[string]searchCursor)
	r.searchMu.Unlock()
}

// SetDefaultReadLines configures the application-level default window. Zero
// preserves the legacy whole-file behavior for direct Runner users/tests.
func (r *Runner) SetDefaultReadLines(lines int) {
	if lines < 0 {
		lines = 0
	}
	if lines > MaxReadLimit {
		lines = MaxReadLimit
	}
	r.defaultReadLines = lines
}

// Root returns the workspace directory.
func (r *Runner) Root() string { return r.root }

// MaxResultBytes returns the output cap this runner applies to file reads and
// command output, so other tool sources (MCP) can bound their results the
// same way.
func (r *Runner) MaxResultBytes() int { return r.maxKB * 1024 }

// resolve turns a workspace-relative path into an absolute one, rejecting
// anything that would land outside the root (absolute paths, "..", and
// existing symlinks that point out of the workspace).
func (r *Runner) resolve(rel string) (string, error) {
	rel = filepath.Clean(strings.TrimSpace(rel))
	if rel == "" || rel == "." {
		return r.root, nil
	}
	if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q is outside the workspace", rel)
	}
	abs := filepath.Join(r.root, rel)
	// A symlink inside the workspace must not smuggle access outside it.
	if r.Guardrails.BlockSymlinkEscape {
		if err := r.checkSymlinkEscape(abs); err != nil {
			return "", fmt.Errorf("path %q resolves outside the workspace", rel)
		}
	}
	return abs, nil
}

// checkSymlinkEscape walks up from abs to the deepest ancestor that exists,
// resolves any symlinks in that ancestor, and rejects the path if the
// resolved ancestor falls outside the workspace root. Checking only abs
// itself (via a single EvalSymlinks call) misses the common write_file case:
// EvalSymlinks requires the final component to exist, so a not-yet-created
// file inside a symlinked directory would skip the check entirely.
func (r *Runner) checkSymlinkEscape(abs string) error {
	rootResolved, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return nil // can't resolve the root itself; nothing to compare against
	}
	dir := abs
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			if resolved != rootResolved && !strings.HasPrefix(resolved, rootResolved+string(filepath.Separator)) {
				return fmt.Errorf("resolves outside the workspace")
			}
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil // reached filesystem root without finding an existing ancestor
		}
		dir = parent
	}
}

// Execute runs one call and never panics; errors land in Result.Err.
func (r *Runner) Execute(c Call) Result {
	return r.ExecuteContext(context.Background(), c)
}

// ExecuteContext runs one call. Concurrent-safe calls (see ConcurrentSafe)
// may overlap each other; every other call runs alone. Cancellation is
// honored while a call waits for the runner and is propagated to commands
// and web requests.
func (r *Runner) ExecuteContext(ctx context.Context, c Call) Result {
	res := Result{Call: c}
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := r.execution.acquire(ctx, ConcurrentSafe(c))
	if err != nil {
		res.Err = fmt.Errorf("tool call cancelled: %w", err)
		return res
	}
	defer release()
	if err := ctx.Err(); err != nil {
		res.Err = fmt.Errorf("tool call cancelled: %w", err)
		return res
	}
	if c.InputErr != "" {
		res.Err = withCode(fmt.Errorf("invalid arguments for %s: %s", c.Tool, c.InputErr), "invalid_arguments", RetryCorrectInput)
		res.Meta = finalizeMeta(ResultMeta{Effect: EffectNone}, res.Err)
		return res
	}
	var meta ResultMeta
	switch c.Tool {
	case ToolListDir:
		res.Output, meta, res.Captures, res.Err = r.listDirPage(ctx, c.Path, c.SearchLimit, c.SearchCursor)
	case ToolReadFile:
		switch {
		case c.Path != "" && c.ResourceID != "":
			res.Err = withCode(fmt.Errorf("read_file accepts exactly one of path or resource_id, not both"), "invalid_arguments", RetryCorrectInput)
			meta.Effect = EffectNone
		case c.ResourceID != "":
			res.Output, meta, res.Err = r.readResourceMeta(ctx, c.ResourceID, c.Offset, c.Limit, c.ByteOffset)
			if res.Err == nil {
				res.ResourceID = c.ResourceID
			}
		default:
			if err := ValidateReadSelectors(c.Path, c.ResourceID); err != nil {
				res.Err = withCode(err, "invalid_arguments", RetryCorrectInput)
				meta.Effect = EffectNone
				break
			}
			if err := ValidateReadArguments(c.Offset, c.Limit, c.ByteOffset); err != nil {
				res.Err = withCode(err, "invalid_arguments", RetryCorrectInput)
				meta.Effect = EffectNone
				break
			}
			res.Output, meta, res.Err = r.readFileMetaContextByte(ctx, c.Path, c.Offset, c.Limit, c.ByteOffset)
			if res.Err == nil && !IsSecretPath(c.Path) {
				res.Entities = []entity.Candidate{fileEntityCandidate(c, res.Output, res.Meta)}
				if meta.FileVersion != nil && meta.Snapshot != nil && meta.Encoding.UTF8Valid && !meta.Encoding.NUL {
					res.Captures = []Capture{{
						Kind: entity.KindFile, Label: c.Path, Trust: entity.TrustWorkspaceUntrusted,
						ContentType: "text/plain", Body: append([]byte(nil), meta.Snapshot...), BodyDigest: meta.SourceDigest,
						Resource: entity.ResourceMetadata{ContentType: "text/plain", BodyDigest: meta.SourceDigest, SourceDigest: meta.SourceDigest, FileVersion: meta.FileVersion},
					}}
				}
			}
		}
	case ToolEditFile:
		expected, resolveErr := r.resolveExpectedVersion(ctx, c.Path, c.ExpectedResourceID, c.ExpectedVersion)
		if resolveErr != nil {
			res.Err = resolveErr
			meta.Effect = EffectNone
			break
		}
		res.Output, res.Diff, meta, res.Err = r.editFileEdits(c.Path, EditPairs(c), expected, c.DryRun)
	case ToolReadMultipleFiles:
		res.Output, meta, res.Err = r.readMultipleFiles(ctx, c)
	case ToolGetFileInfo:
		res.Output, meta, res.Err = r.getFileInfo(c)
	case ToolDirectoryTree:
		res.Output, meta, res.Err = r.directoryTree(ctx, c)
	case ToolSequentialThinking:
		res.Output, meta, res.Err = r.sequentialThinking(c)
	case ToolCreateDirectory:
		res.Output, meta, res.Err = r.createDirectory(c)
	case ToolMoveFile:
		res.Output, meta, res.Err = r.moveFile(c)
	case ToolGlob:
		res.Output, meta, res.Captures, res.Err = r.globFilesPage(ctx, c)
	case ToolGrep:
		res.Output, meta, res.Captures, res.Err = r.grepFilesPage(ctx, c)
	case ToolWriteFile:
		expected, resolveErr := r.resolveExpectedVersion(ctx, c.Path, c.ExpectedResourceID, c.ExpectedVersion)
		if resolveErr != nil {
			res.Err = resolveErr
			meta.Effect = EffectNone
			break
		}
		res.Output, res.Diff, meta, res.Err = r.writeFileMetaExpected(c.Path, c.Body, expected)
	case ToolRunCommand:
		res.Output, meta, res.Captures, res.Err = r.runCommandContext(ctx, c.Body)
	case ToolWebSearch:
		res.Output, res.Entities, res.Captures, meta, res.Err = r.webSearch(ctx, c)
	case ToolWebFetch:
		res.Output, res.Entities, res.Captures, meta, res.Err = r.webFetch(ctx, c)
	case ToolWebResearch:
		res.Output, res.Entities, res.Captures, meta, res.Err = r.webResearch(ctx, c)
	case ToolSkillLoad:
		res.Output, meta, res.Err = r.skillLoad(c)
	case ToolAskUser:
		res.Err = errors.New("ask_user is a controller pause and cannot be executed by the tool runner")
		meta.Effect = EffectNone
	case ToolLocalContext:
		res.Output, meta, res.Err = r.localContext(ctx, c)
	case ToolSearch:
		res.Err = errors.New("tool_search is handled by the controller and cannot be executed by the tool runner")
		meta.Effect = EffectNone
	case ToolGetEntityDetails:
		res.Err = errors.New("get_entity_details is handled by the controller and cannot be executed by the tool runner")
		meta.Effect = EffectNone
	case ToolPersonalApps:
		res.Output, meta, res.Err = r.personalApps(ctx, c)
	default:
		res.Err = withCode(fmt.Errorf("%w %q (built-in: %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)",
			ErrUnknownTool, c.Tool, ToolListDir, ToolReadFile, ToolGlob, ToolGrep, ToolWriteFile, ToolEditFile, ToolRunCommand, ToolWebSearch, ToolWebFetch, ToolWebResearch), "not_found", RetryCorrectInput)
		meta.Effect = EffectNone
	}
	res.Meta = finalizeMeta(meta, res.Err)
	return res
}

func fileEntityCandidate(c Call, output string, meta ResultMeta) entity.Candidate {
	resource := entity.ResourceMetadata{BodyDigest: meta.ContentDigest, SourceDigest: meta.SourceDigest}
	if meta.FileVersion != nil {
		version := *meta.FileVersion
		resource.FileVersion = &version
	}
	return entity.Candidate{
		Kind: entity.KindFile,
		Provenance: entity.Provenance{
			Source:    "workspace",
			Operation: ToolReadFile,
			Reference: c.Path,
			CallID:    c.ID,
		},
		Label:    c.Path,
		Metadata: entity.Metadata{Path: c.Path, SizeBytes: len(output)},
		Trust:    entity.TrustWorkspaceUntrusted,
		Scope:    entity.ScopeSession,
		Payload:  output,
		Resource: resource,
	}
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func countFileLines(data []byte) int64 {
	if len(data) == 0 {
		return 0
	}
	lines := int64(bytes.Count(data, []byte{'\n'}))
	if data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

func encodingInfo(data []byte, complete bool) EncodingInfo {
	valid := utf8.Valid(data)
	name := "utf-8"
	if !valid {
		name = "invalid-utf8"
	}
	nul := bytes.IndexByte(data, 0) >= 0
	if nul {
		name = "binary"
	}
	return EncodingInfo{
		Name: name, UTF8Valid: valid, CRLF: bytes.Contains(data, []byte("\r\n")),
		NUL: nul, Lossy: !valid, Complete: complete,
	}
}

// ErrUnknownTool marks a call whose tool name matched nothing. Callers that
// know about additional tools (the TUI's MCP integration) detect it with
// errors.Is and append their own tool names, so the model is never told the
// built-ins are the complete set when they aren't — a model that mangles an
// MCP name (e.g. "mcp_srv_tool" for "mcp__srv__tool") must see the correct
// names to self-correct instead of concluding the tools don't exist.
var ErrUnknownTool = errors.New("unknown tool")

func (r *Runner) readFile(rel string, offset, limit int) (string, error) {
	output, _, err := r.readFileMeta(rel, offset, limit)
	return output, err
}

func (r *Runner) readFileMeta(rel string, offset, limit int) (output string, meta ResultMeta, err error) {
	return r.readFileMetaContext(context.Background(), rel, offset, limit)
}

func (r *Runner) readFileMetaContext(ctx context.Context, rel string, offset, limit int) (output string, meta ResultMeta, err error) {
	return r.readFileMetaContextByte(ctx, rel, offset, limit, nil)
}

func (r *Runner) readFileMetaContextByte(ctx context.Context, rel string, offset, limit int, byteOffset *int64) (output string, meta ResultMeta, err error) {
	meta.Effect = EffectNone
	if ctx == nil {
		ctx = context.Background()
	}
	if rel == "" {
		return "", meta, withCode(fmt.Errorf("read_file needs a path"), "invalid_arguments", RetryCorrectInput)
	}
	if verr := ValidateReadArguments(offset, limit, byteOffset); verr != nil {
		return "", meta, withCode(verr, "invalid_arguments", RetryCorrectInput)
	}
	if _, rerr := r.resolve(rel); rerr != nil {
		return "", meta, withCode(rerr, "safety_block", RetryCorrectInput)
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return "", meta, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	name := filepath.Clean(rel)
	info, err := root.Stat(name)
	if errors.Is(err, os.ErrNotExist) {
		return "", meta, withCode(fmt.Errorf("%q does not exist.%s", filepath.ToSlash(name), missingPathHint(root, name)), "not_found", RetryCorrectInput)
	}
	if err != nil {
		return "", meta, withCode(fmt.Errorf("read file: %w", err), "not_found", RetryCorrectInput)
	}
	if info.IsDir() {
		return "", meta, withCode(fmt.Errorf("%q is a directory (use list_dir)", rel), "invalid_arguments", RetryCorrectInput)
	}
	if !info.Mode().IsRegular() {
		return "", meta, withCode(fmt.Errorf("%q is not a regular file", rel), "unsupported_content", RetryCorrectInput)
	}
	byteLimit := int64(r.maxKB) * 1024
	file, err := root.Open(name)
	if err != nil {
		return "", meta, fmt.Errorf("read file: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	openedInfo, err := file.Stat()
	if err != nil {
		return "", meta, fmt.Errorf("read file metadata: %w", err)
	}
	if !openedInfo.Mode().IsRegular() {
		return "", meta, withCode(fmt.Errorf("%q is not a regular file", rel), "unsupported_content", RetryCorrectInput)
	}
	if readFileBeforeContentHook != nil {
		readFileBeforeContentHook(file)
	}
	if byteOffset != nil {
		output, meta, readErr := r.readByteRangeContext(ctx, file, filepath.ToSlash(name), openedInfo.Size(), *byteOffset, int(byteLimit))
		if changed, statErr := fileChangedSince(file, openedInfo); statErr != nil {
			return output, meta, fmt.Errorf("read file metadata: %w", statErr)
		} else if changed {
			return output, sourceChangedMeta(meta), withCode(fmt.Errorf("%q changed while it was being read; retry the read for a stable observation", filepath.ToSlash(name)), "source_changed", RetryReread)
		}
		return output, meta, readErr
	}
	start, count, ranged := CanonicalReadRange(offset, limit)
	if !ranged && r.defaultReadLines > 0 {
		start, count, ranged = 1, r.defaultReadLines, true
	}
	if ranged {
		// Ranged reads stream past the legacy whole-file prefix. This keeps the
		// output bounded while allowing a late line window to be addressed without
		// first materializing the intervening bytes.
		output, rangeMeta, readErr := r.readLineRangeContext(ctx, file, filepath.ToSlash(name), openedInfo.Size(), start, count, int(byteLimit))
		if changed, statErr := fileChangedSince(file, openedInfo); statErr != nil {
			return output, rangeMeta, fmt.Errorf("read file metadata: %w", statErr)
		} else if changed {
			return output, sourceChangedMeta(rangeMeta), withCode(fmt.Errorf("%q changed while it was being read; retry the read for a stable observation", filepath.ToSlash(name)), "source_changed", RetryReread)
		}
		if readErr == nil && rangeMeta.FileVersion != nil && openedInfo.Size() <= byteLimit {
			snapshot := make([]byte, int(openedInfo.Size()))
			if _, serr := file.ReadAt(snapshot, 0); serr != nil && serr != io.EOF {
				return output, rangeMeta, fmt.Errorf("read file snapshot: %w", serr)
			}
			rangeMeta.Snapshot = snapshot
			rangeMeta.Encoding = encodingInfo(snapshot, true)
		}
		return output, rangeMeta, readErr
	}
	// A bounded read is enough for both modes: the whole-file read is capped
	// at byteLimit as before, and a line range is sliced out of that same
	// bounded prefix (io.LimitReader also contains a pathological single
	// multi-gigabyte line).
	data, err := io.ReadAll(io.LimitReader(file, byteLimit+1))
	if err != nil {
		return "", meta, fmt.Errorf("read file: %w", err)
	}
	if changed, statErr := fileChangedSince(file, openedInfo); statErr != nil {
		return "", meta, fmt.Errorf("read file metadata: %w", statErr)
	} else if changed {
		return "", sourceChangedMeta(meta), withCode(fmt.Errorf("%q changed while it was being read; retry the read for a stable observation", filepath.ToSlash(name)), "source_changed", RetryReread)
	}
	bytesTruncated := int64(len(data)) > byteLimit
	if bytesTruncated {
		data = data[:byteLimit]
	}

	text, consumed := boundedUTF8(data, int(byteLimit))
	cov := Coverage{
		SourceComplete:  !bytesTruncated,
		CaptureComplete: !bytesTruncated,
		PreviewComplete: consumed >= len(data),
		ObservedBytes:   int64(len(data)),
		RetainedBytes:   int64(consumed),
	}
	if !bytesTruncated {
		cov.TotalBytes = int64Ptr(openedInfo.Size())
		cov.TotalLines = int64Ptr(countFileLines(data))
	}
	meta.Encoding = encodingInfo(data, !bytesTruncated)
	outcome := OutcomeOK
	if bytesTruncated {
		cov.Reasons = []string{"bytes"}
		outcome = OutcomePartial
	}
	meta.Outcome, meta.Coverage = outcome, cov
	if bytesTruncated || consumed < len(data) {
		total := openedInfo.Size()
		if bytesTruncated && total < int64(len(data))+1 {
			total = int64(len(data)) + 1
		}
		output := text + fmt.Sprintf("\n… truncated (%d of %d bytes shown)", consumed, total)
		meta.ContentDigest = digestBytes([]byte(output))
		return output, meta, nil
	}
	meta.ContentDigest = digestBytes([]byte(text))
	if int64(len(data)) == openedInfo.Size() {
		meta.SourceDigest = digestBytes(data)
		meta.FileVersion = &entity.FileVersion{Path: filepath.ToSlash(name), Digest: meta.SourceDigest, SizeBytes: openedInfo.Size(), Complete: true}
		meta.Snapshot = append([]byte(nil), data...)
	}
	return text, meta, nil
}

func fileChangedSince(file *os.File, before os.FileInfo) (bool, error) {
	after, err := file.Stat()
	if err != nil {
		return false, err
	}
	return after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()), nil
}

func sourceChangedMeta(meta ResultMeta) ResultMeta {
	meta.Outcome = OutcomePartial
	meta.SourceDigest = ""
	meta.FileVersion = nil
	meta.Coverage.SourceComplete = false
	meta.Coverage.Reasons = append(meta.Coverage.Reasons, "source_changed")
	return meta
}

func (r *Runner) readLineRangeContext(ctx context.Context, file *os.File, displayPath string, size int64, start, count, byteLimit int) (string, ResultMeta, error) {
	var meta ResultMeta
	reader := bufio.NewReaderSize(io.LimitReader(file, MaxReadScanBytes+1), 32*1024)
	rawHash := sha256.New()
	var selected bytes.Buffer
	var scanned int64
	lineNo := 1
	lineStartByte := int64(0)
	windowStartByte := int64(-1)
	windowEndByte := int64(-1)
	selectedBytes := int64(0)
	scanLimited := false
	complete := false

	process := func(part []byte, partStart int64, hasNewline bool) {
		partLen := len(part)
		_, _ = rawHash.Write(part)
		if lineNo >= start && lineNo < start+count {
			if windowStartByte < 0 {
				windowStartByte = lineStartByte
			}
			selectedBytes += int64(len(part))
			windowEndByte = partStart + int64(len(part))
			if selected.Len() < byteLimit {
				remaining := byteLimit - selected.Len()
				if len(part) > remaining {
					part = part[:remaining]
				}
				_, _ = selected.Write(part)
			}
		}
		if hasNewline {
			lineNo++
			lineStartByte = partStart + int64(partLen)
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			meta.Outcome = OutcomeCancelled
			meta.Error = &ErrorInfo{Code: "cancelled", Retry: RetryNone, Message: boundErrorMessage(fmt.Errorf("read_file cancelled: %w", err))}
			return "", meta, fmt.Errorf("read file cancelled: %w", err)
		}
		part, err := reader.ReadSlice('\n')
		partStart := scanned
		scanned += int64(len(part))
		if scanned > MaxReadScanBytes {
			scanLimited = true
			break
		}
		switch err {
		case nil:
			process(part, partStart, true)
		case bufio.ErrBufferFull:
			process(part, partStart, false)
		case io.EOF:
			if len(part) > 0 {
				process(part, partStart, false)
				lineNo++
			}
			complete = true
		default:
			return "", meta, fmt.Errorf("read file: %w", err)
		}
		if err != bufio.ErrBufferFull {
			if err == nil || err == io.EOF {
				if err == io.EOF {
					break
				}
				// A complete line is enough to continue; the next iteration
				// determines whether the requested window or source ends.
			}
		}
	}

	if !complete && !scanLimited {
		complete = true
	}
	if start >= lineNo && complete {
		return "", meta, withCode(fmt.Errorf("read_file offset %d is past the end of %q (%d lines)", start, displayPath, max(0, lineNo-1)), "range_after_eof", RetryCorrectInput)
	}
	if start >= lineNo && scanLimited {
		return "", meta, withCode(fmt.Errorf("read_file offset %d is beyond the %d MB scan limit for %q", start, MaxReadScanBytes/(1<<20), displayPath), "capture_limit", RetryCorrectInput)
	}
	last := start + count - 1
	if last >= lineNo && complete {
		last = max(start, lineNo-1)
	}
	text, consumed := boundedUTF8(selected.Bytes(), byteLimit)
	lineCapped := selectedBytes > int64(byteLimit) || consumed < selected.Len()
	var header strings.Builder
	fmt.Fprintf(&header, "[read_file: %s lines %d-%d", displayPath, start, last)
	switch {
	case scanLimited:
		fmt.Fprintf(&header, ", scan limited at %d MB]", MaxReadScanBytes/(1<<20))
	case last < lineNo-1:
		fmt.Fprintf(&header, " of %d, next_offset=%d]", lineNo-1, last+1)
	case complete:
		fmt.Fprintf(&header, " of %d, end of file]", lineNo-1)
	default:
		header.WriteString("]")
	}
	if lineCapped {
		fmt.Fprintf(&header, "\n… selected line range truncated at the %d KB read limit", byteLimit/1024)
	}
	cov := Coverage{
		SourceComplete:  complete,
		CaptureComplete: complete,
		PreviewComplete: !lineCapped,
		ObservedBytes:   scanned,
		RetainedBytes:   int64(consumed),
	}
	if complete {
		cov.TotalBytes = int64Ptr(size)
		cov.TotalLines = int64Ptr(int64(lineNo - 1))
	}
	if scanLimited {
		cov.Reasons = append(cov.Reasons, "scan")
	}
	if lineCapped {
		cov.Reasons = append(cov.Reasons, "line")
	}
	outcome := OutcomeOK
	if scanLimited || lineCapped {
		outcome = OutcomePartial
	}
	meta.Outcome, meta.Coverage = outcome, cov
	meta.Window = &Window{
		StartLine:   int64(start),
		EndLine:     int64(last),
		StartByte:   max(0, windowStartByte),
		EndByte:     max(0, windowEndByte),
		PartialLine: lineCapped,
	}
	meta.Encoding = encodingInfo(selected.Bytes(), false)
	if lineCapped && consumed > 0 {
		meta.Window.NextByteOffset = int64Ptr(max(0, windowStartByte) + int64(consumed))
		fmt.Fprintf(&header, "; next_byte_offset=%d", *meta.Window.NextByteOffset)
	}
	// last < lineNo-1 is the same condition the header uses to print
	// "next_offset=..." (see the switch above). A fully scanned source
	// (complete == true) with a narrower requested window still has more
	// lines after last; the typed field must not go stale just because the
	// whole file was read for identity/hashing purposes.
	if !scanLimited && last < lineNo-1 {
		meta.Window.NextOffset = int64Ptr(int64(last + 1))
	}
	if text == "" {
		meta.ContentDigest = digestBytes(nil)
		if complete && scanned == size {
			meta.SourceDigest = hex.EncodeToString(rawHash.Sum(nil))
			meta.FileVersion = &entity.FileVersion{Path: displayPath, Digest: meta.SourceDigest, SizeBytes: size, Complete: true}
		}
		return header.String(), meta, nil
	}
	meta.ContentDigest = digestBytes([]byte(text))
	if complete && scanned == size {
		meta.SourceDigest = hex.EncodeToString(rawHash.Sum(nil))
		meta.FileVersion = &entity.FileVersion{Path: displayPath, Digest: meta.SourceDigest, SizeBytes: size, Complete: true}
	}
	return header.String() + "\n\n" + text, meta, nil
}

func (r *Runner) readByteRangeContext(ctx context.Context, file *os.File, displayPath string, size, start int64, byteLimit int) (string, ResultMeta, error) {
	var meta ResultMeta
	if start > size {
		return "", meta, withCode(fmt.Errorf("read_file byte_offset %d is past the end of %q (%d bytes)", start, displayPath, size), "range_after_eof", RetryCorrectInput)
	}
	reader := io.NewSectionReader(file, start, size-start)
	data, err := io.ReadAll(io.LimitReader(reader, int64(byteLimit)+1))
	if err != nil {
		return "", meta, fmt.Errorf("read file: %w", err)
	}
	truncated := int64(len(data)) > int64(byteLimit)
	if truncated {
		data = data[:byteLimit]
	}
	text, consumed := boundedUTF8(data, byteLimit)
	end := start + int64(consumed)
	if consumed == 0 && len(data) > 0 {
		end = start + int64(len(data))
	}
	encoding := encodingInfo(data, false)
	meta.Encoding = encoding
	meta.ContentDigest = digestBytes([]byte(text))
	meta.Coverage = Coverage{
		SourceComplete: false, CaptureComplete: !truncated && end == size,
		PreviewComplete: !truncated && consumed == len(data), ObservedBytes: int64(len(data)), RetainedBytes: int64(consumed),
		TotalBytes: int64Ptr(size), Reasons: []string{"byte_window"},
	}
	meta.Outcome = OutcomePartial
	meta.Window = &Window{StartByte: start, EndByte: end, PartialLine: truncated || end < size}
	if meta.Window.PartialLine {
		meta.Window.NextByteOffset = int64Ptr(end)
	}
	var header strings.Builder
	fmt.Fprintf(&header, "[read_file: %s bytes %d-%d", displayPath, start, end)
	if meta.Window.NextByteOffset != nil {
		fmt.Fprintf(&header, ", next_byte_offset=%d", *meta.Window.NextByteOffset)
	} else {
		header.WriteString(", end of source")
	}
	header.WriteByte(']')
	if text == "" {
		return header.String(), meta, nil
	}
	return header.String() + "\n\n" + text, meta, nil
}

// boundedUTF8 converts arbitrary file bytes into valid UTF-8 without letting
// replacement runes or a split final rune expand the returned content beyond
// maxBytes. consumed reports source bytes represented in the result.
func boundedUTF8(data []byte, maxBytes int) (text string, consumed int) {
	if maxBytes <= 0 || len(data) == 0 {
		return "", 0
	}
	var b strings.Builder
	b.Grow(min(len(data), maxBytes))
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		encoded := string(r)
		if b.Len()+len(encoded) > maxBytes {
			break
		}
		b.WriteString(encoded)
		consumed += size
		data = data[size:]
	}
	return b.String(), consumed
}

func (r *Runner) writeFile(rel, content string) (output, diff string, err error) {
	output, diff, _, err = r.writeFileMeta(rel, content)
	return output, diff, err
}

func (r *Runner) writeFileMeta(rel, content string) (output, diff string, meta ResultMeta, err error) {
	return r.writeFileMetaExpected(rel, content, nil)
}

func (r *Runner) writeFileMetaExpected(rel, content string, expected *entity.FileVersion) (output, diff string, meta ResultMeta, err error) {
	if expected != nil {
		meta.Precondition = "version"
	}
	var current string
	if expected != nil {
		clean := filepath.Clean(strings.TrimSpace(rel))
		if msg := r.Guardrails.checkWritePath(clean); msg != "" {
			return "", "", meta, withCode(errors.New(msg), "safety_block", RetryCorrectInput)
		}
		if _, resolveErr := r.resolve(clean); resolveErr != nil {
			return "", "", meta, withCode(resolveErr, "safety_block", RetryCorrectInput)
		}
		current, err = r.currentFileContent(rel)
		if err != nil {
			return "", "", meta, withCode(fmt.Errorf("%q changed or is unavailable; re-read the file before overwriting", filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))), "stale_source", RetryReread)
		}
		if digestBytes([]byte(current)) != expected.Digest || int64(len(current)) != expected.SizeBytes {
			return "", "", meta, withCode(fmt.Errorf("%q changed since the observed file version; re-read it before overwriting", filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))), "stale_source", RetryReread)
		}
	}
	diff, checked, err := r.writeFileChecked(rel, content, func() *string {
		if expected == nil {
			return nil
		}
		return &current
	}())
	checked.Precondition = meta.Precondition
	if err != nil {
		return "", "", checked, err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))), diff, checked, nil
}

func (r *Runner) currentFileContent(rel string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(rel))
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(clean)
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(r.maxKB)*1024 {
		return "", fmt.Errorf("current file is unavailable")
	}
	b, err := readRootFileLimited(root, clean, int64(r.maxKB)*1024)
	return string(b), err
}

// editFile performs exactly one literal, exact-match replacement in an
// existing text file. It never creates a file, never uses regex or fuzzy
// matching, and fails without writing when old_text is absent or matches more
// than once — the model is expected to re-read and retry with unique context.
func (r *Runner) editFile(rel, oldText, newText string, expected *entity.FileVersion) (output, diff string, meta ResultMeta, err error) {
	return r.editFileEdits(rel, []EditPair{{OldText: oldText, NewText: newText}}, expected, false)
}

// editFileEdits applies one or more exact replacements in order, each
// against the text produced by the previous one, all or nothing: if any
// old_text is missing or ambiguous nothing is written. With dryRun it
// returns a unified diff of the would-be result and writes nothing.
func (r *Runner) editFileEdits(rel string, edits []EditPair, expected *entity.FileVersion, dryRun bool) (output, diff string, meta ResultMeta, err error) {
	meta.Effect = EffectNone
	meta.Precondition = "exact_text_only"
	if expected != nil {
		meta.Precondition = "version"
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", "", meta, withCode(fmt.Errorf("edit_file needs a path"), "invalid_arguments", RetryCorrectInput)
	}
	if len(edits) == 0 || len(edits) > MaxEditFileEdits {
		return "", "", meta, withCode(fmt.Errorf("edit_file needs 1 to %d edits", MaxEditFileEdits), "invalid_arguments", RetryCorrectInput)
	}
	for i, e := range edits {
		label := editLabel(i, len(edits))
		if e.OldText == "" {
			return "", "", meta, withCode(fmt.Errorf("%s needs old_text — the exact fragment to replace", label), "invalid_arguments", RetryCorrectInput)
		}
		if e.OldText == e.NewText {
			return "", "", meta, withCode(fmt.Errorf("%s old_text and new_text are identical; nothing to change", label), "no_change", RetryCorrectInput)
		}
	}
	rel = filepath.Clean(rel)
	displayPath := filepath.ToSlash(rel)
	if msg := r.Guardrails.checkWritePath(rel); msg != "" {
		return "", "", meta, withCode(errors.New(msg), "safety_block", RetryCorrectInput)
	}
	if _, rerr := r.resolve(rel); rerr != nil {
		return "", "", meta, withCode(rerr, "safety_block", RetryCorrectInput)
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return "", "", meta, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	info, statErr := root.Stat(rel)
	if errors.Is(statErr, os.ErrNotExist) {
		return "", "", meta, withCode(fmt.Errorf("%q does not exist; edit_file only changes existing files — use write_file to create one.%s", displayPath, missingPathHint(root, rel)), "not_found", RetryCorrectInput)
	}
	if statErr != nil {
		return "", "", meta, fmt.Errorf("edit file: %w", statErr)
	}
	if info.IsDir() {
		return "", "", meta, withCode(fmt.Errorf("%q is a directory", displayPath), "invalid_arguments", RetryCorrectInput)
	}
	if !info.Mode().IsRegular() {
		return "", "", meta, withCode(fmt.Errorf("%q is not a regular file", displayPath), "unsupported_content", RetryCorrectInput)
	}
	byteLimit := int64(r.maxKB) * 1024
	data, err := readRootFileLimited(root, rel, byteLimit)
	if err != nil {
		return "", "", meta, withCode(fmt.Errorf("%q is larger than the %d KB edit limit; use write_file to replace it wholesale", displayPath, r.maxKB), "unsupported_content", RetryCorrectInput)
	}
	if !utf8.Valid(data) {
		return "", "", meta, withCode(fmt.Errorf("%q is not valid UTF-8 text; edit_file only edits text files", displayPath), "encoding_loss", RetryCorrectInput)
	}
	current := string(data)
	if expected != nil {
		currentDigest := digestBytes(data)
		if expected.Path != displayPath || !expected.Complete || expected.Digest == "" || currentDigest != expected.Digest {
			return "", "", meta, withCode(fmt.Errorf("%q changed since the observed file version; re-read it before editing", displayPath), "stale_source", RetryReread)
		}
	}
	updated := current
	for i, e := range edits {
		prefix := ""
		if len(edits) > 1 {
			prefix = editLabel(i, len(edits)) + ": "
		}
		switch matches := strings.Count(updated, e.OldText); {
		case matches == 0:
			if line, ok := alreadyAppliedLine(updated, e.NewText); ok {
				// Seen live (Gemma 4 E4B): a successful edit was resent
				// verbatim three times, each answered with a bare "not
				// found", until the repeated-call guard ended the run. Say
				// what the file shows instead.
				return "", "", meta, withCode(fmt.Errorf("%sold_text is not in %q, but new_text already is (line %d): this edit appears to be applied already. Do not repeat it; continue with the next step", prefix, displayPath, line), "no_change", RetryNone)
			}
			return "", "", meta, withCode(fmt.Errorf("%sold_text was not found exactly in %q; re-read the file (or a line range of it) and retry with its current text", prefix, displayPath), "match_not_found", RetryReread)
		case matches > 1:
			return "", "", meta, withCode(fmt.Errorf("%sold_text matches %d places in %q; include more surrounding context so it identifies exactly one location", prefix, matches, displayPath), "ambiguous_match", RetryCorrectInput)
		}
		updated = strings.Replace(updated, e.OldText, e.NewText, 1)
		if int64(len(updated)) > byteLimit {
			return "", "", meta, withCode(fmt.Errorf("the edited %q would exceed the %d KB write limit", displayPath, r.maxKB), "unsupported_content", RetryCorrectInput)
		}
	}
	if updated == current {
		return "", "", meta, withCode(fmt.Errorf("the edits to %q cancel out; nothing would change", displayPath), "no_change", RetryCorrectInput)
	}
	if dryRun {
		preview := RenderUnifiedDiff(displayPath, current, updated)
		if len(preview) > int(byteLimit) {
			text, _ := boundedUTF8([]byte(preview), int(byteLimit))
			preview = text + "\n[diff truncated]"
		}
		meta.Outcome = OutcomeOK
		meta.Coverage = Coverage{SourceComplete: true, CaptureComplete: true, PreviewComplete: true, ObservedBytes: int64(len(preview)), RetainedBytes: int64(len(preview))}
		return "dry run — no changes written. The edit would produce:\n" + preview, "", meta, nil
	}
	diff, meta, err = r.writeFileChecked(rel, updated, &current)
	meta.Precondition = "exact_text_only"
	if expected != nil {
		meta.Precondition = "version"
	}
	if err != nil {
		return "", "", meta, err
	}
	if len(edits) > 1 {
		return fmt.Sprintf("edited %s: applied %d exact replacements", displayPath, len(edits)), diff, meta, nil
	}
	return fmt.Sprintf("edited %s: replaced 1 exact occurrence", displayPath), diff, meta, nil
}

func editLabel(i, n int) string {
	if n > 1 {
		return fmt.Sprintf("edits[%d]", i)
	}
	return "edit_file"
}

func readRootFileLimited(root *os.Root, name string, limit int64) (data []byte, err error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err = io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file changed while reading and exceeds %d bytes", limit)
	}
	return data, nil
}

// runCommand executes one shell command in the workspace directory. The
// shell is picked per OS (sh on Unix, cmd on Windows), output is size-capped,
// execution is time-limited, and the environment is sanitized so secrets in
// the parent process never reach the command (or, through its output, the
// model).
func (r *Runner) runCommand(body string) (string, error) {
	output, _, _, err := r.runCommandContext(context.Background(), body)
	return output, err
}

func (r *Runner) runCommandContext(parent context.Context, body string) (string, ResultMeta, []Capture, error) {
	// run_command runs an arbitrary shell command: even a "successful" run
	// (exit 0) may have changed the workspace, and this package has no way
	// to know either way, so Effect is always unknown — never inferred as
	// "none" or "changed" from the exit code or output alone.
	meta := ResultMeta{Effect: EffectUnknown}
	cmdline := strings.TrimSpace(body)
	if cmdline == "" {
		return "", meta, nil, withCode(fmt.Errorf("run_command needs a command in the block body"), "invalid_arguments", RetryCorrectInput)
	}
	if strings.ContainsAny(cmdline, "\n\r") {
		return "", meta, nil, withCode(fmt.Errorf("one command per block — multi-line scripts must be saved with write_file first"), "invalid_arguments", RetryCorrectInput)
	}
	if commandReferencesOutsideWorkspace(cmdline, r.root) {
		return "", meta, nil, withCode(fmt.Errorf("run_command blocked: command references a path outside the workspace"), "safety_block", RetryCorrectInput)
	}
	execLine, gitEnv := hardenGitInvocation(cmdline)

	timeout := r.CommandTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	var cmd *exec.Cmd
	switch {
	case r.Isolation.Strict():
		// No fallback: if the boundary cannot be built, nothing runs.
		isolated, err := isolation.Command(ctx, r.Isolation, r.root, execLine, gitEnv)
		if err != nil {
			meta.Effect = EffectNone
			return "", meta, nil, withCode(fmt.Errorf("run_command blocked: %w", err), "safety_block", RetryNone)
		}
		cmd = isolated
	case runtime.GOOS == "windows":
		cmd = exec.CommandContext(ctx, "cmd", "/C", execLine)
		cmd.Env = append(sanitizedEnv(os.Environ()), gitEnv...)
	default:
		cmd = exec.CommandContext(ctx, "sh", "-c", execLine)
		cmd.Env = append(sanitizedEnv(os.Environ()), gitEnv...)
	}
	cmd.Dir = r.root
	procutil.SetupProcAttr(cmd)
	// A descendant retaining stdout/stderr must not keep CombinedOutput
	// blocked indefinitely after the context kills the direct shell.
	cmd.WaitDelay = time.Second

	limit := r.maxKB * 1024
	// Bounded during capture, not just at formatting time: capture never
	// retains more than limit bytes regardless of how much the command
	// produces (Phase 2a, output_capture.go) — the post-hoc bytes.Buffer
	// this replaced grew to the command's full output before any cap
	// applied.
	capture := newBoundedCapture(limit)
	cmd.Stdout = capture
	cmd.Stderr = capture
	if err := cmd.Start(); err != nil {
		return "", meta, nil, fmt.Errorf("start command: %w", err)
	}
	if err := procutil.TrackProcess(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", meta, nil, fmt.Errorf("contain command process tree: %w", err)
	}
	err := cmd.Wait()
	// Commands are synchronous by contract (one command per block), so any
	// process still in the group — a backgrounded `cmd &`, a timed-out tree —
	// must not outlive the tool call.
	procutil.KillGroup(cmd)
	observed := capture.Observed()
	output := strings.TrimRight(string(capture.Bytes()), "\n")
	// Capture-time truncation already happened (boundedCapture never
	// retained more than limit bytes); a discarded tail is now just a
	// question of applying the same UTF-8-safe trim and marker as before —
	// the raw byte-cap cut can land mid-rune even though len(output) is
	// already <= limit, so TruncateBytes still runs unconditionally here.
	capped := capture.Retained() < observed
	if capped {
		output, _ = terminaltext.TruncateBytes(output, limit)
		output += "\n… output truncated"
	}
	meta.Coverage = Coverage{
		SourceComplete:  !capped,
		CaptureComplete: !capped,
		PreviewComplete: true,
		ObservedBytes:   observed,
		RetainedBytes:   int64(len(output)),
	}
	if capped {
		meta.Coverage.Reasons = []string{"bytes"}
	}
	// Full-stream digest (retained or discarded bytes alike), so two
	// truncated results with an identical retained prefix but different
	// actual output never collide — a later phase's repeat-detection/dedup
	// logic must be able to tell them apart.
	meta.ContentDigest = capture.Digest()
	// A Capture is only ever produced when the preview was actually capped —
	// an uncapped result has nothing beyond Output worth retaining a second
	// time. This runs regardless of the command's own outcome (timeout,
	// cancelled, failed, ok): the truncation marker above is applied to
	// output the same way in every branch below, so the retained body that
	// backs it is built once, here, rather than duplicated at each return.
	var captures []Capture
	if capped {
		captures = append(captures, Capture{
			Kind:        entity.KindToolOutput,
			Label:       "run_command output",
			Trust:       entity.TrustWorkspaceUntrusted,
			ContentType: "text/plain",
			Body:        capture.Bytes(),
			BodyDigest:  capture.Digest(), // no need to rehash; Phase 2a already did
		})
	}
	// run_command's own Outcome states are OK/Failed/Timeout/Cancelled — never
	// Partial: an output cap is a capture-completeness fact (Coverage), not a
	// downgrade of whether the command itself succeeded.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		meta.Outcome = OutcomeTimeout
		meta.Error = &ErrorInfo{Code: "timeout", Retry: RetryLater, Message: boundErrorMessage(fmt.Errorf("command timed out after %s", timeout))}
		return output, meta, captures, fmt.Errorf("command timed out after %s", timeout)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		meta.Outcome = OutcomeCancelled
		meta.Error = &ErrorInfo{Code: "cancelled", Retry: RetryNone, Message: boundErrorMessage(fmt.Errorf("command cancelled: %w", ctx.Err()))}
		return output, meta, captures, fmt.Errorf("command cancelled: %w", ctx.Err())
	}
	if err != nil {
		meta.Outcome = OutcomeFailed
		return output, meta, captures, fmt.Errorf("command failed: %w", err)
	}
	meta.Outcome = OutcomeOK
	if output == "" {
		output = "(no output)"
	}
	return output, meta, captures, nil
}

// skillLoad activates a skill for the current run via the configured
// SkillLoader. It is deliberately side-effect free beyond prompt state:
// unknown IDs and validation failures come back as recoverable tool errors
// the model can correct from.
func (r *Runner) skillLoad(c Call) (string, ResultMeta, error) {
	id := strings.TrimSpace(c.Path)
	if id == "" {
		id = strings.TrimSpace(c.Body)
	}
	if id == "" {
		return "", ResultMeta{Effect: EffectNone}, withCode(fmt.Errorf("skill_load needs a skill id"), "invalid_arguments", RetryCorrectInput)
	}
	if r.Skills == nil {
		return "", ResultMeta{Effect: EffectNone}, withCode(fmt.Errorf("skills are not available in this session"), "unsupported_content", RetryNone)
	}
	output, err := r.Skills.LoadSkillForRun(id)
	if err != nil {
		return "", ResultMeta{Effect: EffectNone}, withCode(err, "not_found", RetryCorrectInput)
	}
	// Activating a skill mutates run-local prompt-composition state (the
	// skill becomes active for the rest of the run) even though it writes no
	// workspace file, so Effect is "changed" rather than "none".
	meta := ResultMeta{
		Outcome:  OutcomeOK,
		Effect:   EffectChanged,
		Coverage: Coverage{SourceComplete: true, CaptureComplete: true, PreviewComplete: true, ObservedBytes: int64(len(output)), RetainedBytes: int64(len(output))},
	}
	return output, meta, nil
}

// secretEnvPattern matches environment variable names that likely hold
// credentials; those never reach commands the model runs.
var secretEnvPattern = regexp.MustCompile(`(?i)(key|token|secret|password|passwd|credential|passphrase|(^|_)pass(_|$)|(^|_)(url|dsn)(_|$)|conn(ection)?_?string)`)

// blockedCommandEnvNames contains variables that expose credentials or can
// inject extra executable behavior into an otherwise auto-approved command.
var blockedCommandEnvNames = map[string]bool{
	"SSH_AUTH_SOCK":       true,
	"KUBECONFIG":          true,
	"VAULT_ADDR":          true,
	"RIPGREP_CONFIG_PATH": true,
}

// gitReadOnlyConfigOverrides neutralizes repository-local Git configuration
// keys that name an executable helper and that a genuinely read-only
// status/log/diff/show/blame invocation never needs. A supplied working tree
// can set these in its accompanying .git/config (a normal clone never
// transports .git/config, but a full checkout handed to the agent can carry
// an attacker-modified one); an auto-approved "read-only" git command would
// otherwise launch the configured helper with the user's privileges.
// diff.external is deliberately not here: an empty override value still
// counts as "external diff configured" and git fails the whole command
// ("external diff died") instead of falling back to its built-in diff, so it
// is neutralized with the --no-ext-diff flag in hardenGitInvocation instead.
// See the 2026-09-13 security review, finding 1 (CWE-78), reopening SEC-003
// ("git subcommand bypass", docs/architecture/v1-security-review.md).
var gitReadOnlyConfigOverrides = [][2]string{
	{"core.fsmonitor", ""},
	{"interactive.diffFilter", ""},
	{"core.pager", "cat"},
}

// gitHardenedEnv returns GIT_CONFIG_COUNT/KEY_n/VALUE_n environment
// variables that override gitReadOnlyConfigOverrides. These environment
// overrides take the same "above every config file" precedence as -c
// command-line options, so they win over repo-local, global, and system Git
// configuration regardless of which one names the helper.
func gitHardenedEnv() []string {
	env := make([]string, 0, len(gitReadOnlyConfigOverrides)*2+1)
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(gitReadOnlyConfigOverrides)))
	for i, kv := range gitReadOnlyConfigOverrides {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]),
		)
	}
	return env
}

// gitNoExtDiffSubcommands are read-only git subcommands that can render a
// diff and therefore consult diff.external/GIT_EXTERNAL_DIFF unless told not
// to; gitNoTextconvSubcommands additionally/instead consult an
// attribute-assigned textconv filter (gitattributes(5)), whose name comes
// from tracked .gitattributes content and so cannot be neutralized by a
// fixed config-key override the way gitReadOnlyConfigOverrides handles
// core.fsmonitor. Only the documented "--no-ext-diff"/"--no-textconv" flags
// disable them for a given invocation.
var (
	gitNoExtDiffSubcommands  = map[string]bool{"diff": true, "show": true, "log": true}
	gitNoTextconvSubcommands = map[string]bool{"diff": true, "show": true, "log": true, "blame": true}
)

// hardenGitInvocation returns the command line to actually execute and any
// extra environment variables to run it with. It applies only to a "git"
// command whose subcommand/arguments are already provably read-only
// (gitSubcommandIsReadOnly — the same shape ClassifyCommand lets run
// automatically) and that carries no shell syntax making re-tokenizing it
// unsafe (the same metacharacter and quoting shapes ClassifyCommand always
// sends to approval); the same shape check also means the CLI-flag rewrite
// below can never touch an explicitly-approved mutating command such as
// "git push", which may legitimately depend on credential.helper. Everything
// else is returned unchanged with no extra environment: a command still
// requiring human approval is shown and run exactly as written, never
// silently rewritten.
func hardenGitInvocation(cmdline string) (execLine string, env []string) {
	if strings.ContainsAny(cmdline, "\n\r|;&<>`$\\%^!()*?[]{}\"'") {
		return cmdline, nil
	}
	fields := strings.Fields(cmdline)
	if len(fields) == 0 || fields[0] != "git" || !gitSubcommandIsReadOnly(fields) {
		return cmdline, nil
	}
	env = gitHardenedEnv()
	sub := fields[1]
	var extra []string
	hasFlag := func(name string) bool {
		for _, f := range fields[2:] {
			if f == name {
				return true
			}
		}
		return false
	}
	if gitNoExtDiffSubcommands[sub] && !hasFlag("--no-ext-diff") && !hasFlag("--ext-diff") {
		extra = append(extra, "--no-ext-diff")
	}
	if gitNoTextconvSubcommands[sub] && !hasFlag("--no-textconv") && !hasFlag("--textconv") {
		extra = append(extra, "--no-textconv")
	}
	if len(extra) == 0 {
		return cmdline, env
	}
	rewritten := make([]string, 0, len(fields)+len(extra))
	rewritten = append(rewritten, fields[0], sub)
	rewritten = append(rewritten, extra...)
	rewritten = append(rewritten, fields[2:]...)
	return strings.Join(rewritten, " "), env
}

func sanitizedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(name, "LLMTUI_") || blockedCommandEnvNames[strings.ToUpper(name)] || secretEnvPattern.MatchString(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// maxAutoWebSearchQueryBytes bounds a search query that may leave the machine
// without the user confirming it.
const maxAutoWebSearchQueryBytes = 200

// maxAutoWebSearchTokenBytes bounds one whitespace-delimited token inside an
// auto-approved query. Natural-language search terms are short; a single long
// opaque run is a credential or an encoded payload, not a search.
const maxAutoWebSearchTokenBytes = 64

// webSearchNeedsApproval reports whether a search query must be confirmed
// before it leaves the machine. web_search is the one tool that combines
// unapproved execution with model-authored outbound content: read_file, grep,
// and list_dir also run unapproved, so a model that has been steered by
// injected repository or web content can read workspace data and place it in
// a query. web_fetch is already approval-gated and SSRF-guarded, which left
// search as the weaker sibling.
//
// Ordinary searches (short natural-language questions) stay automatic — the
// gate targets the shapes a genuine query never has: bulk length, embedded
// newlines, or a single very long opaque token.
func webSearchNeedsApproval(query string) bool {
	query = strings.TrimSpace(query)
	if len(query) > maxAutoWebSearchQueryBytes {
		return true
	}
	if strings.ContainsAny(query, "\n\r") {
		return true
	}
	for _, field := range strings.Fields(query) {
		if len(field) > maxAutoWebSearchTokenBytes {
			return true
		}
	}
	return false
}

// NeedsApproval reports whether a call must be confirmed under this runner's
// guardrail policy. read_file and grep of a likely secret file (.env, *.pem,
// id_rsa, …) ask first when RequireApprovalForSecretReads is on.
func (r *Runner) NeedsApproval(c Call) bool {
	switch c.Tool {
	case ToolListDir, ToolGlob, ToolSkillLoad, ToolAskUser, ToolGetFileInfo, ToolDirectoryTree, ToolSequentialThinking:
		// get_file_info and directory_tree expose names and metadata only,
		// never content, exactly like list_dir.
		return false
	case ToolReadMultipleFiles:
		if !r.Guardrails.RequireApprovalForSecretReads {
			return false
		}
		for _, p := range ReadPaths(c) {
			if IsSecretPath(p) {
				return true
			}
		}
		return false
	case ToolLocalContext:
		return strings.EqualFold(strings.TrimSpace(c.ContextKind), LocalContextClipboard)
	case ToolSearch:
		return false
	case ToolGetEntityDetails:
		return false
	case ToolWebSearch:
		return webSearchNeedsApproval(c.Body)
	case ToolWebResearch:
		// It fetches pages the model picked, which web_fetch asks for;
		// one approval covers the whole bounded research request.
		return true
	case ToolReadFile, ToolGrep:
		return r.Guardrails.RequireApprovalForSecretReads && IsSecretPath(c.Path)
	case ToolEditFile:
		// A dry run writes nothing, but its diff shows file lines, so it
		// follows read_file's secret-read policy. A real edit always asks.
		if c.DryRun {
			return r.Guardrails.RequireApprovalForSecretReads && IsSecretPath(c.Path)
		}
		return true
	case ToolRunCommand:
		return r.Guardrails.ClassifyCommand(c.Body, r.root).Verdict != VerdictAuto
	case ToolPersonalApps:
		// Reads are gated by the human's earlier explicit /personal-apps
		// connect, exactly like a connected MCP server's tools; a mutation
		// (change_apply) always needs approval and is additionally forced
		// past the /tools auto shortcut and any standing capability grant
		// in internal/tui's callNeedsApproval, since this is a
		// personal-data feature auto mode was never meant to cover.
		return personalapps.PeekOperation([]byte(c.Body)).Effect() == personalapps.EffectMutate
	default:
		return true
	}
}

// autoAllowedCommands are read-only inspection commands that may run without
// per-call approval, provided the command line has no shell metacharacters.
var autoAllowedCommands = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true,
	"rg": true, "find": true, "wc": true, "pwd": true, "file": true,
	"stat": true, "du": true, "tree": true, "which": true, "date": true,
	"dir": true, // Windows
}

// readOnlyGitSubcommands never take a mutating form.
var readOnlyGitSubcommands = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "blame": true,
}

// gitSubcommandIsReadOnly reports whether a git invocation's subcommand and
// arguments are provably read-only. "branch"/"remote" are only read-only
// with no arguments or a bare listing flag; any other argument (a
// branch/remote name, "-d/-D/-m/-M", "add", "set-url", "remove", "rename")
// can mutate the repository or redirect where a later push sends code.
func gitSubcommandIsReadOnly(fields []string) bool {
	if len(fields) < 2 {
		return false
	}
	sub := fields[1]
	if readOnlyGitSubcommands[sub] {
		return true
	}
	if sub == "branch" || sub == "remote" {
		rest := fields[2:]
		if len(rest) == 0 {
			return true
		}
		return len(rest) == 1 && (rest[0] == "-v" || rest[0] == "--list" || rest[0] == "-a")
	}
	return false
}

// FormatResults renders execution results as the follow-up message body.
func FormatResults(results []Result) string {
	var b strings.Builder
	b.WriteString(ResultsPrefix + "\n")
	for _, res := range results {
		target := res.Call.Tool
		if res.Call.Path != "" {
			target += " " + res.Call.Path
		}
		fmt.Fprintf(&b, "\n### %s\n", target)
		b.WriteString(formatResultContent(res) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatResultContent renders the model-facing body shared by FormatResults
// (fenced) and NativeResults (native): the error line, if any, followed by
// output. It is the "one shared formatter" Phase 1a adds (see result.go);
// this phase renders exactly what the two callers already rendered
// separately — Meta is populated but not yet part of the rendered text, so
// this change is structural, not visible to a model. See
// TestFormatResultContentUnchanged for the byte-identical proof.
func formatResultContent(res Result) string {
	if res.Err != nil {
		content := "error: " + res.Err.Error()
		if res.Output != "" {
			content += "\n" + res.Output
		}
		return content
	}
	return res.Output
}

// CollapseBlocks replaces each fenced tool block in reply with a one-line
// description, for compact chat rendering (full bodies stay in the session
// and on the wire — this is display only).
func CollapseBlocks(reply string) string {
	lines := strings.Split(reply, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		open := fenceOpen.FindStringSubmatch(strings.TrimRight(lines[i], "\r"))
		if open == nil {
			out = append(out, lines[i])
			continue
		}
		closing := regexp.MustCompile("^`{" + fmt.Sprint(len(open[1])) + ",}[ \t]*$")
		var body []string
		closed := false
		for j := i + 1; j < len(lines); j++ {
			if closing.MatchString(strings.TrimRight(lines[j], "\r")) {
				c := Call{Tool: open[2], Path: strings.TrimSpace(open[3]), Body: joinBody(body)}
				out = append(out, "⚒ "+c.Describe())
				i = j
				closed = true
				break
			}
			body = append(body, strings.TrimRight(lines[j], "\r"))
		}
		if !closed { // unterminated block: show it as-is
			out = append(out, lines[i:]...)
			break
		}
	}
	return strings.Join(out, "\n")
}

// CollapseResults renders a compact one-line-per-call view of a results
// message produced by FormatResults.
func CollapseResults(content string) string {
	var (
		out  []string
		name string
		body []string
	)
	flush := func() {
		if name != "" {
			out = append(out, "  ⎿ "+name+" → "+SummarizeOutput(strings.Join(body, "\n")))
		}
	}
	for _, l := range strings.Split(content, "\n") {
		if rest, ok := strings.CutPrefix(l, "### "); ok {
			flush()
			name = strings.TrimSpace(rest)
			body = nil
			continue
		}
		if name != "" {
			body = append(body, l)
		}
	}
	flush()
	if len(out) == 0 {
		return SummarizeOutput(content)
	}
	return strings.Join(out, "\n")
}

// SummarizeOutput reduces one tool result to a single line: short outputs
// and errors show their text, long outputs just their line count.
func SummarizeOutput(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(no output)"
	}
	lines := strings.Split(s, "\n")
	first := strings.TrimSpace(lines[0])
	if strings.HasPrefix(first, "error:") {
		if len(lines) > 1 {
			return truncateLine(first, 120) + fmt.Sprintf(" (+%d lines)", len(lines)-1)
		}
		return truncateLine(first, 120)
	}
	// Web tool outputs carry a summary-ready status as their first line.
	if strings.HasPrefix(first, "fetched ") || webResultsLine.MatchString(first) {
		return truncateLine(first, 120)
	}
	if len(lines) == 1 {
		return truncateLine(first, 100)
	}
	return fmt.Sprintf("%d lines of output", len(lines))
}

// webResultsLine matches the first line of a web_search result block.
var webResultsLine = regexp.MustCompile(`^(\d+ results|no results) for "`)

func truncateLine(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// Describe renders one call for the approval prompt.
func (c Call) Describe() string {
	if c.MCPServer != "" {
		return fmt.Sprintf("%s: %s(%s)", c.MCPServer, c.MCPTool, truncateLine(c.MCPArgs, 80))
	}
	switch c.Tool {
	case ToolAskUser:
		return "ask_user: " + c.Question
	case ToolLocalContext:
		return "local_context: " + c.ContextKind
	case ToolSearch:
		return fmt.Sprintf("tool_search: %q", c.SearchQuery)
	case ToolGetEntityDetails:
		if c.SearchQuery != "" {
			return fmt.Sprintf("get_entity_details: %q", c.SearchQuery)
		}
		return fmt.Sprintf("get_entity_details: %d %s", c.EntityIDCount, c.EntityLevel)
	case ToolRunCommand:
		return "run: " + strings.TrimSpace(c.Body)
	case ToolWriteFile:
		return fmt.Sprintf("write %s (%d bytes)", c.Path, len(c.Body))
	case ToolEditFile:
		what := "exact replacement"
		if c.EditCount > 1 {
			what = fmt.Sprintf("%d exact replacements", c.EditCount)
		}
		if c.DryRun {
			what += ", dry run"
		}
		return fmt.Sprintf("edit_file %s (%s)", c.Path, what)
	case ToolReadMultipleFiles:
		return "read_multiple_files " + strings.Join(ReadPaths(c), ", ")
	case ToolSequentialThinking:
		return describeThinking(c)
	case ToolCreateDirectory:
		return "create_directory " + c.Path
	case ToolMoveFile:
		return fmt.Sprintf("move_file %s → %s", c.Path, c.Destination)
	case ToolGetFileInfo:
		return "get_file_info " + orWorkspace(c.Path)
	case ToolDirectoryTree:
		depth := c.Max
		if depth == 0 {
			depth = DefaultTreeDepth
		}
		excluding := ""
		if n := len(globExcludes(c.Filter)); n > 0 {
			excluding = fmt.Sprintf(" excluding %d pattern(s)", n)
		}
		return fmt.Sprintf("directory_tree %s (depth %d)%s", orWorkspace(c.Path), depth, excluding)
	case ToolReadFile:
		if c.ResourceID != "" {
			if c.ByteOffset != nil {
				return fmt.Sprintf("read_file resource_id=%s (byte %d)", c.ResourceID, *c.ByteOffset)
			}
			if start, count, ranged := CanonicalReadRange(c.Offset, c.Limit); ranged {
				return fmt.Sprintf("read_file resource_id=%s (lines %d-%d)", c.ResourceID, start, start+count-1)
			}
			return "read_file resource_id=" + c.ResourceID
		}
		if c.ByteOffset != nil {
			return fmt.Sprintf("%s %s (byte %d)", c.Tool, c.Path, *c.ByteOffset)
		}
		if start, count, ranged := CanonicalReadRange(c.Offset, c.Limit); ranged {
			return fmt.Sprintf("%s %s (lines %d-%d)", c.Tool, c.Path, start, start+count-1)
		}
		return c.Tool + " " + c.Path
	case ToolWebSearch:
		return fmt.Sprintf("web_search(%q)", strings.TrimSpace(c.Body))
	case ToolWebFetch:
		return "fetch " + c.Path
	case ToolWebResearch:
		return describeWebResearch(c)
	case ToolGlob:
		excluding := ""
		if n := len(globExcludes(c.Filter)); n > 0 {
			excluding = fmt.Sprintf(" excluding %d pattern(s)", n)
		}
		return fmt.Sprintf("glob %q in %s%s%s", strings.TrimSpace(c.Body), orWorkspace(c.Path), excluding, describePageOptions(c))
	case ToolGrep:
		target := orWorkspace(c.Path)
		if c.ResourceID != "" {
			target = "resource_id=" + c.ResourceID
		}
		// The file filter changes what "no matches" means, so it is always
		// shown: a grep limited to *.go must not read as a whole-project miss.
		if filter := strings.TrimSpace(c.Filter); filter != "" {
			target += " (files " + filter + ")"
		}
		return fmt.Sprintf("grep %q in %s%s", strings.TrimSpace(c.Body), target, describePageOptions(c))
	case ToolListDir:
		describePath := ""
		if strings.TrimSpace(c.Path) != "" {
			describePath = " " + c.Path
		}
		return "list_dir" + describePath + describePageOptions(c)
	case ToolPersonalApps:
		return describePersonalAppsCall(c)
	default:
		if c.Path == "" {
			return c.Tool
		}
		return c.Tool + " " + c.Path
	}
}

func describePageOptions(c Call) string {
	var options []string
	if c.SearchLiteral {
		options = append(options, "literal")
	}
	if c.SearchCaseSensitive != nil {
		options = append(options, "case_sensitive="+strconv.FormatBool(*c.SearchCaseSensitive))
	}
	if c.SearchContext != 0 {
		options = append(options, fmt.Sprintf("context=%d", c.SearchContext))
	}
	if c.SearchLimit != 0 {
		options = append(options, fmt.Sprintf("limit=%d", c.SearchLimit))
	}
	if c.SearchCursor != "" {
		options = append(options, "cursor="+truncateLine(c.SearchCursor, 24))
	}
	if len(options) == 0 {
		return ""
	}
	return " [" + strings.Join(options, ", ") + "]"
}

// maxMissingPathHintEntries bounds the directory listing a not-found hint
// shows.
const maxMissingPathHintEntries = 12

// missingPathHint points a model that asked for a path that does not exist
// at the nearest real place. Measured live on Gemma 4 E4B: after a bare
// "no such file or directory" for its invented src/math.go, 8 of 12 samples
// invented another wrong path; told that src/math is a directory and what
// it contains, all 12 went to the right file or listed it. The hint names a
// directory at the path without its extension (src/math.go -> src/math) or
// else the nearest existing ancestor, with up to maxMissingPathHintEntries
// entry names. It reads only through the confined root, skips .git and
// secret-looking names (IsSecretPath), and lists names only.
func missingPathHint(root *os.Root, rel string) string {
	rel = filepath.Clean(rel)
	dir := ""
	if ext := filepath.Ext(rel); ext != "" {
		if info, err := root.Stat(strings.TrimSuffix(rel, ext)); err == nil && info.IsDir() {
			dir = strings.TrimSuffix(rel, ext)
		}
	}
	if dir == "" {
		for parent := filepath.Dir(rel); ; parent = filepath.Dir(parent) {
			if info, err := root.Stat(parent); err == nil && info.IsDir() {
				dir = parent
				break
			}
			if parent == "." || parent == string(filepath.Separator) {
				return ""
			}
		}
	}
	handle, err := root.Open(dir)
	if err != nil {
		return ""
	}
	defer handle.Close()
	entries, err := handle.ReadDir(-1)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		// Secret names are not advertised; the read guardrails would refuse
		// or gate them anyway.
		if entry.Name() == ".git" || IsSecretPath(filepath.ToSlash(filepath.Join(dir, entry.Name()))) {
			continue
		}
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	label := filepath.ToSlash(dir)
	if label == "." {
		label = "the project root"
	} else {
		label = strconv.Quote(label)
	}
	if len(names) == 0 {
		return " " + label + " is an empty directory."
	}
	more := ""
	if len(names) > maxMissingPathHintEntries {
		more = fmt.Sprintf(", … (%d more)", len(names)-maxMissingPathHintEntries)
		names = names[:maxMissingPathHintEntries]
	}
	return " " + label + " is a directory containing: " + strings.Join(names, ", ") + more + "."
}

// missingPathError gives every workspace inspection tool the same bounded,
// confined recovery hint that read_file provides for an invented path.
func missingPathError(root *os.Root, rel, tool string) error {
	return withCode(fmt.Errorf("%s: %q does not exist.%s", tool, filepath.ToSlash(rel), missingPathHint(root, rel)), "not_found", RetryCorrectInput)
}

// alreadyAppliedLine reports the 1-based line where newText occurs, when it
// occurs exactly once and is not blank. edit_file uses it to tell a model
// that an edit whose old_text is gone has most likely been applied already;
// several occurrences say nothing about this edit, so they do not count.
func alreadyAppliedLine(content, newText string) (int, bool) {
	if strings.TrimSpace(newText) == "" || strings.Count(content, newText) != 1 {
		return 0, false
	}
	return strings.Count(content[:strings.Index(content, newText)], "\n") + 1, true
}

func orWorkspace(path string) string {
	if path = strings.TrimSpace(path); path != "" {
		return path
	}
	return "."
}

// fencedForm documents one tool's fenced block form.
type fencedForm struct {
	tool, line string
}

// fencedBuiltinForms lists the built-in tools' fenced forms in the order
// Instructions shows them. NodeInstructions picks a node's own from it.
var fencedBuiltinForms = []fencedForm{
	{ToolListDir, `- list_dir [path] — list one directory level (path optional, defaults to the project root)`},
	{ToolDirectoryTree, `- directory_tree [path] — recursive JSON tree; optional JSON body {"depth":3,"exclude":["node_modules"]}`},
	{ToolGlob, `- glob [path] — find files by name; the body is the pattern (without / it matches names at any depth, e.g. *config*), or {"pattern":"*config*","case_sensitive":false,"exclude":["node_modules"]}`},
	{ToolGrep, `- grep [path] — search file contents; the body is a Go regular expression. Read-only; skips .git and likely secret files.`},
	{ToolGetFileInfo, `- get_file_info <path> — size, type, permissions, and timestamps, without reading the file`},
	{ToolReadFile, `- read_file <path> — a bounded default window; optional JSON body {"offset":1,"limit":200} for a line range, or {"byte_offset":N} to continue a partial giant line. {"resource_id":"ent_..."} instead of a path pages a retained result.`},
	{ToolReadMultipleFiles, `- read_multiple_files — the body is {"paths":["a.go","b.go"]} (at most 10); a failing path is reported inline`},
	{ToolEditFile, `- edit_file <path> — the body is {"old_text":"…","new_text":"…"} or {"edits":[{"old_text":"…","new_text":"…"},…]} (in order, all or nothing). Each old_text must match exactly once — include enough surrounding lines. Optional "expected_resource_id" from a complete prior read rejects stale edits; "dry_run":true previews a diff.`},
	{ToolWriteFile, `- write_file <path> — create or replace a whole file with the block's body; to guard an overwrite use {"content":"…","expected_resource_id":"ent_…"}`},
	{ToolCreateDirectory, `- create_directory <path> — create a directory and missing parents`},
	{ToolMoveFile, `- move_file — the body is {"source":"old/path","destination":"new/path"}; never overwrites`},
	{ToolRunCommand, `- run_command — one shell command line in the project directory, as the block's body`},
	{ToolAskUser, `- ask_user — the body is {"question":"…","choices":["…"],"allow_text":true}; choices (at most 4) and allow_text are optional`},
	{ToolLocalContext, `- local_context — the body is {"kind":"time"} (or system, workspace, processes, clipboard, recent_files) with optional "limit"; clipboard needs approval`},
}

// fencedForms joins form lines, one per line.
func fencedForms(forms []fencedForm) string {
	lines := make([]string, len(forms))
	for i, form := range forms {
		lines[i] = form.line
	}
	return strings.Join(lines, "\n")
}

// Instructions is appended to the system prompt while tools are enabled;
// withWeb adds the web tools when the user has turned them on. Unlike
// NativeInstructions, this text is the only place a fenced-protocol model
// learns each tool's arguments, so it lists every form. MCP discovery rules
// travel with the compact MCP directory, as in native mode.
func Instructions(root string, withWeb bool) string {
	webTools, webRules := "", ""
	if withWeb {
		webTools = fencedForms(fencedWebForms) + "\n"
		webRules = "\n\n" + webInstructions
	}
	return strings.TrimSpace(fmt.Sprintf(`You can work with files in the user's project directory (%s) using tools.
To use a tool, emit a fenced code block whose info string is "tool <name> [path]". Available tools:

%s
%s
Example — save a script, then run it:

`+"```"+`tool write_file scripts/hello.sh
#!/bin/sh
echo hello
`+"```"+`

`+"```"+`tool run_command
sh scripts/hello.sh
`+"```"+`

`+toolChoiceInstructions+`
Rules:
- Paths are relative to the project root; never use absolute paths or "..".
- Writes and non-read-only commands may require the user's approval; a denied action returns "denied by the user" — respect it and continue without that action.
`+askUserInstructions+`
- After you emit tool blocks, stop and wait: the results come back in the next user message, marked "%s".
- Use one block per action. If a body contains triple backticks, open the tool block with four.
- When the task is complete, reply normally without any tool blocks.%s`, root, fencedForms(fencedBuiltinForms), webTools, ResultsPrefix, webRules))
}

// ErrDenied is the result error for calls the user rejected.
var ErrDenied = errors.New("denied by the user")

// DeniedResults builds the results message for a rejected batch.
func DeniedResults(calls []Call) []Result {
	out := make([]Result, len(calls))
	for i, c := range calls {
		// The call never reached a producer, so its outcome is genuinely
		// unknown (never OutcomeFailed — the tool itself neither ran nor
		// failed) — combined with agent.ActionDenied at the controller layer,
		// which is what actually records "the user denied this."
		out[i] = Result{Call: c, Err: ErrDenied, Meta: ResultMeta{
			Outcome: OutcomeUnknown,
			Effect:  EffectUnknown,
			Error:   &ErrorInfo{Code: "permission_denied", Retry: RetryNone, Message: boundErrorMessage(ErrDenied)},
		}}
	}
	return out
}
