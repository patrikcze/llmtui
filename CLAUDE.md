# llmtui

A keyboard-first Go terminal UI and bounded agent runtime for **local** LLMs —
Ollama, LM Studio, vLLM, llama.cpp, any OpenAI-compatible server, or a GGUF run
in-process. Local-first: no telemetry, no network call the user did not
configure. Audience: developers running models on their own machine.

This is a mature 49-package Go codebase (48 internal packages plus the
`cmd/llmtui` entry point), not a scaffold. Read the code before changing it;
refresh the exact inventory with `go list ./...` and see
`docs/architecture/package-map.md` for the maintained map.

## Commands

These are the repository gates; run them against the current revision. Go 1.27.5+
and macOS arm64 are the local reference environment, but timings vary.

```bash
make build                # go build -ldflags … -o llmtui ./cmd/llmtui
make check                # fmt + vet + lint + test-race — run before committing
llmtui harness run tool-use # opt-in fixture simulation; see docs/harness-experiments.md
go test -count=1 ./...    # full suite; duration varies by machine
go vet ./...
gofmt -l .                # must print nothing (CI fails on any output)
golangci-lint run ./...   # config .golangci.yml (schema v2); currently 0 issues
govulncheck ./...         # CI runs this; currently no vulnerabilities
```

Race subset CI actually gates on (faster than `-race ./...`):

```bash
go test -race -count=1 ./internal/agent/... ./internal/agentverify/... \
  ./internal/mcp/... ./internal/provider/... ./internal/tools/... ./internal/tui/...
```

Not runnable in a plain checkout:

- `internal/provider/embedded/llamart` integration tests **skip silently**
  unless `LLMTUI_TEST_GGUF`, `LLMTUI_TEST_CPU` and `YZMA_LIB` are set (see
  `.github/workflows/ci.yml`: `native-integration` on Linux, `macos` on
  macOS). A green `go test ./...` does *not* mean native inference was
  exercised.
- The `internal/isolation` enforcement tests are Linux-only and skip without
  bubblewrap; `LLMTUI_TEST_BWRAP=1` makes that a failure. A green run on macOS
  does not exercise them. CI's `isolation-linux` job does: it checks the
  refusal on Ubuntu's AppArmor-restricted default (`LLMTUI_TEST_BWRAP=refused`),
  then lifts the restriction on the disposable runner and enforces.
- The real Laya MLX tests skip unless `LLMTUI_TEST_LAYA_MLX=1` and all three
  pinned checkpoints plus Python/laya-mlx are installed. Ordinary tests use
  fake workers. See `docs/decision-engine.md` for the offline integration run.

- `make dist-archive` must run on the native target OS/arch — it installs and
  hash-verifies that platform's llama.cpp binaries (the `dist-archive` target).

## Architecture

Consolidated current-state reference: **`docs/architecture/README.md`**. The
full package-by-package map, dependency shape, and the "why do `skill` /
`memory` / `runtime` appear in several folders" cross-check are in
`docs/architecture/package-map.md`. ADRs: `docs/architecture/decisions/`. The
`docs/architecture/v1-*.md` files are the v1.0.0 planning/audit set — their
designs shipped and code comments cite them, but `README.md` is authoritative.
Per-topic docs live in `docs/` — check there before inferring behavior from
source.

Six things that are easy to get wrong:

1. **`internal/runtime` is not Go's `runtime`.** It resolves, hash-verifies and
   installs llama.cpp shared libraries. Where both are needed, stdlib is
   aliased `goruntime` (`internal/runtime/platform.go:8`).
2. **Embedded inference binds llama.cpp without cgo** — `purego`/`yzma`, no
   `import "C"` anywhere. But that is *not* the same as `CGO_ENABLED=0`:
   darwin and android release builds set `CGO_ENABLED=1` because Metal spawns
   native threads that need Go's real cgo runtime; Linux and Windows stay at
   `0` (`Makefile:21`, `docs/architecture/embedded-local-inference.md:316`).
   All native contact is confined to `internal/provider/embedded/llamart` so
   every other package builds and tests with no llama.cpp installed.
3. **Dependencies point one way.** `internal/tui` is the hub (~31 internal
   imports); nothing imports it but `internal/cli`. Lower layers never import
   upward, and some package docs state the ban explicitly
   (`internal/memoryindex/types.go:1-8`). Adding an upward import is a design
   error, not a convenience.
4. **Providers do not own timeouts.** No global `http.Client.Timeout` — a
   stream can take minutes. Connect timeout belongs in
   `internal/app/factory.go`; the inactivity watchdog belongs to the TUI
   (`startRequest` in `internal/tui/pipeline.go`, armed by
   `turnRuntime.beginStream` in `internal/tui/turn_runtime.go`).
5. **The raw user message is never rewritten.** Memory, RAG, skills, summaries
   and model hints are separate labeled sections in `internal/prompt/compose.go`;
   the user's text goes in last, verbatim. See `docs/prompt-composition.md`.
   Native-tool continuations (every provider) repeat their turn's first system
   message byte for byte and put changing controller/reference sections in a
   request-local context message after history, so the prefix stays reusable.
   With `prompt.fresh_runtime_context` (auto = embedded only) a turn's first
   request puts that context message just *before* the raw user message, and
   continuations repeat it there; the raw message still goes last, verbatim.
   This context is not a user submission and is never persisted.
6. **Personal apps are explicit macOS capabilities.** Mail and Calendar stay
   off until separately configured and connected by the person at the
   keyboard. Calendar needs an absolute, explicitly installed EventKit helper
   path; startup and `doctor` must never build, download, launch, or request
   permission from that helper. See `docs/personal-apps.md`.

## Conventions

Each rule below is what the code already does — match it, don't improve on it.

- **Errors**: wrap with `fmt.Errorf("context: %w", err)`
  (`internal/cli/root.go:116`). Most production `fmt.Errorf` calls use `%w`
  (719 of 1,262 on 2026-10-14). No
  `pkg/errors`. Do not panic for normal runtime failures.
- **Logging**: there is none. No `slog`, `log`, `logrus`, or `zap` anywhere in
  non-test code. Diagnostics surface through the TUI, `llmtui doctor`, and
  `--debug`. Do not introduce a logger to "help debugging".
- **Config precedence**: changed flags > `LLMTUI_*` env > YAML > defaults.
  Only flags the user actually set are bound (`f.Changed`,
  `internal/cli/root.go:110-118`) so an unset `--temperature` cannot clobber a
  configured value with `0`. Env prefix constant:
  `internal/config/config.go:18`.
- **File permissions**: config and state files are `0o600`; the config dir is
  `0o755`, private state dirs (history, RAG index) `0o700`. Replace a file
  only with `atomicfile.Write` / `atomicfile.WriteFile`
  (`internal/atomicfile`): fresh temp file in the target dir, `Chmod` to the
  caller's mode, `Sync`, rename + directory fsync (`MoveFileEx` write-through
  on Windows). Don't hand-roll another copy, and never reuse a fixed
  `<path>.tmp`: a leftover one keeps its old mode and concurrent writers
  collide. Exceptions: `internal/tools` workspace writes (confined through
  `os.Root`) and `internal/entity`'s create-only spool. `config init`
  (`WriteDefault`) creates a new
  file directly and refuses to overwrite.
- **Secrets**: never in logs, cache keys, command env, debug output, or
  `config show`. `--api-key`'s own help text warns it is visible in the process
  list and points at `LLMTUI_API_KEY` / `api_key_env`
  (`internal/cli/root.go:53`).
- **Untrusted text** (provider, MCP, web, RAG output) goes through
  `internal/terminaltext.Sanitize` before rendering and
  `internal/untrusted.Frame` before entering a prompt. Both are deliberately
  below the TUI — don't reimplement either locally.
- **Provider contract**: the `Provider` interface in
  `internal/provider/provider.go`. `Chat` returns a
  channel, emits deltas/reasoning, finishes with exactly one `EventDone` or
  `EventError`, closes the channel, and honors context cancellation — after
  cancel no send may block, and the terminal error is best-effort: send it
  with `provider.TryEmit` rather than returning bare. Providers
  holding resources implement `Closer` (same file); callers must
  `CloseProvider` on switch and exit.
- **Cross-platform code**: split by `//go:build` into `*_unix.go` /
  `*_windows.go` / `*_other.go` (`internal/procutil/`, `internal/runtime/`,
  `internal/tools/local_context_disk_*.go`). Tests follow the same suffixes.
- **Tests**: stdlib `testing` only — **no testify**. Table-driven with named
  subtests where it fits (100+ files). `httptest` via `internal/testutil`.
  Deterministic — temp dirs and fakes, not sleeps. Test files sit beside the
  code as `x_test.go` in the same package.
- **Package docs**: every package has one, and several encode contracts
  (import bans, deliberate non-goals). Read it before editing the package;
  update it when the contract changes.
- **Commits**: Conventional Commits scoped to the package —
  `feat(tools):`, `fix(tui):`, `test(web):`, `docs:`. One branch + one PR per
  change (`feat/…`, `fix/…`, `docs/…`). **No AI-attribution trailers**
  (`Co-Authored-By`, `Generated with`) — the history has none, keep it that way.

## Workspace Tool Safety Invariants

`internal/tools` and `internal/mcp` let a model read/write files and run shell
commands. Every one of these came from a confirmed bug (see
`docs/architecture/v1-security-review.md`). Any change touching path
resolution, command classification, or the approval flow must preserve all of
them **and add a regression test for the specific case it touches**:

- Confinement is enforced on the resolved, symlink-evaluated path — never
  checked-and-discarded because the target doesn't exist yet. A not-yet-existing
  file inside a symlinked directory must still resolve through the symlink
  before the boundary check.
- `run_command` confines file-system access exactly like
  `read_file`/`write_file`/`list_dir`. `cmd.Dir` alone does not stop an
  allowlisted read command (`cat`, `grep`, `find`, …) from being handed an
  absolute or `../` path.
- Command classification inspects enough of the line that a "read-only" verdict
  cannot come from a destructive subcommand or flag (an allowlisted read-only
  `git` subcommand must not also cover its mutating forms, e.g. branch deletion
  or remote changes).
- `IsSecretPath` and friends classify the *logical* path — shell quoting,
  escaping, and normalization tricks must not defeat detection.
- A pending tool approval is always what the next keypress resolves. If any
  other input-owning UI state can be open at the same moment, the approval takes
  visible precedence — an unrelated "dismiss" must never silently approve.
- The response cache key covers everything that varies the request (history,
  the fully composed system prompt including tool instructions, RAG/memory
  context) — never a subset that can collide across different requests, and
  never an API key.

## Gotchas

- `go test ./...` passing does not cover native inference or the release
  archive; both are CI-only paths (see Commands).
- `make lint` **silently skips** when `golangci-lint` is absent
  (the `lint` target in `Makefile`). "Lint passed" from `make check` may mean "lint didn't
  run" — call `golangci-lint run ./...` directly if you need certainty.
- `.golangci.yml` excludes `errcheck` on deferred `Close`, `Fprint*`,
  `json.Encoder.Encode`, `os.Remove`. Those unchecked returns are intentional.
- `go.mod` has `replace github.com/jupiterrider/ffi => ./third_party/ffi` to
  keep libffi lazy so non-embedded providers start on Linux without
  `libffi.so.8`. Don't remove it while tidying.
- The Charm imports are `charm.land/{bubbletea,bubbles,lipgloss,glamour}/v2`,
  not `github.com/charmbracelet/*`. Charts are hand-written in
  `internal/tui/components/` — there is no charting dependency.
- `internal/terminalmath` wraps `github.com/doug/termtex` for opt-in
  LaTeX→Unicode math in Markdown answers (`ui.math.enabled`, off by default).
  termtex's only dependency is `github.com/yuin/goldmark v1.8.2`, the exact
  version `glamour/v2` already pins — don't let a tidy bump that.
- `Update` must never block; long work returns a `tea.Cmd`.
- `/agent` orchestration lives in `internal/tui/agent_loop.go` (+
  `agent_yield.go`); `internal/agent` is the pure state machine it drives.
  Laya's shadow observations and add-only assists reach that orchestration
  only through `internal/tui/agent_observer.go` — never wire a Laya call into
  the authoritative flow directly, and never let one skip or decide a
  verification.
- Optional subsystems (tools, web, RAG, MCP, memory, agent) are **off by
  default** and a broken/disabled one must not block normal chat startup.
  The bounded entity runtime is enabled by default but remains inert unless
  tools are active; it is transient and must not block normal chat startup.
- Harness experiments (`internal/harness`) run only through explicit CLI commands.
  Probes are restricted fixture simulations, not live workspace/model evaluations.
  Adoption is private state; only `chat --experimental-harness` supplies catalog
  advice during `/agent`. No normal startup state I/O, tool authority, verifier
  changes or ordinary-chat prompt changes. See `docs/harness-experiments.md`.
- Laya MLX runs only through explicit decision runtime/predict commands or an
  explicitly constructed decision loader. Python imports and model loading
  never run during normal chat startup. See `docs/decision-engine.md`.
- `self update` accepts only releases signed with a key in `releaseKeys`
  (`internal/selfupdate/signature.go`). Changing that list changes who can
  update every installation: ask first. `internal/selfupdate/relsign` is the
  maintainer's key and signing tool and is never shipped.
- Declaring an MCP server starts nothing; only an explicit connect launches a
  subprocess.
- `internal/tui/app.go` (~4000 LOC), `commands_local.go` (~2000),
  `agent_loop.go` (~2200), `pipeline.go` (~2000), `internal/tools/tools.go` (~2000) and
  `internal/config/config.go` (~1700) are
  known size hot-spots. Add to them reluctantly; extraction targets are listed
  at the end of `docs/architecture/package-map.md`.

## Apple apps (`macos/setup`)

`macos/setup/LLMTUIGUI.xcodeproj` is a SwiftUI Xcode project, not Go, with
two apps. See `macos/setup/README.md`.

- **LLMTUIGUI** (macOS): edits `~/.config/llmtui/config.yaml` graphically,
  and has its own Swift chat, agent and tool loop for LM Studio / Ollama.
  Shipped as a zip on every `v*` tag.
- **LLMTUIiOS** (iOS/iPadOS 18+): a standalone chat app that does not read
  `config.yaml`. It has its own providers, a bounded tool loop and an optional
  plan/act/verify agent loop (`AgentLoop.swift`), opt-in experimental task
  graphs (`TaskGraph*.swift`, `MobileAppModel+TaskGraph.swift`), web research,
  memory, PDF/text/OCR attachments with validated citations, per-chat remote
  MCP tooling with mandatory call approval, and a chat retention guardrail. Not part of any release; don't cut a release tag for
  iOS-only changes. Architecture: `macos/setup/Documentation/iOS-Architecture.md`.

- **Gates:**
  - macOS app: `make macos-setup-test` (unit tests, Swift Testing) and
    `make macos-setup` (Release build plus an ad-hoc signed zip in `dist/`).
  - iOS app: `xcodebuild … -scheme LLMTUIiOS -destination 'platform=iOS
    Simulator,name=<iPhone>' CODE_SIGNING_ALLOWED=NO test` (no Makefile
    target).
  - Neither `make check` nor `go test ./...` touches them.
    On pull requests that touch `macos/**`,
    `.github/workflows/macos-setup.yml` runs the macOS tests and the iOS
    unit tests (`LLMTUIiOSTests` on a simulator). It does not run the UI-test
    target or device builds.
- **Xcode location:** `xcode-select` may point at the Command Line Tools. The
  targets and `scripts/package-app.sh` default `DEVELOPER_DIR` to
  `/Applications/Xcode.app`. For a raw `xcodebuild`, set it yourself.
- **Source folders:** they are Xcode synchronized folders. A file added under
  `LLMTUIGUI/`, `LLMTUIGUITests/`, `LLMTUIiOS/`, `LLMTUIiOSTests/` or
  `LLMTUIiOSUITests/` joins its target with no `project.pbxproj` edit.
- **Signing:** never commit a signing identity. `DEVELOPMENT_TEAM` comes only
  from the git-ignored `Config/Signing.local.xcconfig`. CI fails if
  `project.pbxproj` sets a team, or if `xcuserdata` or the local xcconfig is
  tracked (`make macos-setup-guard` runs the same check locally). Xcode
  sometimes writes the team into `project.pbxproj` on its own; strip those
  lines and never commit them. Release builds are ad-hoc signed (no Apple Developer account) and
  not notarized.
- **Bundle IDs:** keep `com.patriknakladalpersonalteam.LLMTUIGUI` (changing
  it resets users' macOS privacy grants for Automation and Calendars) and
  `com.patriknakladalpersonalteam.LLMTUIiOS` (it is also the Keychain service
  prefix for stored provider API keys).
- **Embedded llmtui:** the bundled copy lives at `Contents/Helpers/llmtui`.
  The llama.cpp runtime is deliberately not bundled.
- **Versioning:** the app's version is the llmtui version it is packaged with.
- **Safety scope:** the Workspace Tool Safety Invariants above cover the Go
  `internal/tools` / `internal/mcp`. The Swift tool loops are separate
  implementations that have not been audited against them. Do not assume
  parity, and audit them before widening what their tools can do.
- **iOS invariants** (keep them, and add a test when you touch one):
  - Attachment text never goes into the prompt; only the `document_*` tools
    return it, after a per-chat, per-provider consent.
  - Once a reply has read attachment text, web and memory tools always ask.
  - A citation becomes a link only if a document tool returned that passage
    in the same reply.
  - Images in replies that read web, attachment or MCP content load only after a
    tap.
  - MCP connections are explicit and per-chat; every external call asks, and
    server/credential/schema changes revoke the offered binding. Foregrounding
    never replays an interrupted external call.
  - Chat retention never touches pinned, open, generating or queued chats,
    and confirms settings changes that would act immediately.
  - Task graphs: every plan is reviewed and approved by digest; approval is
    bound to the chat's environment and approves no tool call. A step runs
    only through the shared tool loop with its own tools, and its whole tool
    batch is checked before any call runs. Write and external steps are
    never retried or replayed, and step results are never persisted.

## Out of scope — ask first

- `third_party/ffi/` — vendored upstream, plus the `go.mod` replace above.
- `internal/runtime/pin.json` and the embedded trusted digests — changing a pin
  changes what binaries users download and verify against.
- `LICENSE`, `THIRD_PARTY_NOTICES.md`, `licenses/` staging in the Makefile.
- `.github/workflows/` and the `dist-*` Makefile targets (release surface).
- Removing or loosening any guardrail, approval prompt, or SSRF check.
- Adding a dependency, or running `go mod tidy` as a drive-by.
- Adding a tool that deletes files.

If the repo is inconsistent on something not listed here, say so and ask —
do not pick a winner and call it the convention.
