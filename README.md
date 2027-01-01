# llmtui

[![CI](https://github.com/patrikcze/llmtui/actions/workflows/ci.yml/badge.svg)](https://github.com/patrikcze/llmtui/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/patrikcze/llmtui)](https://github.com/patrikcze/llmtui/releases/latest)
[![macOS setup app](https://github.com/patrikcze/llmtui/actions/workflows/macos-setup.yml/badge.svg)](https://github.com/patrikcze/llmtui/actions/workflows/macos-setup.yml)

A fast, keyboard-first terminal UI and bounded agent runtime for **local LLMs** —
Ollama, LM Studio, vLLM, llama.cpp, Unsloth, embedded GGUF, or a configured
OpenAI-compatible endpoint.

```text
┃ Explain goroutines in one paragraph.

thought
Compare scheduling, stacks, and communication…

Goroutines are lightweight threads managed by the Go runtime…

╭──────────────────────────────────────────────────────────────╮
│ ▁▂▃▅▇█▅▃  usage  prompt 412 · reply 887 · total 1299         │
╰──────────────────────────────────────────────────────────────╯
╭──────────────────────────────────────────────────────────────╮
│ ┃ Ask anything… (Enter to send, Ctrl+C to quit)              │
╰──────────────────────────────────────────────────────────────╯
● online │ provider ollama │ model qwen3 │ session 1299 tok │ speed 42.3 tok/s
enter send · ctrl+l clear · ctrl+c quit
```

Local-first: no telemetry. Requests go to configured inference providers;
optional web tools, MCP integrations, self-update and runtime installation can
make network requests. Configured credentials are redacted from diagnostics;
prefer environment-variable references and avoid `--api-key` in process arguments.
See [security and privacy](docs/security.md).

Human prompts are marked by a heavy blue left rail. Answers use the normal
foreground color, while captured reasoning is muted gray and can be expanded
or collapsed with `/thoughts show|hide`. `/think on|off|auto` separately
controls what the model backend is asked to produce. Reasoning is kept in
memory for the current UI and is never saved in history, cached, or sent back
as answer context.

llmtui can also run a local GGUF directly in-process through llama.cpp—no
separate model server required. See [Embedded GGUF inference](docs/embedded.md).

For longer tasks, optional `/agent on` mode performs bounded executor cycles,
fresh-context verification, concise recoverable run memory, and deterministic
stop checks. It is disabled by default and never enables tools or bypasses
approvals. See [Bounded verified agent loop](docs/agent-loop.md).

Experimental `/graph` mode coordinates bounded, reviewed task DAGs over that
same kernel. Graph nodes execute serially, with scoped tools, dependency
checks, verification and conservative checkpoint recovery. The iOS app has a
separate, experimental Swift implementation of the same contracts. See
[Task graphs](docs/task-graphs.md).

An optional read-only [HTTP tool registry](docs/tool-registry.md) lets local
or remote agent hosts discover a read-only mirror of the exact native tool
schemas llmtui sends directly with each model request, including tools learned
from connected MCP servers. Model providers do not need to query the endpoint.

## How it works

Answers render as Markdown: headings, tables, lists, quotes and
syntax-highlighted code. With `/math on` (or `ui.math.enabled: true`), LaTeX
written as `$…$`, `$$…$$`, `\(…\)` or `\[…\]` is drawn as terminal Unicode. Both screenshots
below are real answers from `google/gemma-4-e2b` in LM Studio.

| Markdown answers | LaTeX math (`/math on`) |
| --- | --- |
| ![A Markdown answer with a table, a list, a quote and a Go code block](images/llmtui-markdown.png) | ![Formulas drawn as terminal Unicode: a fraction, a square root and an integral](images/llmtui-math.png) |

The iOS app, LLMTUIiOS ([`macos/setup`](macos/setup/README.md)), has an
experimental Graph mode. These screenshots show one real run in the iOS
Simulator, against `AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF:IQ2_XXS`
served by a local llama.cpp router (reasoning off, no tools).

| 1. Review the plan | 2. Steps run one at a time |
| --- | --- |
| ![The task graph review panel: the goal, the first step and its objective, with Cancel and Approve and Run](images/llmtuiios-graph-review.png) | ![The running task graph card: the first step verifying, two steps pending, with live usage](images/llmtuiios-graph-running.png) |
| One tool-free request proposes the steps. Nothing runs until you approve. | Each step is an agent run checked against its own criteria. The card shows the dependency diagram, requests, tokens and elapsed time. |
| **3. Every step verified** | **4. The answer stays a normal message** |
| ![The finished card: 3 of 3 steps verified, 7 of 32 model requests, 16,403 tokens](images/llmtuiios-graph-verified.png) | ![The final recommendation rendered as Markdown with a heading, bold text and a numbered list](images/llmtuiios-graph-answer.png) |
| The card ends "Complete" with all three steps verified: 7 model requests, 16,403 tokens, no tool calls. | The synthesis step's answer is shown under the card as an ordinary Markdown reply. |

The same app in dark mode, with the chat from the run above:

| Chats | Verified graph card | Markdown answer |
| --- | --- | --- |
| ![The Chats list with one chat, its preview and its provider](images/llmtuiios-dark-chats.png) | ![The finished task graph card in dark mode: 3 of 3 steps verified](images/llmtuiios-dark-verified.png) | ![The final recommendation rendered as Markdown in dark mode](images/llmtuiios-dark-answer.png) |
| Chats, newest first. Each chat keeps its own provider. | The step diagram, usage against the graph's limits, and the result. | Headings, bold text and numbered lists render natively. |
| **Provider** | **Settings** | **More settings** |
| ![The provider editor: type OpenAI-compatible, a LAN base URL, an optional API key and the models the server listed](images/llmtuiios-dark-provider.png) | ![Settings: appearance (System, Light, Dark), tool approval, MCP servers, agent passes and Task Graphs](images/llmtuiios-dark-settings.png) | ![Settings: agent passes, Task Graphs, chat retention and memory](images/llmtuiios-dark-settings2.png) |
| Ollama, LM Studio or any OpenAI-compatible server. Discover Models asks the server what it has; API keys stay in the Keychain. | Appearance, tool approval, MCP servers, the agent's pass limit and the Task Graphs switch. | Chat retention (archive or delete after a period) and memory shared by all chats. |

### Three execution modes

llmtui is a local-first terminal assistant and bounded agent runtime. It uses
one provider interface, prompt composer, tool harness and verified agent kernel.
The model proposes text or tool calls; the llmtui controller decides what may
execute. A tool call is not permission.

| Mode | Entry point | Execution and completion |
| --- | --- | --- |
| Chat | Ordinary message (`/agent off`) | One conversation turn, optionally with bounded tool rounds; no agent verdict |
| Verified agent | `/agent on`, then a task | Pinned criteria, bounded executor cycles, evidence checks and deterministic stop decisions |
| Task graph (experimental; terminal, and the iOS app) | `/graph on`, `/graph plan <task>`, `/graph approve <digest>` | A reviewed DAG of serially scheduled verified agent runs; independent siblings can continue when another node fails |

### 1. Chat and tool round trip

```mermaid
flowchart TD
    USER(["User prompt"]):::control --> COMPOSE("Prompt composer<br/>System, history and optional context"):::control
    COMPOSE --> MODEL("Configured provider and model<br/>Local server, compatible endpoint or embedded GGUF"):::model
    MODEL --> RESPONSE{"Controller receives<br/>text or tool requests"}:::decision
    RESPONSE -->|Final text| ANSWER(["Answer and usage"]):::good
    RESPONSE -->|Tool calls| CHECK("Normalize and validate<br/>Tool scope, budgets and policy"):::control
    CHECK --> APPROVE{"Allowed under<br/>approval policy?"}:::decision
    APPROVE -->|Allowed| EXECUTE("Execute permitted tools<br/>Built-in tools, web or connected MCP"):::effect
    APPROVE -->|Denied or invalid| ERROR("Correlated refusal or error"):::warn
    EXECUTE --> EVIDENCE("Bounded, correlated results<br/>Receipts, coverage and untrusted data"):::control
    ERROR --> EVIDENCE
    EVIDENCE -->|Another permitted round| COMPOSE
    EVIDENCE -->|Limit, cancel or stop| STOP(["Partial result or explicit stop"]):::warn
    classDef control fill:#EAF3FA,stroke:#3679A9,color:#193D59,stroke-width:1.6px
    classDef model fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef decision fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef effect fill:#E5F3EE,stroke:#287E6A,color:#195447,stroke-width:1.6px
    classDef good fill:#E5F3EE,stroke:#287E6A,color:#195447,stroke-width:1.6px
    classDef warn fill:#FFF2DE,stroke:#B7792B,color:#754A17,stroke-width:1.6px
```

The composer preserves the user's request and adds bounded, configured context,
such as memory, RAG, skills and tool schemas. The provider may use Ollama's native
API, the OpenAI-compatible API, or in-process GGUF inference. Native function
calls and the fenced fallback converge on the same controller. Tool results are
correlated and bounded; displayed output, retained evidence and model-visible
coverage are not necessarily identical. Eligible independent read/web calls
may overlap; writes, commands, MCP and personal-app effects are exclusive within
the controller. A tool-round limit, cancellation or error can stop execution.

The chat tool loop applies guardrails and approvals. **By default, shell commands
are not OS-sandboxed.** See the security section below and
[tool architecture](docs/tools-architecture.md).

### 2. Bounded verified agent loop

```mermaid
flowchart TD
    START(["Start or resume verified run"]):::control --> CONTRACT("Establish and pin criteria<br/>Tool-free contract, or approved graph criteria"):::model
    CONTRACT -->|Missing required information| INPUT(["Needs user input"]):::warn
    CONTRACT -->|Criteria established| CONTEXT("Compose bounded objective<br/>Context, criteria and run memory"):::control
    CONTEXT --> EXECUTOR("Executor episode<br/>Reuse the chat and tool loop"):::control
    EXECUTOR --> YIELD{"Yield policy<br/>More actionable work?"}:::decision
    YIELD -->|Permitted continuation| EXECUTOR
    YIELD -->|Ready to check| CHECK("Controller evidence checks<br/>Coverage, receipts and criteria"):::control
    CHECK --> ROUTE{"Verification route<br/>Mode and available evidence"}:::decision
    ROUTE -->|Semantic check required| VERIFIER("Fresh-context verifier<br/>Tool-free, bounded evidence"):::model
    ROUTE -->|Policy permits synthetic outcome| MEMORY("Record bounded cycle outcome"):::control
    VERIFIER --> MEMORY
    MEMORY --> DECIDE{"Deterministic stop policy<br/>Budgets, evidence and verdict"}:::decision
    DECIDE -->|Continue or retry| CONTEXT
    DECIDE -->|Done| DONE(["Completed with recorded status"]):::good
    DECIDE -->|Stop or pause| STOP(["Failure, input, limit or other stop"]):::warn
    EXECUTOR -->|Cancel, error or limit| STOP
    VERIFIER -->|Unavailable or limit| STOP
    classDef control fill:#EAF3FA,stroke:#3679A9,color:#193D59,stroke-width:1.6px
    classDef model fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef decision fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef good fill:#E5F3EE,stroke:#287E6A,color:#195447,stroke-width:1.6px
    classDef warn fill:#FFF2DE,stroke:#B7792B,color:#754A17,stroke-width:1.6px
```

Agent mode is off by default. It reuses the same tool authorization rules;
activating it grants no new permission. Criteria are pinned for the run, and
one cycle can include several executor requests and tool rounds. Yield
continuations within a cycle are distinct from a new cycle. The verification
route depends on the configured mode and available mechanical evidence; a
semantic verifier is a separate, tool-free request with bounded evidence, not
an unrestricted second agent. The controller applies stop policy and budgets.

A semantic verdict is **not a proof of arbitrary numerical or factual accuracy**.
Deterministic graph assertions for structured numerical results are a
[proposal, not an implemented feature](docs/architecture/deterministic-graph-assertions.md).
Ordinary response caching is bypassed for verified agent work; provider-level
prompt/KV reuse is a separate mechanism.

See [bounded verified agent loop](docs/agent-loop.md) and
[agent evaluation](docs/agent-evaluation.md).

### 3. Task graph orchestration — serial scheduling

```mermaid
flowchart TD
    PLAN("Plan and approve digest<br/>Bounded DAG, scoped tools, pinned criteria"):::model
    PLAN --> A("A / Read code<br/>Verified read node"):::read
    PLAN --> B("B / Read tests<br/>Independent verified read node"):::read
    A --> GATE{"Both required nodes accepted?<br/>Required evidence still current?"}:::decision
    B --> GATE
    GATE -->|Yes| C("C / Synthesize<br/>Declared, untrusted-framed inputs A and B"):::model
    GATE -->|Stale and retry eligible| RETRY("Invalidate affected read result<br/>Retry within attempts and budgets"):::warn
    RETRY -.->|Affected node only| A
    RETRY -.->|Affected node only| B
    GATE -->|Missing, failed or stale without retry| BLOCK(["Block dependent nodes"]):::warn
    C -->|Accepted output| D("D / Write report<br/>Separate tool approval under policy"):::effect
    C -->|Not accepted| BLOCK
    D -->|Verified and accepted| COMPLETE(["Required nodes succeeded"]):::good
    D -->|Interrupted mutation| RECONCILE(["Reconcile manually — no automatic replay"]):::warn
    classDef read fill:#EAF3FA,stroke:#3679A9,color:#193D59,stroke-width:1.6px
    classDef model fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef decision fill:#F0EAF8,stroke:#7953A6,color:#442D66,stroke-width:1.6px
    classDef effect fill:#E5F3EE,stroke:#287E6A,color:#195447,stroke-width:1.6px
    classDef good fill:#E5F3EE,stroke:#287E6A,color:#195447,stroke-width:1.6px
    classDef warn fill:#FFF2DE,stroke:#B7792B,color:#754A17,stroke-width:1.6px
```

The branches above express **dependencies, not simultaneous execution**. In the
current implementation, ready graph nodes run one at a time; the example is
scheduled A, B, C, D when all succeed. Each node reuses the verified agent
kernel. Tool-batch concurrency and provider inference slots do not imply
parallel graph workers.

In v1.0.60, criteria are mandatory unless explicitly declared conditional in
the approved plan. A mandatory criterion cannot pass as not applicable.
`required_reads` can require complete, delivered coverage of a source file
from one file version; a missing source cannot be replaced with invented data
or a diagnostic message. These are approved-plan fields, not a guarantee that
every model-generated plan includes every necessary read. Review the plan before
approval. Graph acceptance may reject an agent run even when its run card
says done; `/graph status` reports the graph decision and evidence.

Declared predecessor outputs are bounded ephemeral text, framed as untrusted
data. Whole-file observations tracked by built-in file tools are rechecked between
nodes when their results are needed. Eligible stale reads may be retried; failed dependencies
block their consumers, but independent siblings can continue. This is not a
transactional snapshot or universal freshness guarantee for all tools.

With `graph.persist: true` and `privacy.store_prompts: true`, checkpoints are
written before node launch and record plans, state and result digests, not
artifact bodies. `/graph resume [id]`
requires fresh approval and can reconstruct eligible read-only work. An
interrupted mutating node is not automatically replayed; reconcile the actual
workspace and operation journal. Recovery is conservative, not an exactly-once
transaction guarantee. Mutating tool calls still obey their own approval policy.

```text
/graph on
/graph plan Review this repository and its tests, then summarize the findings
/graph approve <digest>
/graph status
```

See [task graphs](docs/task-graphs.md),
[provider capabilities](docs/architecture/provider-capability-matrix.md), and
[security and privacy](docs/security.md).

For historical context only: [animated v1.0.38 architecture walkthrough](images/llmtui-modern.gif)
(3m 40s, approximately 13.5 MB). It does not describe the current graph engine.

## Install

Requires Go 1.27.5+ (includes the `crypto/x509` fix for GO-2026-6809, the `net/http` fix for GO-2026-6859 and the HTTP/2 fix for GO-2026-7052).

```bash
git clone https://github.com/patrikcze/llmtui.git
cd llmtui
go build -o llmtui ./cmd/llmtui
```

Or download a release archive from
[GitHub Releases](https://github.com/patrikcze/llmtui/releases), unpack it, and
let llmtui install and update itself:

```bash
./llmtui self install            # ~/.local/bin/llmtui + ~/.local/lib/llmtui/runtime
./llmtui self install --system   # /usr/local/bin/llmtui  (run from an elevated shell)
llmtui self check                # is a newer release available?
llmtui self update               # download, verify signature + SHA-256, replace in place
```

`self update` only ever installs official GitHub Releases of
`patrikcze/llmtui`. The release's `checksums.txt` must be signed with llmtui's
release key, and the platform archive is verified against it **before** it is
unpacked, extraction is confined to a private
staging directory, and the working binary is replaced only after the new one
has been downloaded, verified, extracted and validated — a failure at any step
leaves the current installation untouched. The binary and its bundled
llama.cpp runtime are always updated together. Supported platforms: darwin
(amd64/arm64), linux (amd64/arm64), windows (amd64). Development/source builds
cannot be ordered against releases — `self check` says so and `self install`
still works. See [docs/self-management.md](docs/self-management.md).

## Quick start

If no backend is running, `llmtui` automatically falls back to a built-in
**offline demo provider**, so you can try the UI immediately:

```bash
./llmtui
```

Bare `llmtui` starts the chat; `llmtui chat` remains available as the explicit form.
`llmtui chat 'How to count to 3?'` opens the chat and sends that prompt as the
first message once the provider answers its startup health check (if it does not,
the prompt stays unsent in the composer).

### With Ollama

```bash
ollama serve                # if not already running
ollama pull qwen3
./llmtui chat --provider ollama --model qwen3
```

### With LM Studio

Start LM Studio's local server (default `http://localhost:1234/v1`), then:

```bash
./llmtui chat --provider lmstudio --model <loaded-model-id>
```

### With an embedded GGUF

```bash
./llmtui runtime install
./llmtui chat --provider embedded --model "$HOME/models/model.gguf"
```

Official release archives already include the pinned runtime, so the install
command is needed only for bare binaries and source builds. It is the only
runtime command that uses the network: it downloads the exact platform asset,
verifies its size and SHA-256 before extraction, trims it to the trusted file
set, and installs it atomically. `llmtui runtime list|verify|uninstall` inspect
or remove that managed installation. Linux amd64/arm64 and Windows amd64 can
install the pinned Vulkan variant with `llmtui runtime install --backend
vulkan`.

### Apple Mail and Calendar (macOS)

Mail and Calendar are opt-in personal-data integrations. From a source
checkout, install the Calendar companion, request Full Calendar Access, and
print the identifiers required for a narrow allowlist with:

```bash
make calendar-helper-setup
```

The helper is built and installed under `~/Library/Application Support/llmtui`,
not in the project directory. Configure its printed executable path and the
calendar IDs, then explicitly connect it in chat. See
[Apple Mail and Calendar](docs/personal-apps.md) for the configuration and
approval flow.

On macOS, the **LLMTUIGUI** setup app gives you a graphical editor for the same
`config.yaml`. It is aimed mainly at Personal Apps, but it also covers
providers, profiles, tools and the agent. Each release attaches
`LLMTUIGUI-<version>-macos-arm64.zip` with the matching llmtui embedded. The
app is ad-hoc signed, not notarized, so open it the first time with
right-click → **Open**. The source is in [`macos/setup`](macos/setup/README.md).

The same Xcode project also contains **LLMTUIiOS**, a chat app for iPhone and
iPad. It talks to LM Studio, Ollama or an OpenAI-compatible server on your
network, with its own providers (it does not read `config.yaml`). It
supports:
- multiple chats;
- web research, memory and local context tools;
- PDF, text and screenshot attachments with on-device extraction and
  tappable citations;
- Mermaid PNG export;
- a chat retention setting.

It is not part of releases; run it from Xcode. See
[`macos/setup/README.md`](macos/setup/README.md#llmtuiios--ios-chat-app).

Release archives also include starter skills and plugins under
`examples/skills` and `examples/plugins`. They remain inert by default: add
those directories to `skills.paths` / `plugins.paths`, or copy individual
packages into your normal llmtui config directories, then activate a skill or
enable a plugin explicitly. See [Skills and plugins](docs/skills.md).

For the embedded provider, inference stays inside the llmtui process. Linux requires the system
`libffi.so.8` (`libffi8` package); if it is absent, embedded inference reports
an error while Ollama, LM Studio, and OpenAI-compatible providers keep working.
Add a matching `mmproj_path` to the embedded provider to enable PNG/JPEG
vision; recognized embedded models also use native structured tools and
`/think on|off|auto`. See [docs/embedded.md](docs/embedded.md) for a Gemma 4
example, CPU/Metal choices, image limits, security notes, and troubleshooting.

`runtime install` ships a CPU runtime (plus an optional pinned Vulkan pack on
Linux amd64/arm64 and Windows amd64). Running the embedded provider on **NVIDIA CUDA**
needs a self-built llama.cpp runtime; the full procedure — VMware ESXi GPU
passthrough, the NVIDIA driver, building the pinned revision, and multi-GPU
notes — is in [docs/embedded-cuda-linux.md](docs/embedded-cuda-linux.md),
based on a validated Rocky Linux / NVIDIA A16 deployment.

### With any OpenAI-compatible server (vLLM, llama.cpp, Unsloth, …)

```bash
./llmtui chat --provider openai_compatible --base-url http://localhost:8000/v1 --model <model-id>
```

### On Android (Termux)

```bash
pkg install golang clang git
git clone https://github.com/patrikcze/llmtui.git
cd llmtui
go build -o llmtui ./cmd/llmtui
./llmtui chat --provider ollama --base-url http://<host-on-your-network>:11434 --model qwen3
```

Network providers (Ollama, LM Studio, any OpenAI-compatible endpoint) work
normally; the embedded provider is unavailable on Android (no upstream
llama.cpp release). See [docs/android.md](docs/android.md).

## Configuration

```bash
./llmtui config init    # write a starter config
./llmtui config path    # show where it lives
./llmtui config show    # print effective merged config (secrets redacted)
./llmtui config validate # report a missing default provider, bad values, unknown keys
./llmtui config schema   # every key with type, default and accepted values (JSON)
```

Config lives at `~/.config/llmtui/config.yaml` (macOS/Linux) or
`%APPDATA%\llmtui\config.yaml` (Windows). The generated starter contains no
credentials or machine-specific paths, leaves tools/web/MCP/RAG/agent mode
disabled, uses `approve: ask`, and refuses to overwrite an existing file.
Precedence, highest first:

1. CLI flags (`--provider`, `--model`, `--base-url`, `--api-key`, …)
2. Environment variables (`LLMTUI_PROVIDER`, `LLMTUI_MODEL`, `LLMTUI_BASE_URL`, `LLMTUI_API_KEY`, …)
3. YAML config file
4. Built-in defaults

Keep secrets out of YAML by referencing an environment variable:

```yaml
providers:
  lmstudio:
    type: openai_compatible
    base_url: http://localhost:1234/v1
    api_key: "" # local LM Studio normally needs no key

  openai_compatible:
    type: openai_compatible
    base_url: http://localhost:8080/v1
    api_key_env: LLMTUI_API_KEY
    api_key: ""

chat:
  stream: true
  max_tokens: 4096
  reasoning: auto # omit enable_thinking unless /think overrides it

ui:
  show_reasoning: true # /thoughts hide changes this for the current session
  math:
    enabled: false # render $…$, $$…$$, \(…\), \[…\] LaTeX as terminal Unicode (opt-in; /math on)

tools:
  enabled: false
  approve: ask
```

The full reference for every section lives in
[docs/configuration.md](docs/configuration.md).

## Commands

| Command | Description |
| --- | --- |
| `llmtui` | Start an interactive full-screen chat |
| `llmtui chat [prompt]` | Interactive full-screen chat, optionally sending `prompt` first (`--resume <name>` / `--continue` to resume a saved session) |
| `llmtui models` | List models on the active provider |
| `llmtui providers` | List configured providers and their status |
| `llmtui provider switch <name>` | Persist a provider as the default for future sessions |
| `llmtui config init / show / path / schema / validate` | Manage configuration |
| `llmtui doctor` | Diagnose config and backend connectivity |
| `llmtui history` | List saved chat sessions |
| `llmtui stats` | All-time token usage per day with sparkline |
| `llmtui version` | Version info |
| `llmtui self check` | Check GitHub Releases for a newer llmtui (read-only) |
| `llmtui self update` | Download, verify (signature, SHA-256) and install the latest release |
| `llmtui self install [--system]` | Install the running binary into a managed location |
| `llmtui self path` | Show which llmtui executable is running (offline) |

## Keyboard shortcuts

| Key | Action |
| --- | --- |
| `Enter` | Send message |
| `↑` / `↓` | On an empty composer, recall previously submitted prompts and slash commands (shell-style); otherwise move the cursor between input lines. Session-local, not persisted |
| `Shift+Enter` | Insert a newline — works out of the box in iTerm2, VS Code, WezTerm, Ghostty, Alacritty (see note below) |
| `\` + `Enter` | Insert a newline — trailing backslash continues the line, works in **every** terminal |
| `Ctrl+J` | Insert a newline (also works everywhere) |
| `Ctrl+S` | Save the session to the history directory |
| `Ctrl+Y` | Copy the last assistant reply to the clipboard (raw Markdown) |
| `Ctrl+O` | Toggle text-selection mode (releases the mouse so your terminal can select/copy; toggles back to wheel scrolling) |
| `Ctrl+V` | Paste an image from the clipboard (vision models) |
| `Ctrl+X` | Remove the last pasted image |
| `Esc` | Stop the current generation (keeps partial reply), or stop an `/agent` step or verification |
| `F6` | Toggle keyboard transcript navigation: `↑`/`↓`/`PgUp`/`PgDn`/`Home`/`End` then scroll the chat until `F6` or any other key returns them to the composer |
| Mouse wheel | Scroll the chat; outside `F6` mode, `PgUp`/`PgDn` and typing go to the composer and never scroll it |
| `Ctrl+L` | Clear conversation |
| `Ctrl+C` `Ctrl+C` | Quit (press twice within 2 s). The first press stops generation or clears the input; quitting auto-saves the session |

**Shift+Enter note:** legacy terminal input sends the exact same byte for
Enter and Shift+Enter, so historically TUIs couldn't tell them apart. llmtui
enables the `modifyOtherKeys` keyboard protocol at startup, which makes
Shift+Enter (and Ctrl+Enter) report distinctly in terminals that support it:
**iTerm2, VS Code, WezTerm, Ghostty, Alacritty, xterm**. No configuration
needed there.

Two terminals need a different route:

- **macOS Terminal.app** supports no keyboard protocol at all — use
  `\` + `Enter` or `Ctrl+J`, or enable *Settings → Profiles → Keyboard →
  Use Option as Meta key* to make `Option+Enter` work.
- **Kitty** uses only its own protocol — map it yourself:
  `map shift+enter send_text all \x1b[27;2;13~` in `kitty.conf`.

(`Cmd+Enter` can never work: macOS terminals consume Cmd shortcuts
themselves and never forward them to the running program.)

## Slash commands

Type `/` in the chat input to open a live suggestion popup (`↑`/`↓` to
scroll through every command, `Tab` to complete a command or subcommand such
as `/mcp l` → `/mcp list`, `Enter` to run, `Esc` to dismiss):

| Command | Description |
| --- | --- |
| `/help` | Show all keyboard shortcuts and commands (scrollable overlay) |
| `/copy` | Copy the last reply to the clipboard |
| `/clear` | Clear the conversation |
| `/agent [on\|off\|status\|cancel\|resume]` | Opt-in bounded multi-cycle execution with evidence checks and verification |
| `/graph [on\|off\|status\|cancel]` | Opt-in experimental task graphs; inspect or stop the current run |
| `/graph plan <task>` | Propose a bounded, tool-free plan without executing it |
| `/graph approve <digest>` | Approve the reviewed plan (at least eight digest characters); individual tools still follow policy |
| `/graph resume [id]` | Restore a checkpoint for review and fresh approval |
| `/models` | List models on the current provider |
| `/model <id>` | Switch to a different model |
| `/profile list` | Choose and pin a model profile with `↑`/`↓` and `Enter` |
| `/providers` | Providers dialog with status, details, and models |
| `/provider <name>` | Switch provider (adopts its default model) |
| `/stats` | Session + all-time token usage, durations, and tok/s |
| `/usage` | Usage dashboard: tokens-per-day chart, activity heatmap, per-model breakdown, streaks |
| `/save` | Save this session to the history directory |
| `/history` | List saved sessions |
| `/quit` | Save session and exit |

Overlays close with `Esc`, `Enter`, or `q` and scroll with `↑`/`↓`/`PgUp`/`PgDn`.

The full command set is documented in [docs/slash-commands.md](docs/slash-commands.md).
Local-LLM experience helpers:

| Command | Description |
| --- | --- |
| `/cache` | Local response cache for eligible repeated requests; bypassed for verified agent work ([docs](docs/cache.md)) |
| `/profile` | Model profiles tune temperature, context window, prompt style per model family |
| `/prompt preview` | See exactly what will be sent — the raw message is never rewritten ([docs](docs/prompt-composition.md)) |
| `/context` | Inspect context status/preview and safely manage heuristic summaries ([docs](docs/context-management.md)) |
| `/memory` | Opt-in tiered user/project/episode/run memory with budgeted local retrieval ([docs](docs/memory.md)) |
| `/tools` | Opt-in workspace tools — the model can create/read files and run commands in your current directory, with y/n approval |
| `/web` | Opt-in web tools — the model can search the web (DuckDuckGo, no API key) and fetch pages as Markdown; fetches ask per URL |
| `/skills` | Declarative task-instruction packages (SKILL.md) — activate per run or session; tool-capable models can load them via `skill_load` ([docs](docs/skills.md)) |
| `/plugins` | Local declarative packages that contribute skills; inert until explicitly enabled ([docs](docs/skills.md)) |
| `/rag` | Opt-in local workspace retrieval — index files locally and add keyword-matched snippets as labeled reference context; no embeddings (snippets go to your configured model provider) ([docs](docs/rag.md)) |
| `/mcp` | Optional Model Context Protocol servers — declare, inspect, and toggle; off by default ([docs](docs/mcp.md)) |
| `/template` | Reusable conversation templates from the config |
| `/doctor` | Provider, model, and network diagnostics |
| `/keys` | Key inspector — verify what your terminal sends ([docs](docs/keyboard.md)) |
| `/retry` | Retry the last message; transient network errors also retry automatically |
| `/debug last` | Full drawer for the last request: sections, cache status, retries, timings |

## Images (vision models)

Copy an image, then press `Ctrl+V` in chat. The attachment shows as a chip
above the input and is sent with your next message — as OpenAI-style
`image_url` content parts for OpenAI-compatible servers, native base64
`images` for Ollama, or in-memory mtmd bitmaps for an embedded provider with a
matching `mmproj_path`.

Vision capability is detected from the model ID (llava, `*-vision`,
qwen-vl, minicpm-v, gemma3, moondream, …). If your vision model is not
recognized, set:

```yaml
chat:
  force_vision: true
```

Embedded vision does not use that filename heuristic: it is reported
authoritatively when the provider has a configured model/projector pair. It
accepts PNG/JPEG only (up to 8 images, 20 MiB each and 64 MiB total); embedded
images stay in-process and are not persisted in history or the response cache.
Server-backed vision sends attachments to the configured endpoint.

Clipboard backends: macOS `pngpaste` (optional, faster) or built-in
AppleScript; Linux `wl-paste` or `xclip`; Windows PowerShell.

## Workspace and assistant tools

With tools enabled, the model can act on files in the directory you started
`llmtui` from — ask for a script and it lands on disk, not just in the chat:

```text
you: write a backup script and save it as scripts/backup.sh
assistant: (emits a write_file tool block)
⚒ tools: wrote 214 bytes to scripts/backup.sh
assistant: Saved. Run it with: sh scripts/backup.sh
```

Enable per session with `/tools on` (status: `/tools`), or permanently:

```yaml
tools:
  enabled: true
  approve: ask # ask | auto
  native: auto # auto | off — tool-calling protocol (see below)
  max_iterations: 10 # tool rounds per user message
  max_file_kb: 512   # per-file read/write, command output, and MCP result cap
  command_timeout: "30s"
  discovery:
    enabled: true
    threshold: 16
    max_results: 5
```

The core workspace tools are `list_dir`, `read_file`, `glob`, `grep`,
`write_file`, `edit_file`, and `run_command` (one shell command in the
workspace — `sh` on macOS/Linux, `cmd` on Windows, detected automatically),
plus `read_multiple_files`, `get_file_info`, `directory_tree`,
`create_directory`, and `move_file` (see below):

- `read_file` returns a bounded view of a file. Optional 1-based `offset` and
  `limit` select a line range (default 200 lines, hard cap 500). Large files
  can be paged through; a partial or truncated result is not proof of a complete
  read.
- `write_file` creates a file or replaces one whole.
- `edit_file` replaces **one exact, unique** text fragment in an existing file
  (`old_text` → `new_text`). It fails without writing if `old_text` is missing
  or matches more than once, never creates a file, and refuses if the file
  changed since it was read. Use it for small changes instead of regenerating
  the whole file; it shares `write_file`'s guardrails and approval. An `edits`
  list applies several replacements in order, all or nothing, and
  `dry_run: true` returns a unified diff without writing.
- `glob` finds files by pattern; `*config*` is a partial-name search, and
  `case_sensitive: false` and `exclude` globs narrow it.
- `read_multiple_files` reads up to 10 files in one call (a failing file is
  reported inline); `get_file_info` returns size, type, permissions and
  timestamps without reading content; `directory_tree` returns a bounded
  recursive JSON tree.
- `create_directory` is `mkdir -p`; `move_file` moves or renames a file or
  directory and never overwrites an existing destination. Both ask first.
  There is no delete tool.
- `sequential_thinking` (opt-in: `tools.sequential_thinking.enabled: true`)
  lets a model plan with numbered, revisable, branchable thoughts kept in
  memory for the conversation only. It is meant for models without built-in
  reasoning; with a thinking model and `/think on` it mostly duplicates the
  model's own planning and costs a full turn per thought.

Three controller and local-assistant tools are also available:

- `ask_user` pauses the current tool loop for one bounded question, up to four
  choices, or a free-text answer. The answer continues the original tool call;
  it is never approval for another operation.
- `local_context` returns compact JSON for `time`, `system`, `workspace`,
  `processes`, `clipboard`, or workspace-confined `recent_files`. It makes no
  network requests, omits process arguments and identity/environment data,
  filters secret files, and asks before reading text from the clipboard.
  `kind=time` gives the authoritative current local and UTC date, time,
  weekday, timezone abbreviation, and numeric UTC offset — models should call
  it (never guess) for anything that depends on the current or a relative date
  (today, tomorrow, next Monday, deadlines). Time is read from a local clock
  with no network call and no shelling out; set `context.timezone` to an IANA
  name to override the system zone.
- `tool_search` performs deterministic local matching over currently eligible
  MCP tools. It uses no model, embeddings, or network request, reports the
  complete match count even when its returned shortlist is bounded, and grants
  no permission.

These tools work in ordinary `/agent off` chat and in `/agent on`. With
`native: auto` (the default)
they are offered through **standard function calling**: the tool schemas ride
in the request, the model answers with structured `tool_calls`, and results
go back as `role:"tool"` messages — the protocol tool-capable models
(Ollama's `tools` models, LM Studio, vLLM, llama.cpp) are trained on, so
multi-step tasks end naturally with a final answer instead of running into
the round limit. Backends that reject tool declarations can fall back
automatically to a fenced-block prompt protocol; reliable use remains
model-dependent. In ordinary chat, reaching the round limit can prompt you
to grant more rounds or request a final answer. Verified runs and graphs
remain subject to their own budgets, stop policies and cancellation.

**You stay in control**, the same way Claude Code or Codex work:

- While tools are on, a standing banner in the chat shows the exact
  directory the model can act on and the approval mode.
- Tool activity renders compactly, Claude-Code style: one line per action
  (`⚒ Tool: run: ls -la`) and one line per result (`⎿  + 24 lines of output`);
  errors show a concise actionable first line. `/tools output` toggles the
  complete output for inspection. Click an output summary to expand just that
  result, including the executed tool’s full arguments. Collapsing is display
  only; separately, model-visible results are sanitized and bounded by tool,
  context and protocol limits. Coverage and truncation metadata distinguish
  complete from partial delivery.
- **File writes show a diff**, Claude-Code style: `Create(file)` lists the
  new content, `Update(file)` shows added/removed counts and a
  line-numbered `+`/`-` diff against the previous content (green/red, with
  unchanged context elided). Long diffs are capped in compact mode; the
  diff is never sent to the model.
- Reads, listings, typed `glob`/`grep` searches, and provably read-only commands (`ls`, `grep`, `cat`,
  `find`, `git status/log/diff`, … with no shell metacharacters) run
  automatically when policy permits; secret reads and other protected paths
  may require approval or be refused.
- **With `approve: ask`, writes and non-read-only commands require approval** with a
  Claude-Code-style menu — the exact command or file is shown, then
  `Yes` / `Yes, allow these exact actions for 15 minutes` / `No`, picked with
  `↑`/`↓` + `Enter` (or `1`/`2`/`3`; `y`/`a`/`n` still work). `Esc`
  denies — the model is told and continues without the action. Temporary
  grants are scoped to the exact tool and file/command or MCP server/tool;
  `/tools ask` revokes them. Global `approve: auto` and `/tools auto`
  remain available for fully trusted workspaces, but `ask` is recommended.

Safety: tools are **off by default**; file tools are confined to the launch
directory (absolute paths, `..`, and symlink escapes rejected), while
external/secret command path arguments can never auto-run; writes into
`.git/` are blocked (a written git hook would be code execution); command
environments are stripped of secrets (`*_API_KEY`, tokens, passwords, all
`LLMTUI_*` vars); commands are time-limited; file sizes and outputs are
capped; side effects are crash-journaled; and there is no dedicated delete
file tool (an approved command may still delete files it can access). Native
tool-capable models generally interact most reliably; the fenced fallback
requires a model that can follow the protocol.

**Execution isolation.** Built-in workspace file tools enforce their path
boundary, but default `run_command` execution is not an OS sandbox. Opt-in
Linux isolation adds a bubblewrap namespace boundary:

```yaml
tools:
  isolation:
    mode: strict
    bwrap_path: /usr/bin/bwrap
    allow_network: false
```

Strict mode refuses commands if its backend cannot establish isolation,
including on macOS and Windows. It does not silently fall back to ordinary
execution. The workspace remains writable except protected existing paths;
network access is disabled unless explicitly enabled. It is not a sandbox
for MCP or personal apps, does not hide secrets already in the workspace,
and does not impose CPU, RAM or disk quotas. In strict graph mode, MCP tools
are excluded. See [security and privacy](docs/security.md#run_command-isolation).

When the connected catalog stays at or below `tools.discovery.threshold`, all
eligible tools remain visible and `tool_search` is not offered. Above the threshold, core tools stay
visible alongside a compact MCP directory containing server names, tool counts,
and bounded tool names only. This keeps capability awareness in the prompt
without carrying every description and JSON schema. `tool_search` discloses
matching full schemas for the current human task, up to a bounded result count;
the next inference receives each selected schema. Several search calls may be
batched only when every call is `tool_search`; mixed discovery/action batches
are rejected. A new human task clears full schema disclosures but retains the
compact live directory and conversation history. The embedded native provider
can recover once from an exact eligible-but-hidden name by retrying inference
with that schema—it never executes the failed call. Disconnecting a server
removes it immediately. Unknown, fuzzy, disconnected, or guessed names cannot
execute. Raise the global threshold above the total eligible tool count when a
moderate stable catalog should always be visible to a weaker model; this costs
context and does not bypass MCP approval.

## Web tools

`/web on` (or `tools.web.enabled: true`) adds three more tools on top of the
workspace tools, in ordinary chat and `/agent on` alike:

- `web_search` — DuckDuckGo search, **no API key needed**; returns titles,
  URLs, and snippets. Runs automatically (only the model's query leaves
  your machine).
- `web_fetch` — downloads one page, extracts the readable article, and
  hands it to the model as clean Markdown (capped at `max_page_kb`,
  default 128 KB). **Asks for approval per URL** — a fetched URL can leak
  data and fetched pages can carry prompt injection, so you stay in the
  loop.
- `web_research` — answers a question from several sources in one call:
  runs up to three searches concurrently, fuses and de-duplicates the
  results (at most two pages per site), reads the best few pages
  concurrently (default 4, at most 6), and returns numbered notes holding
  only the passages relevant to the question, for the model to cite as
  `[1]`, `[2]`. **Asks for approval once per request** (the approval line
  shows the question and every query). Same SSRF guard and size caps as
  `web_fetch`; it is the Go port of the iOS app's `web_research`.

```yaml
tools:
  web:
    enabled: false    # off by default — llmtui stays local-first
    max_results: 5
    max_page_kb: 128
    timeout: "20s"
```

Requests to private and local addresses (localhost, 10.x, 192.168.x,
link-local, …) are blocked by design, including via redirects and DNS
tricks, so a hostile page cannot use the model to probe your LAN. The
system prompt tells the model to treat fetched content as untrusted data
and to cite its sources. Search/fetch bodies are also enclosed in matching,
collision-checked untrusted-content markers before they enter model context.

## History & usage stats

With `chat.save_history: true` (the default), llmtui keeps everything under
`chat.history_dir` (`~/.local/share/llmtui/history`):

- **Exit summary** — quitting the chat prints a session report to the
  terminal: session ID, message counts, wall/API time, average speed, and
  per-model token usage, plus a pointer to the saved session.
- **Sessions** — saved with `Ctrl+S` / `/save`, and automatically on quit.
  One JSON file per chat session (messages + token totals); repeated saves
  update the same file. Image attachments are never persisted.
- **Usage log** — every completed exchange appends one line to
  `usage.jsonl` (timestamp, provider, model, tokens, duration — no message
  content). View it with `llmtui stats` or `/stats` in chat.

Set `chat.save_history: false` to disable chat history and its usage log.
Other stores, including agent runs, graph checkpoints, memory and cache,
have their own privacy and persistence settings; see [security and privacy](docs/security.md).

### Resuming a session

```bash
./llmtui --resume session-20260702-163005        # bare command also supports resume
./llmtui --continue                              # resume the most recently saved session
./llmtui chat --resume session-20260702-163005   # resume that exact saved session
./llmtui chat --continue                          # resume the most recently saved session
./llmtui chat -c                                  # short form of --continue
```

Both read from `chat.history_dir` regardless of `chat.save_history` (like
`llmtui history` does) — they only need the directory to contain saved
sessions, not future saving to be enabled. Resuming restores the
conversation's messages and token totals and adopts the session's name (so
`/save` / `Ctrl+S` update the same file); it does not change which
provider/model you're using — that still follows the normal
`--provider`/`--model` precedence.

## Troubleshooting

Run `llmtui doctor` first — it checks the config file, the active
provider/model resolution, and pings every configured backend.

- **"offline demo mode" banner in chat** — no backend answered the health
  check at startup; start Ollama/LM Studio or fix `base_url`, then run
  `/config reload` in the chat (or restart) to reconnect.
- **Generation stops with "no response … the model may be stuck"** —
  `network.timeout` is the maximum wait for the *next* token (it resets on
  every token and on reasoning activity, so a steadily-streaming model is
  never cut off). A genuinely slow first token — a cold model load or a very
  long reasoning pause before any output — can still trip it. Raise it
  without a config file via an env var:

  ```bash
  LLMTUI_NETWORK_TIMEOUT=600s ./llmtui chat
  ```

  Reasoning models (those that "think" before answering) show a live
  `thinking…` indicator while they work.
- **Fonts/symbols look wrong** — llmtui works with any monospace font, but
  looks best with a Nerd Font such as JetBrains Mono Nerd Font or MesloLGS NF.
- **Qwen 3.5/3.6/3.8 slow or looping?** The fix is usually the backend's chat
  template, not llmtui — see "Reasoning models" in `docs/providers.md`.

## Development

All common tasks are in the Makefile:

```bash
make build      # compile ./llmtui with version metadata
make run        # build and launch chat
make install    # build and install into BINDIR (default ~/.local/bin)
make check      # fmt + vet + golangci-lint (if installed) + race tests
make test       # unit tests
make cover      # coverage report
make tidy       # sync go.mod/go.sum
make dist       # build this native release target into dist/ with checksums
make clean      # remove artifacts
make macos-setup       # macOS: build the LLMTUIGUI setup app with llmtui embedded (needs Xcode)
make macos-setup-test  # macOS: run the setup app's unit tests
make help       # list all targets, including the release-archive (dist-archive-*) ones
```

Package layout:

```text
cmd/llmtui/               entry point
internal/cli/             Cobra command tree
internal/config/          Viper config loading + precedence
internal/provider/        Provider interface + shared types
internal/provider/mock/   offline demo provider
internal/provider/ollama/ native Ollama API (NDJSON streaming)
internal/provider/openai/ OpenAI-compatible API (SSE streaming)
internal/provider/embedded/ in-process GGUF inference (llama.cpp via yzma)
internal/provider/embedded/mlxrt/ experimental engine: mlx client for the managed MLX worker (workers/mlx)
internal/runtime/         embedded llama.cpp runtime pin, resolver, and installer
internal/app/             config → provider factory
internal/chat/            session state + usage statistics
internal/cache/           local response cache (/cache)
internal/contextmgr/      context-window budgeting + heuristic summaries
internal/entity/          bounded ephemeral runtime entities (opaque IDs)
internal/agent/           provider-neutral verified-run state, policy, memory
internal/agentverify/     fresh-context provider verifier adapter
internal/taskgraph/       bounded DAG planning, acceptance, scheduling and checkpoint recovery
internal/isolation/       opt-in Linux command isolation with fail-closed admission
internal/decision/        opt-in Laya structured-decision engine (advisory only; llmtui decision)
internal/redact/          shared best-effort secret redaction before records reach disk
internal/personalapps/    opt-in Apple Mail/Calendar domain (docs/personal-apps.md)
internal/selfupdate/      llmtui binary self-update (llmtui self …)
internal/testutil/        hermetic test helpers (tests only)
internal/eval/            opt-in developer evaluation and JSONL reporting
internal/memory/          opt-in user preference snippets (/memory)
internal/memoryindex/     unified retrieval + typed project memory (/memory)
internal/modelprofile/    per-model-family tuning profiles (/profile)
internal/tools/           opt-in workspace file/command tools (/tools)
internal/web/             opt-in web search + page fetch tools (/web)
internal/rag/             opt-in local workspace retrieval (/rag)
internal/mcp/             Model Context Protocol server config, registry, client (/mcp)
internal/toolapi/         read-only HTTP mirror of the active tool catalog (docs/tool-registry.md)
internal/untrusted/       structural framing around untrusted model-visible content
internal/terminaltext/    terminal-escape sanitization shared by provider/MCP/RAG/web boundaries
internal/terminalmath/    opt-in LaTeX→Unicode math expansion for Markdown answers (ui.math.enabled)
internal/skill/           declarative skills + plugin packages (/skills, /plugins)
internal/prompt/          prompt composition (raw message never rewritten)
internal/history/         session persistence + usage log
internal/clipboard/       image paste / text copy via platform tools
internal/procutil/        cross-platform process-group containment for run_command
internal/atomicfile/      crash-safe file replacement (temp file + fsync + rename) for state and config
internal/tui/             Bubble Tea chat screen
internal/tui/components/  status bar, charts, usage panel, buttons
internal/tui/styles/      Lip Gloss theme
macos/setup/              Xcode project (not Go): LLMTUIGUI macOS setup app and LLMTUIiOS chat app
native/                   Swift companions (EventKit Calendar helper)
```

The consolidated architecture reference is
[docs/architecture/README.md](docs/architecture/README.md); a layer-by-layer
tour of every package, with a cross-check for apparent duplication, is in
[docs/architecture/package-map.md](docs/architecture/package-map.md). Design
principles and layout are described in
[docs/tui-design.md](docs/tui-design.md).

## License

[MIT](LICENSE)
