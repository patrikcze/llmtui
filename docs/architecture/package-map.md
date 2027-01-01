# Package map

A layer-by-layer tour of every Go package under `internal/`, plus a
cross-check for apparent duplication (the same noun — *skill*, *memory*,
*tool*, *runtime* — showing up in several packages).

Current inventory: 48 Go packages (47 under `internal/` plus `cmd/llmtui`),
about 150k Go LOC including tests (excluding `third_party/`), measured
2026-10-14. Use `go list ./...`
for the exact package inventory; keep this file in sync with the one-line list
in the README's "Package layout" section. File lists below name production
files unless a developer-only test or fixture is called out explicitly.

## The dependency shape

```
cmd/llmtui ──> internal/cli ──> internal/app ──> internal/provider/{ollama,openai,embedded,mock}
                    │               │
                    └──> internal/tui ──────────> everything else
```

- `internal/tui` is the hub: it directly imports 31 internal packages in the
  current inventory.
- `internal/provider` is the most-imported shared leaf, with 15 direct package
  importers in the current inventory.
- Nothing imports `internal/tui` except `internal/cli`.
- Lower layers (`provider`, `config`, `history`, `tools`, `terminaltext`,
  `untrusted`) never import upward. The rule is enforced by package-doc
  contracts — e.g. `memoryindex` forbids `memory`/`rag` importing it back.

---

## 1. Entry point and wiring

| Package | Purpose | Files |
|---|---|---|
| `cmd/llmtui` (outside `internal`) | `main()` only. Holds the `-ldflags` version vars, calls `cli.NewRootCmd`. | `main.go` |
| `internal/cli` | The Cobra command tree: `chat`, `config`, `providers`, `models`, `runtime`, `doctor`, `history`, `stats`, `version`, `self`, `personal-apps`, and `decision` (Laya model management and explicit `runtime status`/`predict`). `root.go` owns flag → viper → config precedence (only binds flags the user actually set). Each other file is one subcommand. `self.go` (like `version.go`) bypasses config loading. | `root.go`, `chat.go`, `config.go`, `providers.go`, `models.go`, `runtime.go`, `doctor.go`, `history.go`, `stats.go`, `version.go`, `self.go`, `personal_apps.go`, `decision.go`, `decision_runtime.go` |
| `internal/app` | Config → concrete-provider factory. `factory.go` builds `provider.Provider` instances (embedded/ollama/openai/mock), HTTP clients, sampling defaults, `ActiveOverrides`. `skills.go` is two helpers translating config → `skill.Options` (shared by the TUI and `doctor` so they cannot drift). | `factory.go`, `skills.go` |
| `internal/config` | Viper-based loader. Precedence: flags > env (`LLMTUI_`) > YAML > defaults. `config.go` holds every config struct + validation + path resolution; `embedded.go` the embedded-provider options. | `config.go`, `embedded.go` |

---

## 2. Provider layer (`internal/provider/...`)

| Package | Purpose | Key files |
|---|---|---|
| `provider` | The abstraction everything else codes against: `Provider` interface, `ChatRequest`/`ChatEvent`, `ModelInfo`, tool specs. Plus cross-provider helpers: `capabilities.go` (supported / unknown / unsupported tri-state), `model_protocol.go` (`ModelFamily` — centralized model-name detection instead of scattered substring checks), `thinkfilter.go` (strip leaked `<think>` from content), `vision.go` (heuristic vision-model detection), `tools.go` (normalize JSON schemas for strict backends), and diagnostic/conformance probes that never execute host tools. | `provider.go`, `capabilities.go`, `model_protocol.go`, `thinkfilter.go`, `vision.go`, `tools.go`, `tool_errors.go`, `tool_diagnostics.go`, `tool_conformance.go` |
| `provider/ollama` | Native Ollama API (`/api/chat`), NDJSON streaming, tool calls. | `ollama.go` |
| `provider/openai` | Any OpenAI-compatible server (LM Studio, vLLM, llama.cpp, Unsloth). `stream.go` is the SSE parser including the `reasoning` / `reasoning_content` channels. | `openai.go`, `stream.go` |
| `provider/mock` | Offline demo provider so the TUI runs with no backend. | `mock.go` |
| `provider/embedded` | In-process llama.cpp provider — pure Go, zero cgo. The native engine sits behind the `Runtime` interface (`runtime.go`) so this layer builds and tests everywhere. `utf8.go` (rune-split reassembly), `stopscan.go` (stop-string detection across token boundaries), `options.go` (sampling config). | `embedded.go`, `runtime.go`, `options.go`, `utf8.go`, `stopscan.go` |
| `provider/embedded/llamart` | The one place native code lives: implements `embedded.Runtime` via `yzma`'s llama.cpp bindings (`purego`, no cgo). `harmony.go` (GPT-OSS Harmony protocol), `reasoning.go` (delimiter families), `tools.go` (native tool-call parsing), `vision.go` (mtmd image embeddings), `generate.go` (jinja chat templates), `logcapture.go` (surface native load failures), `recover.go` (FFI panic → error), `libraries.go` (shared-lib presence check). | `runtime.go`, `generate.go`, `tools.go`, `vision.go`, `harmony.go`, `reasoning.go`, `logcapture.go`, `libraries.go`, `recover.go` |
| `provider/embedded/mlxrt` | Experimental `engine: mlx` (ADR 0019): implements `embedded.Runtime` by driving the separately built `llmtui-mlx-worker` (`workers/mlx`, its own Go module) over JSON lines on stdio. Pure Go, no cgo. It verifies the worker against `SHA256SUMS` before launch, keeps llmtui's private import records, and does MLX imports. Native MLX code runs only in the worker process. | `runtime.go`, `worker.go`, `verify.go`, `store.go`, `importer.go` |
| `internal/runtime` (top-level, *not* Go's `runtime`) | Resolution / verification / install of the llama.cpp **shared libraries** for the embedded provider. Multi-tier lookup (config → env → exe-relative → user-data → legacy), hash verification against embedded trusted digests, `install.go` downloads and pins managed runtimes, `manifest.go`/`pin.go` track them, and platform-specific ownership/preparation handles release layout. See also `docs/architecture/embedded-local-inference.md`. | `resolver.go`, `verify.go`, `install.go`, `manifest.go`, `pin.go`, `platform.go`, `ownership_{unix,windows}.go`, `prepare_{other,windows}.go` |
| `internal/selfupdate` | Self-management for the **llmtui binary itself** (`self check/update/install/path`) — distinct from `internal/runtime`, which manages the llama.cpp libraries. GitHub Releases discovery + semver comparison (`github.go`, `version.go`), asset selection/checking (`asset.go`, `check.go`), streamed HTTPS download with a host allowlist (`download.go`), `checksums.txt` signature and hash verification (`signature.go`, `checksum.go`), hardened tar.gz/zip extraction into a private staging dir (`archive.go`), install-path layout per OS/scope (`layout*.go`), and a transactional binary+runtime replacement with rollback (`install.go`). Cobra-free so the transaction is unit-testable. Imports `internal/runtime` only to locate a bundled runtime to copy. See `docs/self-management.md`. | `github.go`, `version.go`, `asset.go`, `check.go`, `download.go`, `signature.go`, `checksum.go`, `archive.go`, `layout*.go`, `manifest.go`, `pathenv.go`, `pathinfo.go`, `pathpublic.go`, `install.go`, `installcurrent.go`, `update.go`, `selfupdate.go` |
| `internal/selfupdate/relsign` | Maintainer and release-workflow tool (`go run`): creates the release key and signs `checksums.txt`. Not part of any release. |

---

## 3. Prompt / conversation / agent layer

| Package | Purpose | Files |
|---|---|---|
| `internal/chat` | Plain conversation state + usage stats. | `session.go` |
| `internal/entity` | Bounded session-local runtime entity registry with opaque IDs, progressive detail resolution, deterministic eviction, expiration, retention scopes, and optional owner-only temporary disk backing. See `docs/architecture/entity-context-runtime.md` and the [Phase 8 calibration report](next-generation-tool-runtime-phase8-report.md). | `entity.go`, `registry.go`, `resource.go`, `body_registry.go`, `body_memory.go`, `body_disk.go` |
| `internal/prompt` | Builds provider-ready messages from inspectable **sections** (system, template, model hints, summary, memory, skills, RAG). Core rule: the raw user message is never rewritten. `Mode` = minimal / balanced / coding. See `docs/prompt-composition.md`. | `compose.go` |
| `internal/contextmgr` | Keeps the conversation inside the model's context window — token estimation, truncation, summarization. Special-cases `local_context` tool output as volatile (keeps a provenance marker, drops the payload). See `docs/context-management.md`. | `contextmgr.go` |
| `internal/modelprofile` | Per-model-family default tuning (context window, temperature, prompt style, JSON-mode support). Built-ins + config overrides. | `profile.go` |
| `internal/agent` | Provider- and UI-independent **state machine** for bounded, verified `/agent` runs, driven by the TUI adapter (`internal/tui/agent_loop.go`): stages (trigger → contract → rules-load → executor → verifier → memory-write → stop-check), `criteria.go` (semantic acceptance criteria, exact-read coverage proof, evidence ledger, read-coverage facts), `deterministic.go` (`EvaluateDeterministic` — failure-only mechanical verdicts and recovery objectives), `yield.go` (pure same-episode yield policy), `policy.go` (`Decide()` — budget/stop logic, no side effects), receipts/recovery attribution and executed-call accounting, behavior statistics, and `store.go` (persist runs: compaction, revision ordering, redaction). See `docs/agent-loop.md`; `docs/architecture/v1-agent-runtime.md` is the original design. | `types.go`, `run.go`, `criteria.go`, `deterministic.go`, `yield.go`, `policy.go`, `store.go`, `errors.go`, `assistance.go`, `observations.go`, `proof.go`, `receipts.go`, `recovered.go` |
| `internal/agentverify` | Adapts `provider` to fresh-context, tool-free agent control requests: task-contract establishment before cycle 1 and semantic verification after execution (strict envelope parse, one bounded format repair, one per-criterion repair for a bare multi-criterion pass). Deliberately separate from `agent`, which stays provider-neutral. | `contract.go`, `verifier.go` |
| `internal/decision` | Opt-in **Laya** structured-decision engine: provider-independent typed decision contracts, logits decoding, golden fixtures, model acquisition/verification, and execution through an explicit MLX subprocess (`mlx_worker.py`). A decision is a typed signal, never an authorization primitive; the agent loop uses it only through the shadow/add-only seam in `internal/tui/agent_observer.go`, and nothing loads during normal chat startup. See `docs/decision-engine.md`. | `types.go`, `decode.go`, `golden.go`, `models.go`, `model_manager.go`, `preprocess.go`, `router.go`, `runtime.go`, `service.go`, `mlx.go`, `mlx_validation.go`, `doc.go` |
| `internal/harness` | Opt-in k=1 harness experiments: content-addressed catalog overlays, strict provider proposals, restricted fixture probes, deterministic comparison/composition, atomic adoption/rollback and a separate expiring experience library. Imports no TUI code; owns no agent execution or permissions. See `../harness-experiments.md`. | `snapshot.go`, `proposal.go`, `fixture.go`, `experiment.go`, `store.go`, `doc.go` |
| `internal/eval` | Developer-only, opt-in evaluation library and endpoint tests. Repeats contract-stage and safe native-tool conformance probes, records bounded content-safe metrics (including optional Phase 8 baseline/candidate/fixture binding), and writes JSONL reports. It never runs automatically in CI, never executes host tools, and is not part of the normal chat runtime. | `doc.go`, `live.go`; opt-in endpoint test `live_test.go`; fake-provider tests `live_test_internal_test.go` |

---

## 4. Retrieval and memory layer

| Package | Purpose | Files |
|---|---|---|
| `internal/memory` | Small user-curated preference snippets. Off by default, never auto-stores, must never hold secrets. See `docs/memory.md`. | `memory.go` |
| `internal/rag` | Optional local workspace index + keyword retrieval (BM25-lite, no embeddings, no vector DB). `index.go` (build), `store.go` (on-disk `index.json`, one per workspace), `context.go` (render snippets as a labeled reference block), `secrets.go` (skip the whole file on a credential match). See `docs/rag.md`. | `rag.go`, `index.go`, `store.go`, `context.go`, `secrets.go` |
| `internal/memoryindex` | The **aggregator / facade** above `memory` + `rag` + agent-runs + a project-fact store. `Retriever` fans a `Query` across pluggable `Source`s, dedups by content hash, sorts deterministically. `project_store.go` is its own persisted store of architecture / convention / decision facts. Powers `/memory search` and `/memory explain`. | `types.go`, `retriever.go`, `sources.go`, `user_source.go`, `rag_source.go`, `project_source.go`, `project_store.go` |
| `internal/redact` | The one shared, best-effort secret-shaped-text pattern applied before bounded records reach disk (agent runs, project facts, episode summaries, entities). A last-line pattern match, not a secret manager. | `redact.go` |
| `internal/history` | Session persistence + cumulative usage log (`usage.jsonl`) + episode records (which skills were active) + an append-only **operation journal** (`operations.go`) that keeps one accepted side effect from running twice, or again after a crash without confirmation. See `docs/architecture/v1-state-and-storage.md`. | `history.go`, `operations.go`, `usage.go` |
| `internal/filelock` | Cross-process advisory lock (`<path>.lock`, `flock` / `LockFileEx`) held around a read-modify-write of a file that `internal/atomicfile` replaces by rename. Leaf package. | `filelock.go`, `filelock_{unix,windows,other}.go` |
| `internal/cache` | File-based response cache keyed on *everything* that varies the request (history, composed system prompt, RAG/memory context) — never on API keys. Unrelated to the "memory" packages despite the theme. See `docs/cache.md`. | `cache.go` |

---

## 5. Tools and safety layer

| Package | Purpose | Notable files |
|---|---|---|
| `internal/tools` | The workspace tool engine. `tools.go` (fenced-block protocol + `Runner`, workspace confinement), `native.go` (same tools as OpenAI/Ollama function specs), `native_args.go` (schema-checked native argument decoding: unknown-key rejection, the `file_path`→`path` alias, unambiguous scalar coercion), `registry.go` (single capability catalog + `SafetyClass`), `guardrails.go` (the command classifier — auto vs ask vs deny), `file_edit.go` / ranged read (surgical `edit_file` incl. multi-edit and `dry_run`, ranged `read_file`), `fs_read_tools.go` (`read_multiple_files`, `get_file_info`, `directory_tree`), `fs_write_tools.go` + `rename_noreplace_*.go` (`create_directory`, never-overwriting `move_file`), `sequential_thinking.go` (opt-in bounded in-memory planning log), `search.go` (shell-free glob/grep, glob excludes), `diff.go` (display-only write diffs plus the model-facing unified diff for `dry_run`), `local_context.go` (time, clipboard, env — volatile observations), `web.go` (thin wrapper over `internal/web` plus entity adapters), `entity_details.go` (bounded controller lookup arguments), `personal_apps.go` (explicit personal-app operation routing), `ask_user.go` (control-flow barrier tool), and `tool_search.go` (discovery + ranking). See `docs/tools-architecture.md` and the "Workspace Tool Safety Invariants" in `CLAUDE.md`. | `tools.go`, `guardrails.go`, `local_context.go`, `native.go`, `native_args.go`, `search.go`, `search_v2.go`, `file_edit.go`, `file_write.go`, `result.go`, `registry.go`, `entity_details.go`, `personal_apps.go`, `tool_search.go` |
| `internal/toolapi` | Read-only HTTP server exposing the *active* tool catalog (name / description / safety / approval / schema) — for external inspection (e.g. an editor), not execution. See `docs/tool-registry.md`. | `server.go` |
| `internal/web` | The actual internet access: DuckDuckGo search (no key) + page fetch with readable-content extraction. `ssrf.go` blocks private / CGNAT / link-local / multicast / etc. ranges. | `web.go`, `fetch.go`, `search.go`, `ssrf.go` |
| `internal/mcp` | Model Context Protocol: config + `Client` interface + `registry.go` (server state tracking) + `stdio.go` (concrete subprocess transport, SIGTERM → SIGKILL reaping, frame-size bounds). Nothing starts a subprocess on its own. See `docs/mcp.md`. | `mcp.go`, `registry.go`, `stdio.go`, `mock.go` |
| `internal/skill` | Skills and Plugins engine: discover `SKILL.md` files, parse YAML front matter, validate, track per-run / per-session activation. Skills are instructions, not code — activating one executes nothing. `manager.go` is the stateful core; `plugin.go` / `discover.go` / `parse.go` support it. See `docs/skills.md`. | `skill.go`, `manager.go`, `discover.go`, `plugin.go`, `parse.go` |
| `internal/personalapps` | The optional Apple Mail / Apple Calendar domain: the closed `personal_apps` operation vocabulary, strict shared decoder for the native and fenced protocols, opaque session handles over host-side resource refs, the user-configured `Scope` (empty allowlist authorizes nothing), half-open interval / DST / free-slot logic, and the immutable prepare-approve-apply plan lifecycle. Adapters (`MailBackend`, `CalendarBackend`, `Mutator`, `Navigator`, `Journal`) are injected interfaces, so nothing here launches an app, starts a helper or requests an OS permission by itself. Wired into `tools`/`tui` as twelve flat native tools and one fenced form per operation; both routes reassemble the same `{"operation","arguments"}` envelope `ParseRequest` requires. Mail has a real darwin adapter (`mail_darwin.go`, `mail_bridge.go`, `mail_mutator.go`) behind a fixed, embedded JXA script over `osascript`; Calendar has a real adapter (`calendar_darwin.go`, `calendar_bridge.go`, `calendar_mutator.go`) behind a separately configured EventKit companion (`native/personal-apps-calendar/`). Every mutation re-reads its target immediately before applying and compares it against a Go-computed fingerprint recorded at last read; a mismatch refuses the item rather than applying to stale state. `mutator.go` dispatches a resolved change to the Mail or Calendar mutator by `Change.Adapter()`. Must never import `tui`, `provider`, `config` or `tools`. | `personalapps.go`, `approvals.go`, `backend.go`, `request.go`, `decode.go`, `changes.go`, `handles.go`, `plan.go`, `policy.go`, `service.go`, `diagnostics.go`, `limits.go`, `mail_bridge.go`, `mail_darwin.go`, `mail_mutator.go`, `calendar_bridge.go`, `calendar_darwin.go`, `calendar_mutator.go`, `mutator.go`, `mutation_ledger*.go`, `platform_*.go`, `*_other.go` |
| `internal/untrusted` | Deterministic structural delimiters wrapped around data a model may read but must not treat as instructions (used by `prompt`, `tools/web`, `mcp_tools`). | `frame.go` |
| `internal/terminaltext` | Strips C0/C1 + CSI/OSC/DCS escape sequences from provider / MCP / RAG / web text *before* it reaches the terminal renderer. One shared policy, deliberately below the TUI. | `sanitize.go` |
| `internal/terminalmath` | Display-only LaTeX-in-Markdown → terminal Unicode expansion (`ExpandMarkdown`), applied between `terminaltext.Sanitize` and Glamour in the TUI when `ui.math.enabled`. Wraps `github.com/doug/termtex`; guards Markdown tables against multi-row expansions; rewrites `\(…\)`/`\[…\]` delimiters and `\binom` into forms termtex draws. Opt-in, off by default. | `render.go`, `normalize.go` |
| `internal/clipboard` | Read images (and text) from the system clipboard via platform CLIs (`pbpaste`, `xclip`, `wl-paste`, PowerShell) — no cgo. | `clipboard.go`, `text.go`, `write.go` |
| `internal/taskgraph` | Validates a bounded fixed DAG of verifiable tasks and schedules it serially. Pure: runs no model, tool or process; `internal/tui/graph_run.go` drives it for `/graph` (ADR 0018). | `spec.go`, `run.go` |
| `internal/isolation` | OS-enforced boundary for one `run_command` execution (Linux bubblewrap only; refuses elsewhere). Imports no llmtui package. | `isolation.go` |
| `internal/procutil` | Subprocess-group management so wrapper commands cannot orphan grandchildren. Unix / Windows split. | `procutil.go`, `proc_unix.go`, `proc_windows.go` |
| `internal/atomicfile` | The one way to replace a file on disk: fresh hidden temp file beside the target, `Chmod` to the caller's mode, `Sync`, then rename + parent-directory fsync (unix) or `MoveFileEx` write-through (Windows); the temp file is removed on every error path. A failed final replace wraps `ErrReplace`, which `cache` and `runtime` use to keep a concurrent writer's complete file. Stdlib-only leaf (plus `x/sys/windows`). Used by `agent`, `memoryindex`, `history`, `rag`, `cache`, `config`, `decision`, `selfupdate` and `runtime`; deliberately *not* by `tools` workspace writes (`os.Root` confinement, hard-link checks) or `entity` (create-only `O_EXCL` spool). | `atomicfile.go`, `replace_unix.go`, `replace_windows.go` |

---

## 6. TUI layer (`internal/tui`)

One Bubble Tea `Model` split across files by concern. This is where most of
the size is (`app.go` ~4000 LOC, several siblings 2000–2200). See
`docs/tui-design.md`.

| File(s) | Concern |
|---|---|
| `app.go` | The `Model` struct, `Update`/`View`, key routing, message dispatch. |
| `pipeline.go` | Request assembly: cache key, prompt composition, RAG/memory injection, debug capture. |
| `turn_runtime.go` | The turn state machine (idle → streaming → approval → tools → results), shared by ordinary chat and `/agent`. |
| `agent_loop.go`, `agent_yield.go` | The `/agent` adapter that drives `internal/agent`: contract, cycle start/abandon, tool receipts and evidence accounting, verification routing, persistence, resume, and the same-episode yield decision. |
| `agent_observer.go` | The single seam between the authoritative agent orchestration and Laya: shadow-only observation state (`agentShadowState`) and the two add-only assists (`agentAssistState`), plus the only helpers the orchestrator calls into them. The shadow/assist implementations live in `agent_decision_shadow.go`, `agent_yield_shadow.go`, `agent_criterion_assessment.go`, `agent_decision_policy.go`. |
| `commands.go`, `commands_local.go`, `commands_memory.go`, `commands_skills.go` | Slash-command handlers, grouped by domain. See `docs/slash-commands.md`. |
| `skills.go`, `tool_search.go`, `tool_registry.go`, `mcp_tools.go` | Model-side wiring into the `skill` / `tools` / `toolapi` / `mcp` engines. |
| `approval_policy.go` | Narrowly-scoped temporary approval grants (per tool / path / content-hash, 15-minute TTL). |
| `activity.go`, `progress.go`, `context_status.go`, `usage.go`, `exitsummary.go` | Live status / diagnostics / usage rendering. `progress.go` is the repeated-call / no-progress ledger (ADR 0002). |
| `selection.go`, `keysmode.go`, `extkeys.go`, `ask_user.go`, `transcript_styles.go` | Input and rendering details: mouse text selection, `/keys` inspector, Shift+Enter decoding. |
| `composer_history.go` | Shell-like `↑`/`↓` recall of submitted prompts and slash commands. Bounded, session-local, in-memory, never persisted; arbitrates against pickers, suggestions, and multiline cursor navigation. |
| `tui/components` | Reusable widgets: `statusbar`, `barchart`, `sparkline`, `heatmap`, `usagepanel`, `status` (spinner), `button`. |
| `tui/styles` | The adaptive light / dark theme (`theme.go`). |

---

## 7. Shared test infrastructure

- `internal/testutil` — hermetic HTTP test helpers shared across packages (`http.go`).

## 8. Outside the Go module

These are not Go packages, so `go list ./...` and the Go gates do not cover them.

- `native/personal-apps-calendar/` — the EventKit Calendar companion. It is installed with `make calendar-helper-install` and driven by `internal/personalapps` (see `docs/personal-apps.md`).
- `macos/setup/` — **LLMTUIGUI**, a SwiftUI macOS setup app (an Xcode project).
  - It edits `~/.config/llmtui/config.yaml` graphically.
  - It runs its own LM Studio / Ollama chat with an agent and tool loop, in Swift. That loop is independent of `internal/agent` and `internal/tools`.
  - It calls the `llmtui` binary as a subprocess. It finds it through `LLMTUI_EXECUTABLE`, then the bundled `Contents/Helpers/llmtui`, then the usual install paths.
  - It is built and tested by `make macos-setup` / `make macos-setup-test` and `.github/workflows/macos-setup.yml`.
  - See `macos/setup/README.md`.
- `macos/setup/LLMTUIiOS/` — **LLMTUIiOS**, a SwiftUI chat app for iOS and iPadOS 18+, in the same Xcode project.
  - It does not read `config.yaml` or call `llmtui`. Providers are stored in the app's preferences, and API keys in the Keychain.
  - It has its own Swift tool loop, web research, memory, on-device attachment extraction (PDFKit, Vision) with document tools and citations, and a chat retention guardrail. None of this shares code with `internal/*`.
  - It is tested with `xcodebuild -scheme LLMTUIiOS … test` on a simulator; CI runs these unit tests on pull requests that touch `macos/**`.
  - See `macos/setup/Documentation/iOS-Architecture.md`.

---

## Cross-check: why the same nouns appear in many folders

There is repetition of *names* but no logic duplication. Each is a layered
pipeline where every layer has one job.

### `skill` — one engine, N thin adapters

| Location | Role |
|---|---|
| `internal/skill/` | The only engine: discovery, parsing, validation, activation state. |
| `internal/app/skills.go` | Two functions: config → `skill.Options`. Exists specifically to stop the TUI and `doctor` from each writing their own translation. |
| `internal/tui/skills.go` | `Model` methods: "is skill-loading available this turn?", render active skills for the prompt composer. |
| `internal/tui/entity_context.go` | Bridges the entity registry to prompt records, tool-result registration, controller-owned detail resolution, agent scope release, and `/entities` diagnostics. |
| `internal/tui/commands_skills.go` | The `/skills` slash command + its pickers / overlays. |
| `internal/tools/*skill*` | The `skill_load` agent tool (model-driven activation) — rides the normal tool loop. |
| `internal/history` (imports `skill`) | Episode records store which skills were active. |

Engine → config adapter → prompt integration → UI → agent tool → audit trail.

`internal/harness` adds a separate experiment-experience store, not another user
memory engine or run store. Nothing retrieves from it during ordinary chat.

### `memory` — five different things that share a word

| Package | What it actually is |
|---|---|
| `internal/memory` | User preference snippets (tiny flat store). |
| `internal/memoryindex` | Facade over `memory` + `rag` + agent-runs + project-facts for retrieval (`/memory search`). |
| `internal/rag` | Workspace file index (BM25-lite). |
| `internal/cache` | Response cache. Only the theme overlaps. |
| `internal/history` | Session / usage / journal persistence. |
| `internal/contextmgr` | Context-window trimming. |

The one that can confuse: `memoryindex` is an aggregator, not a peer store.
Its package doc spells out the layering rule (nothing it aggregates may
import it back).

### `tool_search` — engine vs. UI policy

- `internal/tools/tool_search.go` — the tool implementation + match ranking.
- `internal/tui/tool_search.go` — Model policy: the discovery threshold, when
  to hide tools from the catalog, what to disclose to the model.

### `runtime` / embedded inference — three packages, three reasons

| Package | Why separate |
|---|---|
| `internal/runtime` | Finds / verifies / installs the llama.cpp `.so` / `.dylib` / `.dll` files. Pure Go, no native deps. |
| `internal/provider/embedded` | The `provider.Provider` implementation. Pure Go — native engine hidden behind an interface so the rest builds and tests on any machine. |
| `internal/provider/embedded/llamart` | The only package that touches native code (via `yzma` / `purego`). Isolated so a machine without the libs still compiles everything else. |
| `internal/provider/embedded/mlxrt` | The experimental MLX engine's client: starts and supervises the managed MLX worker process. It contains no native code itself. |
| `internal/selfupdate` | Manages the **llmtui executable** (download/verify/replace from GitHub Releases), not the llama.cpp libraries. Depends on `internal/runtime` only to find a bundled runtime to copy during `self install`. |

Name clash with Go's stdlib `runtime` is handled by aliasing it `goruntime`
where both are needed (e.g. `llamart/vision.go`).

---

## Size hot-spots (not duplication, but worth knowing)

1. `internal/tui` carries most of the complexity: `app.go` (~4000),
   `commands_local.go` (~2000), `agent_loop.go` (~2200),
   `pipeline.go` (~2000). `app.go`'s `Update` switch is the natural next
   extraction target (delegate more to `turn_runtime` / `commands`).
2. `internal/tools/tools.go` (~2000) and `local_context.go` (~800) each mix
   protocol parsing, execution, and validation in one file.
3. `internal/config/config.go` (~1700) is one file for the whole config
   surface — a natural place to split structs from loading logic.

Everything else is appropriately sized and single-purpose. The package
boundaries and upward-import bans are documented in the package doc-comments
themselves.
