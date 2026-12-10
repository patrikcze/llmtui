# How Tool-Calling Works in llmtui

Think of it like a restaurant. The **menu** (tool schema) is what the LLM reads and orders from. The **kitchen** (Go `Runner`) is what actually does the work — reads files, runs commands. The **waiter** (the TUI's tool loop in `internal/tui/app.go`) carries orders back and forth and enforces house rules (approval, sandboxing) before anything gets served. The LLM never touches your disk directly — it only ever emits text or JSON describing what it wants; Go code decides whether and how to actually do it.

## 1. The tool is a contract in two halves

Every built-in tool has two representations that must stay in sync:

- **Schema** — name, description, JSON-Schema parameters. This is what gets shown to the model.
- **Implementation** — a Go function that actually does the work, confined to the workspace.

`internal/tools/native.go`'s `Specs()` is the schema side:

```go
{
    Name:        ToolReadFile,
    Description: "Read a file in the project workspace and return its contents. Paths are relative to the project root.",
    Parameters: json.RawMessage(`{
        "type": "object",
        "properties": {
            "path": {"type": "string", "description": "File path relative to the project root."}
        },
        "required": ["path"]
    }`),
},
```

`internal/tools/tools.go`'s `Runner.ExecuteContext` is the implementation side — a plain switch on tool name:

```go
switch c.Tool {
case ToolReadFile:
    res.Output, res.Err = r.readFile(c.Path)
case ToolWriteFile:
    res.Output, res.Diff, res.Err = r.writeFile(c.Path, c.Body)
...
```

`provider.ToolSpec` (`internal/provider/provider.go`) is just `{Name, Description, Parameters}` — a plain struct, no magic. It gets attached to the outgoing request as `ChatRequest.Tools`.

## 2. Two ways the LLM finds out tools exist

llmtui supports both because local models vary wildly in function-calling quality:

**A. Native function calling** — for models/servers that support it (Ollama tools API, OpenAI-compatible `tools` field). The Go code sends a `ToolSpec` list in the request; the model's API contract handles the rest, and the response comes back as structured `ToolCall{ID, Name, Arguments}` objects, not text.

**B. Fenced-block fallback** — for any model, including ones with no function-calling support at all. Instead of a schema, the system prompt just *tells* the model the syntax in plain English (`Instructions()` in `internal/tools/tools.go`):

```
To use a tool, emit a fenced code block whose info string is "tool <name> [path]".

​```tool write_file scripts/hello.sh
#!/bin/sh
echo hello
​```
```

The model just writes that text as part of its reply. Tools that take a JSON
object accept it in the block body or, when the body is empty, on the fence
line itself (`tool move_file {"source":"a","destination":"b"}`): small models
generalize the documented `web_fetch {…}` form to every tool. `Parse()` in `internal/tools/tools.go` regexes it back out of the reply into the same `Call` struct that the native path produces. This is why the whole downstream pipeline — approval, execution, results — doesn't care which path was used; both funnel into `tools.Call`.

`m.useNativeTools()` (`internal/tui/app.go`) decides which mode a given provider/model gets, and there's an automatic fallback: if a backend rejects `tools` in the request, llmtui remembers that and switches to fenced mode for that provider+model going forward (`resetNativeToolMode` in `internal/tui/app.go`).

## 3. The full round trip

```mermaid
flowchart TD
    A["User message"] --> B["Prompt composer adds tool\ninstructions/specs to system prompt"]
    B --> C["Provider.Chat() — model streams reply"]
    C --> D{"Native ToolCalls\nor fenced blocks?"}
    D -->|native| E["tools.CallsFromNative()"]
    D -->|fenced text| F["tools.Parse()"]
    E --> G["[]tools.Call"]
    F --> G
    G --> H{"callNeedsApproval?"}
    H -->|yes| I["Pause. Show approval UI.\nWait for y/n"]
    H -->|no| J["Runner.ExecuteContext()"]
    I -->|approved| J
    I -->|denied| K["Result{Err: ErrDenied}"]
    J --> L["tools.Result"]
    L --> M["FormatResults() or NativeResults()"]
    K --> M
    M --> N["Fed back as next message\n(role:tool or a user turn)"]
    N --> C
```

Concretely:

1. `Parse` (fenced) or `CallsFromNative` (native, `internal/tools/native.go`) both normalize into `[]tools.Call{ID, Tool, Path, Body, ...}` — one shared internal representation regardless of transport.
2. `m.startToolBatch(calls)` (`internal/tui/app.go`) is the orchestrator. For each call, `callNeedsApproval` (`internal/tui/app.go`) checks a layered policy: a time-limited grant from a previous "always allow" choice, then MCP server approval mode, then `Runner.NeedsApproval` which applies the guardrails (writes ask, non-read-only shell commands ask, secret-file reads ask, read-only stuff like `list_dir`/`glob` never asks).
3. If anything needs approval, the loop **stops** and shows the y/n prompt (`renderApprovalPrompt` in `internal/tui/app.go`) — nothing executes until the user answers.
4. Approved calls run through `Runner.ExecuteContext` (`internal/tools/tools.go`) behind a shared/exclusive execution gate (`internal/tools/execution_gate.go`). Built-in workspace reads and the web tools (`tools.ConcurrentSafe`) may overlap one another; writes, edits, commands, MCP calls, personal apps, skills and controller-handled tools always run alone, in model order, so they never race on the workspace, even with a leftover goroutine from a cancelled batch. A waiting exclusive call blocks new shared ones, so reads cannot starve a write. Every path is resolved and symlink-checked against the workspace root, output size-capped, commands time-boxed. `run_command`'s cap is enforced *during* capture, not after: stdout/stderr are written into a bounded writer (`output_capture.go`) that never retains more than the cap regardless of how much the command produces, so memory stays flat even for a runaway command — it is not buffered in full before truncation.
5. Results go back to the model as either a synthetic user message wrapped in `[tool results]` (fenced mode, `FormatResults`) or as proper `role:"tool"` messages carrying `ToolCallID`/`ToolName` (native mode, `NativeResults` in `internal/tools/native.go`).
6. The model gets another turn with those results in context and can call more tools or answer normally. This repeats up to `tools.max_iterations` (default 10, `toolMaxIter` in `internal/tui/app.go`) — after that the *user* decides whether to grant more rounds, so a long task never silently dies.

### `tools.Result.Meta`: typed outcome and coverage

`tools.Result` (`result.go`) additively carries `Meta ResultMeta` alongside
the legacy `Output`/`Diff`/`Err`/`Entities` fields. This is *not* a second
success/failure signal to reconcile with `Err` — it is the same operation's
outcome, described in a form callers (the agent receipt ledger, the progress
digest, future phases) can switch on instead of pattern-matching rendered
text:

- `Meta.Outcome` — `ok | partial | failed | cancelled | timeout | unknown`.
  A successful-but-incomplete observation (e.g. `grep` skipping an
  oversized file) is `partial` with `Err == nil` — it is not, and must
  never be treated as, an execution failure. A clean, exhaustive zero-match
  result is `ok`, not a fabricated failure.
- `Meta.Error` — set only alongside a non-nil `Err`; carries a stable,
  closed `Code` (see `errorCodeVocabulary` in `result.go`, e.g.
  `not_found`, `stale_source`... — this phase's exact set is pinned by
  `TestErrorCodeVocabularyIsClosedAndStable`) and a `Retry` hint
  (`none | correct_input | reread | later | reconnect`). `Code` is never
  `err.Error()` — it is a fixed vocabulary a caller can switch on.
- `Meta.Coverage` — `SourceComplete`/`CaptureComplete`/`PreviewComplete`
  booleans plus observed/retained/total byte-and-line counts (nil totals
  mean genuinely unknown, never guessed). This is how a capped scan
  discloses that a zero-match result is not proof of absence. For
  `run_command`, `ObservedBytes`/`RetainedBytes` come from the bounded
  capture writer's own counters, not from measuring the final formatted
  string.
- `Meta.ContentDigest` — for `run_command`, the SHA-256 of every byte the
  command wrote to stdout/stderr, retained or truncated away — the
  full-stream digest, not a digest of only the retained/truncated prefix,
  so two truncated results with an identical retained prefix but different
  actual output never collide.
- `Meta.Window` — the position of a bounded view inside a larger
  representation, where pagination applies; `nil` where it doesn't yet
  (list_dir, glob — a later phase adds their pagination).
- `Meta.Effect` — `none | changed | unchanged | unknown`, independent of
  `Outcome`: an executed command that timed out can be `Effect=unknown`
  without that implying the command never touched a file.

`agent.ActionStatus` (`executed | denied | blocked | unknown`) is a
separate, controller-owned concept recorded by the batch/approval layer —
producers never set it, and it is not duplicated onto `Result`/`Meta`. A
caller combines the two ("user denied," "controller blocked," "tool
failed") rather than looking for a single merged field.

Web fetches retain one bounded extracted body in the session entity registry
before applying the model preview cap. `cache_mode=auto` can reuse that body
only while its recorded freshness and `cache_max_age` permit it; `cached`
fails visibly when no retained body is eligible, and `refresh` performs a new
network observation. Validators are used for conditional requests and a 304
reuses the same retained body. The requested URL identity is recorded
separately from the final redirect URL, and URL userinfo is rejected.

The body registry defaults to memory. Setting `entities.output_storage: disk`
selects a private per-session spool under the configured
`entities.output_storage_path` (or the OS temporary directory). Files use
owner-only permissions, random names, an ownership marker, atomic staging,
and the same per-body and aggregate quotas. Disk setup or quota failures fall
back to bounded memory at startup with a visible diagnostic; the registry
never turns a failed write into a usable resource ID.

Phase 8 calibration keeps the bounded defaults at 200 read lines and 512 KiB
file/output caps because no configured local-model run justified a change. The
content-safe evidence and benchmark snapshot are in the
[Phase 8 report](architecture/next-generation-tool-runtime-phase8-report.md).

This phase's shared formatter (`formatResultContent`, called by both
`FormatResults` and `NativeResults`) renders `Meta`-blind: model-visible
text is byte-identical to before `Meta` existed. `Meta` is available for a
later phase's formatter to surface; nothing today parses it out of the
rendered string, and nothing should — read it off `Result.Meta` directly.

### The same round trip as a conversation

The flowchart above shows the plumbing; here is what actually happens between
you, the model, and your disk when the model needs to do real work. Nothing on
your machine is touched until a Go function runs, and every write or command
pauses for your approval first.

```mermaid
sequenceDiagram
    autonumber
    participant U as You
    participant C as llmtui controller
    participant M as Local model
    participant R as Runner (sandbox)

    U->>C: "write a backup script to scripts/backup.sh"
    C->>M: chat request + tool schemas
    M-->>C: tool_call write_file(path, content)
    Note over C: write_file is a side effect
    C-->>U: approval prompt (shows file + diff)
    U-->>C: Yes
    C->>R: ExecuteContext(write_file)
    R-->>C: wrote 214 bytes (path confined, journaled)
    C->>M: tool result (role:"tool", tool_call_id)
    M-->>C: final text: "Saved. Run it with sh scripts/backup.sh"
    C-->>U: rendered answer
```

A read-only call (`read_file`, `list_dir`, `glob`, `grep`, or a provably
read-only `run_command`) skips the approval step entirely and runs straight
through the Runner. The model can chain several of these rounds before it
answers — that is the normal shape of a multi-step task.

### Standards: OpenAI-compatible and Anthropic

llmtui's native tool path targets the **OpenAI Chat Completions tool-calling
contract**, which Ollama, LM Studio, vLLM, and llama.cpp all speak:

- **Tool definition** — each tool is sent as
  `{"type": "function", "function": {"name", "description", "parameters"}}`,
  where `parameters` is a JSON Schema object. Object schemas with no properties
  are normalized to an explicit empty object (`NormalizeToolParameters`,
  `internal/provider/tools.go`) so strict backends accept them.
- **Tool call** — the assistant message carries a `tool_calls` array of
  `{"id", "type": "function", "function": {"name", "arguments"}}`, where
  `arguments` is a JSON *string*. Streaming deltas are reassembled into whole
  calls before execution.
- **Tool result** — each result goes back as a `role:"tool"` message with the
  matching `tool_call_id`. Because Ollama omits IDs and some backends repeat
  them, `EnsureToolCallIDs` synthesizes/repairs them so the assistant's calls
  and the tool results always correlate — otherwise the next request is a
  protocol error.
- **Usage** — streaming requests set `stream_options.include_usage` so token
  counts arrive on the terminal event.

**Anthropic (Messages API).** llmtui does not ship a dedicated Anthropic
adapter; Claude models are reached through an OpenAI-compatible gateway. The
*concepts* map one to one — a named tool with a JSON-Schema input, a
model-issued tool-use request, and a correlated tool result — but Anthropic's
native wire shape differs and is intentionally **not** emitted directly:

| Concept | OpenAI-compatible (what llmtui sends) | Anthropic native (not emitted) |
| --- | --- | --- |
| Tool schema | `tools[].function.parameters` (JSON Schema) | `tools[].input_schema` (JSON Schema) |
| Model asks for a tool | assistant `tool_calls[]` | assistant content block `type:"tool_use"` |
| Result correlation | `role:"tool"` + `tool_call_id` | user content block `type:"tool_result"` + `tool_use_id` |

If a first-class Anthropic backend is ever added, only this wire mapping needs
implementing; the registry, guardrails, approval flow, and Runner are
transport-agnostic and would not change.

**Fenced fallback** (section 2 above) is llmtui's own plain-text protocol for
models with no function-calling at all. It is not part of either vendor
standard; `Parse()` normalizes it into the same internal `tools.Call` so the
downstream pipeline is identical.

## 4. The registry is metadata, not execution

`internal/tools/registry.go` is a separate catalog (`CapabilityInfo{Name, Description, Source, Safety, Approval, Parameters}`) used by `/tools`, debug views, and future MCP/RAG capability listing. It reuses `Specs()` as source of truth so the docs never drift from the actual schema, but it does **not** execute anything — execution always goes through `Runner`. This is a nice separation: "what tools exist and what can they touch" (`Registry`) is decoupled from "how do I actually run one" (`Runner`).

## 5. Skills: they're prompt extensions, not code

`skill_load` genuinely is a "tool" in the schema/dispatch sense (it has a `ToolSpec`, goes through the approval/execution pipeline), but its Go implementation only marks the skill active for the run (`Skills.LoadSkillForRun`) and reports the result or a recoverable error — see the doc comment on the `ToolSkillLoad` constant in `internal/tools/tools.go`:

> "It executes no code and grants no permissions: the skill body is included by the prompt composer on the next inference."

So a "skill" isn't a capability at all — it's a labeled block of instructions that `internal/prompt` splices into the system prompt once activated. The `skill_load` tool is just the mechanism by which the *model itself* can request that a particular instruction block be added to its own context on the next turn.

## 6. Assistant interaction and progressive disclosure

Three built-ins are controlled before ordinary Runner execution:

- `ask_user` is a control-flow barrier. The TUI pauses, reuses the existing
    question picker or free-text input, and returns the answer under the original
    `tool_call_id`. It is never an approval. Side-effecting siblings in the same
    batch do not run. It is offered in regular chat and agent mode whenever
    tools are enabled, through native function calling or the fenced fallback.
    Both protocols keep the original turn open while waiting. The model is
    instructed to use it for necessary clarification instead of a prose-only
    question, with up to four choices when appropriate. Multiple search results
    alone do not require clarification; tool approval uses its own prompt.
- `local_context` uses an injectable local collector behind `Runner`. It returns
    bounded structured facts for `time`, `system`, `workspace`, `processes`,
    `clipboard`, and `recent_files`. Clipboard is the only kind that enters
    approval. `kind=time` returns the authoritative current local and UTC time
    (date, time, weekday, IANA zone when reliably known, zone abbreviation,
    numeric UTC offset, RFC 3339 timestamps, unix seconds) from an injectable
    clock — production reads the wall clock, tests inject a fixed one. It makes
    no network request and never shells out; the system zone name comes from
    `TZ` or the `/etc/localtime` symlink, and `context.timezone` can pin an
    IANA zone. An unloadable `context.timezone` is a clear tool error, never a
    silent UTC fallback. Asking only for `time` does not run the slower
    system-information collectors.
- `tool_search` searches the authoritative eligible catalog deterministically.
    It is model-visible only while discovery hides MCP schemas.
    It adds selected full schemas to a bounded task-local disclosure set, so the
    next inference can invoke them through the normal execution and approval
    path. Multiple search calls may share a batch only when every call is a
    valid `tool_search`; validation and mixed-batch rejection are atomic, then
    all correlated results produce exactly one continuation inference.

`eligibleToolSpecs` owns the complete current catalog. `modelVisibleToolSpecs`
applies the threshold and disclosure set, and drops `tool_search` while nothing
is hidden. `activeToolSpecs` exposes that exact
visible snapshot only for native providers, which keeps provider requests,
cache keys, context estimates, debug hashes, and the HTTP registry aligned.
Fenced fallback receives the same visible dynamic MCP metadata in prompt form.
Neither protocol can execute a guessed hidden MCP name.

Embedded inference validates native names against the exact request snapshot
before the TUI sees a call. Its typed “not offered” error lets the controller
recognize one exact eligible-but-hidden MCP name and perform a one-shot fresh
inference with that schema visible; it does not turn the failed generation into
an executable call. Unknown, fuzzy, disconnected, and already-visible names
remain ordinary provider errors. Fenced calls instead reach the shared
controller guard and get a correlated discovery instruction.

MCP `isError` results keep a concise error classification separate from the
complete sanitized and untrusted-framed output. The model receives both, the
default transcript summary shows the actionable first line, and `/tools output`
shows the complete stored detail. The no-progress digest includes both fields,
so changed diagnostic detail counts as changed evidence.

---

## Worked example: a `brush_teeth` tool

Say you want a (harmless, illustrative) tool the model can call with parameters like duration and brush type. Here's every surface you'd touch, following the "Add or change a workspace tool" checklist — **shown only, nothing applied to the codebase**.

**1. Name the tool** — the "Known tool names" const block in `internal/tools/tools.go`:

```go
const ToolBrushTeeth = "brush_teeth"
```

**2. Native schema** — `internal/tools/native.go`, added to `Specs()`:

```go
{
    Name:        ToolBrushTeeth,
    Description: "Brush teeth for a given duration using a chosen technique.",
    Parameters: json.RawMessage(`{
        "type": "object",
        "properties": {
            "duration_seconds": {"type": "integer", "description": "How long to brush, in seconds."},
            "technique":        {"type": "string", "enum": ["manual", "electric"], "description": "Brushing technique."}
        },
        "required": ["duration_seconds", "technique"],
        "additionalProperties": false
    }`),
},
```

This is what the model actually reads — the schema *is* the documentation the LLM reasons from. Tight `enum`/`required`/`additionalProperties` constraints matter: they're what stops the model from inventing a `"technique": "ultrasonic"` your Go code doesn't handle.

**3. Argument mapping** — extend `nativeArgs` and `CallsFromNative` (both in `internal/tools/native.go`):

```go
type nativeArgs struct {
    ...
    DurationSeconds int    `json:"duration_seconds"`
    Technique       string `json:"technique"`
}
```

```go
case ToolBrushTeeth:
    c.Max = args.DurationSeconds   // reusing an existing int field, or add a dedicated one on Call
    c.Filter = args.Technique
```

(In a real change you'd likely add dedicated fields to `Call` rather than repurpose `Max`/`Filter` — those happen to be free integer/string slots today, but a real PR should give `brush_teeth` its own named fields for clarity.)

**4. Fenced-block fallback text** — `Instructions()` in `internal/tools/tools.go`, so non-native models can still call it:

```
- brush_teeth <technique> — brush teeth; the block body is the duration in seconds
```

with a parser rule in `Parse`/the doc comment showing:

```
​```tool brush_teeth electric
120
​```
```

**5. Implementation** — a case in `Runner.ExecuteContext` (`internal/tools/tools.go`):

```go
case ToolBrushTeeth:
    res.Output, res.Err = r.brushTeeth(c.Filter, c.Max)
```

```go
func (r *Runner) brushTeeth(technique string, seconds int) (string, error) {
    if seconds <= 0 {
        return "", fmt.Errorf("brush_teeth needs a positive duration")
    }
    if technique != "manual" && technique != "electric" {
        return "", fmt.Errorf("unknown technique %q", technique)
    }
    return fmt.Sprintf("brushed teeth for %ds using %s technique", seconds, technique), nil
}
```

Note this tool touches no filesystem and no process — so unlike `write_file`/`run_command` it wouldn't need path resolution or sandboxing at all. It's a good illustration that the safety machinery (`resolve`, symlink checks, command classification) is opt-in per tool, applied only where a tool can actually touch something.

**6. Safety classification & approval policy** — `internal/tools/registry.go`:

```go
safetyForBuiltin[ToolBrushTeeth] = SafetyReadOnly     // or a new class if it had side effects
approvalForTool[ToolBrushTeeth]  = "no"               // no side effects worth confirming
```

And in `Runner.NeedsApproval` (`internal/tools/tools.go`) it'd fall into the default `switch` case — which currently means "true" (ask) unless explicitly listed as safe. You'd add it to the no-approval branch if it's genuinely harmless.

**7. Register it in the `DefaultRegistry`** loop that already iterates `Specs()` — nothing extra needed there, it's automatic once step 2 is done.

**8. Tests** — per the playbook: parser/native-conversion test, a success case, a failure case (bad technique/negative duration), and an approval-classification test confirming it does *not* prompt.

That's the whole shape: **schema → parse/convert → approval gate → sandboxed execution → structured result → fed back to the model**. Every real tool in this codebase (`read_file`, `write_file`, `edit_file`, `run_command`, `web_fetch`, MCP tools) is this same skeleton with different amounts of guardrail machinery bolted onto step 5 depending on what it's capable of touching.

### `edit_file` and ranged `read_file`

`read_file` takes an optional 1-based `offset`/`limit` line range (default 200
lines, hard cap `MaxReadLimit` = 500). Omitting both is the unchanged
whole-file read. A ranged read streams through the confined file, returns the
selected lines **verbatim**, and keeps the returned body within
`tools.max_file_kb`; scanning is separately bounded at 64 MiB. The result has
one compact `[read_file: path lines A-B of N, next_offset=C]` header and never
per-line numbers, so the model can copy a fragment straight into an
`edit_file` `old_text`.

`edit_file` performs exactly one literal, exact-match replacement in an
existing text file: zero matches or more than one fails without writing.
When `old_text` is gone but `new_text` occurs exactly once, the zero-match
error says the edit appears to be applied already (with its line) and not to
repeat it (`no_change`), instead of the generic re-read advice: small models
otherwise resend a successful edit until the repeated-call guard ends the run.
A path that does not exist (`read_file`, `read_multiple_files`, `edit_file`,
`grep`, `list_dir`, `glob`, `get_file_info`, `directory_tree`) is reported
plainly together with the nearest real directory and up to 12 of its entry
names: a directory at the path without its extension
(`src/math.go` → `src/math`), else the nearest existing parent. In an earlier
Gemma 4 E4B test of the `read_file` hint, 12 of 12 samples went to the right
file; a bare "no such file or directory" led 8 of 12 to invent another wrong
path. The other inspection tools now return the same hint when a path is missing.
It does not extend the tool subsystem — it shares `write_file`'s
`writeFileChecked` core (workspace confinement, blocked-path guardrails, the
size cap, the confined staged-write-then-atomic-rename publish, the display
diff). The only addition is a precondition: `edit_file` passes the bytes it
computed the change against, and `writeFileChecked` refuses the write if the
file no longer holds exactly those bytes — checked once before staging and
again immediately before the publishing rename, so a change introduced
while the write itself is in flight is also caught. That is optimistic
staleness detection, not compare-and-swap: an external writer landing after
that last check can still have its change overwritten by the rename (see
`internal/tools/file_write.go`'s "honest concurrency guarantee" comment).
When the controller has delivered a complete file snapshot, the model may
pass its `resource_id` as `expected_resource_id` to `edit_file` or to the
structured overwrite form of `write_file`. The controller pins that body
through approval and execution rechecks the complete raw digest, so an
external change fails as `stale_source`; without an observed version the
legacy exact-text-only edit and unguarded overwrite paths remain available.
A `read_file` result shows that version as one line,
`[file version ent_… — pass it as expected_resource_id to edit_file or write_file for this file]`,
and does not print the read's citation entity (still registered for Entity
Context and `get_entity_details`). Measured on Gemma 4 E4B re-reading after a
stale edit, the earlier two-block form (citation ID plus "retained output … read
it back instead of rerunning this command") led to a valid `old_text` in 10 of
40 next edits; the single line, in 39 of 40. Other tools keep both blocks.
If the model supplies a citation-only entity as `expected_resource_id`, the
edit is rejected and the error points it back to the file-version line.

`edit_file` also accepts an `edits` list (at most 16) instead of the single
`old_text`/`new_text` pair. The replacements apply in order, each against the
text produced by the previous one, and the whole call is all or nothing: one
missing or ambiguous `old_text` (or edits that cancel out) writes nothing.
Matching stays exact — there is no whitespace-tolerant fallback. With
`dry_run: true` the call returns a git-style unified diff (`---`/`+++`/`@@`)
of the would-be result to the model and writes nothing. A dry run still goes
through the write guardrails and confinement, asks only when the path is a
secret file (its diff shows file lines, like a read), is not journaled as a
side effect, and is recorded as a *preview* so it never counts as an agent
write receipt. Approval grants, no-progress fingerprints and operation keys
derive from `tools.EditIdentity`, which covers every pair and the dry-run
flag.

### Filesystem inspection and structure tools

These complement the core file tools with the coverage of the reference MCP
filesystem server, implemented natively in `internal/tools`:

| Tool | Class | Approval | Notes |
| --- | --- | --- | --- |
| `read_multiple_files` | read-only | ask if any path is a secret file | Up to 10 paths, each read through `read_file`'s own confined reader (default window) under a `==> path <==` header. A failing path is reported inline; the combined output is bounded by `tools.max_file_kb`. Use `read_file` for ranges or a version to edit against. |
| `get_file_info` | read-only | no | `Lstat` metadata only — type, size, permissions, modified time, plus created (macOS, Windows) and changed (macOS, Linux) where the OS records them. Never reads content; a symlink is described, not followed. |
| `directory_tree` | read-only | no | Compact JSON `{name, type, children}` tree, `depth` 1–10 (default 3), at most 2000 entries, `exclude` globs, skips `.git`, never follows symlinks (`type: "symlink"`). A directory cut off by depth or the entry limit carries `truncated: true`. |
| `create_directory` | workspace write | ask | `mkdir -p`; an existing directory is success with no change. |
| `move_file` | workspace write | ask | Moves or renames a file or directory and creates missing destination parents. Never overwrites, never deletes. |

`glob` covers the reference `search_files`: a pattern without `/` matches
names at any depth (`*config*` is a partial-name search), `case_sensitive:
false` folds case, and `exclude` (at most 16 globs) prunes matching files and
whole directories. `list_dir` already marks directories with a trailing `/`.
The reference `list_allowed_directories` has no equivalent because llmtui has
exactly one workspace root, stated in the system prompt and in
`local_context kind=workspace`.

`create_directory` and `move_file` share `write_file`'s admission: the write
guardrails (`.git`, `.ssh`/`.gnupg`, `.llmtui`, shell startup files),
symlink-evaluated confinement that walks up to the deepest existing ancestor
(so a not-yet-existing path under a symlinked directory is still checked),
and rejection of any symlink path component. `move_file` applies all of it to
**both** source and destination, refuses to move a symlink, refuses moving a
directory into itself, and refuses renaming a likely-secret file to a name
`IsSecretPath` would not flag — the secret-read prompt keys on the logical
name, so such a rename would launder it. The rename itself cannot replace an
existing destination: `renameat2(RENAME_NOREPLACE)` on Linux and
`renameatx_np(RENAME_EXCL)` on macOS run against parent directories opened
through `os.Root`; Windows uses `MoveFileEx` without
`MOVEFILE_REPLACE_EXISTING`; other platforms and filesystems without the
flag fall back to an existence check plus `os.Root.Rename`, where only an
external process creating the destination in that gap could race it.

These five tools (and `sequential_thinking`) are listed in
`tools.ThresholdExemptTools` and are not counted against
`tools.discovery.threshold`, so adding them did not change which MCP tools an
existing setup sees.

### `sequential_thinking`

An opt-in (`tools.sequential_thinking.enabled`, default off) native
equivalent of the reference `sequentialthinking` MCP server. Each call
records one numbered thought (`thought`, `thought_number`, `total_thoughts`,
`next_thought_needed`, optionally `is_revision`/`revises_thought`,
`branch_from_thought`/`branch_id`, `needs_more_thoughts`; the reference
camelCase spellings are accepted too) and returns a JSON status:
`thought_number`, `total_thoughts` (raised to the thought number if
exceeded), `next_thought_needed`, `branches`, `thought_history_length`,
`remaining_thoughts`. The thought text is not echoed back.

State is a bounded log on the `Runner` — at most 64 thoughts of 4 KB and 16
branches — reset at every session boundary (`resetEntities`) and at the start
or resume of each `/agent` run, and never persisted. The tool has no file,
command or network effect, needs no approval, and runs in model order. In
`/agent` a thinking step never counts as new evidence, so a model cannot look
productive by only planning; it does count toward the tool-call budget.

**When to enable it.** Like the reference server, it is meant for models
without built-in reasoning, where it gives an otherwise single-pass model a
place to plan, revise and branch. With a thinking model and reasoning on, the
model already plans privately before every step, so each `sequential_thinking`
call adds a second, visible layer at the cost of a full model turn (a
live Gemma 4 E4B run with reasoning on spent 20–50 s per call and still
interleaved one or two thoughts with actions). Leave it off for reasoning
models; small models of either kind often use it shallowly.
