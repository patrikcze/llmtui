# Security & Privacy

llmtui is local-first. It makes no network calls except to the LLM backends
you configure, and it sends no telemetry of any kind.

See [`docs/architecture/v1-security-review.md`](architecture/v1-security-review.md)
for the v1.0.0 stabilization security review: prior-finding remediation
status with commit references and the follow-up closure of structural
untrusted-content framing and RAG content-secret scanning.

## Secrets

- Prefer `api_key_env` in the config so keys never live in a file:

  ```yaml
  providers:
    openai_compatible:
      api_key_env: LLMTUI_API_KEY
  ```

- **Avoid `--api-key` on the command line.** Process arguments are readable
  by any other process on the machine (`ps aux`, `/proc/<pid>/cmdline`) and
  are recorded in your shell history. The flag exists for scripted one-offs;
  for anything long-lived use `LLMTUI_API_KEY` or `api_key_env`.
- API keys are never logged and never appear in `/debug`, `/prompt
  composed`, or error messages.
- `config show` and `/config show` redact keys: anything shorter than 12
  characters is masked entirely; longer keys show only the first and last
  two characters.
- Response cache keys are SHA-256 hashes of request-shaping fields only —
  API keys are never part of the key or the cached entries
  ([cache.md](cache.md)).

## What is stored on disk, and where

| Data | Location | Opt-out |
| --- | --- | --- |
| Config | `~/.config/llmtui/config.yaml` (file `0600`) | — |
| Sessions (messages + token totals) | `chat.history_dir` (dir `0700`, files `0600`) | `chat.save_history: false` |
| Usage log (timestamps, provider, model, token counts — no message content) | `usage.jsonl` in the history dir | `chat.save_history: false` |
| Tool operation journal (hashed keys and content digests, provider call ID, tool name, start/completion status; no paths, commands, arguments, or output) | `.operations/<session>.jsonl` under `chat.history_dir`, or the platform config directory when no history path is configured (dir `0700`, files `0600`) | Required while side-effecting tools are enabled; independent of transcript saving |
| Task-graph checkpoints (plan, goal, node states, result digests; no result text) | `graph.path` (dir `0700`, files `0600`) | `graph.persist: false` or `privacy.store_prompts: false` |
| Response cache | `cache.path` (dir `0700`, files `0600`) | `cache.enabled: false` or `/cache off` |
| User memory preferences | `memory.path` (file `0600`) | disabled by default; `/memory off` |
| Typed project memory | `memory/projects/<workspace-id>.json` beside `memory.path` (dir `0700`, file `0600`) | disabled by default; `/memory off`; remove records individually |
| Episodic summaries | Saved session JSON under `chat.history_dir` (dir `0700`, files `0600`) | explicit save only by default; `chat.save_history: false` disables persistence |

Image attachments are never persisted anywhere. Memory is strictly opt-in and
never auto-extracts durable model-written facts. Project records are
workspace-isolated and atomic. Episode generation ignores reasoning, images,
tool arguments, and full transcripts. Both project records and episodes redact
likely credential forms before persistence, but memory must not be used for
secrets (`/memory add` reminds you).

When Entity Context vision capture is enabled, only bounded model-derived text
is retained in the session-local registry as a `vision_observation`. The raw
image remains in volatile message state until successful capture, then is
removed from future provider history. Failed capture leaves it attached; no
visual observation is fabricated. Visual payloads are untrusted reference data
and never become durable memory or web provenance.

Optional entity disk backing applies redaction before staging, uses owner-only
random filenames and an ownership marker, confines operations to the configured
root, and publishes verified bodies atomically. Quota or filesystem failures
leave no usable resource ID; the default remains memory. Portability and
calibration evidence is recorded in the [Phase 8 report](architecture/next-generation-tool-runtime-phase8-report.md).

Retrieved memory is reference data, not authorization. The unified Active
Context marks source/scope/trust/freshness and frames every record separately;
it cannot grant tools, network access, or prove that an agent action succeeded.
Agent outcomes become project records only after a completion whose final
cycle passed *semantic* verification (never from `off`/`deterministic`
verifier modes or a ledger-settled cycle),
saved automatically with a deterministically inferred category (never a model
call) and named in the completion notice; `/memory remove <id>` undoes an
unwanted save and `/memory off` stops future ones.

## `run_command` isolation

**By default `run_command` is not sandboxed.** Approval, command
classification, path checks and the sanitized environment decide *whether* a
command runs. Once it runs, it has your user account's files and network, and
it can run any code in the repository.

`tools.isolation.mode: strict` adds an operating-system boundary. It does not
replace approval.

| Platform | Strict mode | Why |
| --- | --- | --- |
| Linux with [bubblewrap](https://github.com/containers/bubblewrap) | Enforced | namespaces |
| Linux without it, or with unprivileged user namespaces disabled | Commands refused | nothing to enforce with |
| macOS | Commands refused | no supported sandbox API (`sandbox-exec` is deprecated) |
| Windows, other | Commands refused | Job Objects do not confine files or network |

llmtui never installs bubblewrap and never searches `PATH` for it; set
`tools.isolation.bwrap_path` if it is not `/usr/bin/bwrap`. It runs a
self-test before every command, and any failure refuses the command. There is
no fallback to an unisolated launch.

Inside the boundary:

- The workspace is the only writable host directory, and any existing `.git`,
  `.llmtui`, `.ssh` or `.gnupg` inside it (plus any workspace path listed in
  `tools.isolation.read_only_paths`) is remounted read-only after the workspace
  bind, so `git commit` and `.llmtui/` modifications do not work from
  `run_command` in strict mode.
- `/usr`, the system library directories and your
  `tools.isolation.read_only_paths` are readable. Your home directory, the
  rest of `/etc`, `/run` and other host files are not mounted. `/tmp` is
  private and empty.
- There is no network unless `tools.isolation.allow_network: true`, which
  shares the host's whole network, including local services.
- The environment starts empty apart from a fixed `PATH`, `HOME=/tmp`,
  `LANG` and `TERM`.
- Every descendant dies with the command.
- A `.git`, `.llmtui`, `.ssh` or `.gnupg` inside the workspace that is a
  symbolic link or anything but a directory or regular file makes strict mode
  refuse every command until you remove it. Read-only paths inside the
  workspace that cross a symbolic link are refused as well.
- A workspace or read-only path that is `/`, your home directory (resolved from
  both `$HOME` and the account database, failing closed if neither is
  available), a parent of it, or a `.ssh`/`.gnupg` directory is refused.

What it does **not** protect against:

- Secrets stored **inside** the workspace (`.env`, keys) remain readable.
- No CPU, memory, process-count or disk limits; only `command_timeout` and the
  output cap. No seccomp filter, so the kernel's system call surface is exposed.
- Files the command writes in the workspace (a `Makefile`, a script) run
  unisolated if you or a later unisolated step execute them. A `.git` or
  `.llmtui` that does not exist yet when the command starts, and nested `.git`
  or `.llmtui` directories, are not protected by mount namespaces alone
  (workspace skills and plugins in `.llmtui` still require explicit user
  inspection/approval before activation).
- Only `run_command` is isolated. MCP servers, personal apps, llmtui's own
  `git status`, clipboard helpers and embedded inference are not.
- It trusts the kernel, bubblewrap and the host's `/usr`.

## Hardening details

- Embedded GGUF inference ([embedded.md](embedded.md)) stays in-process and
  makes no network requests, but it expands the native-code trust boundary:
  - llama.cpp dynamic libraries execute with llmtui's full user permissions.
    Self-contained archives and `llmtui runtime install` use one embedded pin:
    exact asset URL/size/SHA-256, version stamp, regular-file allowlist, trusted
    aliases, and per-file hashes. Downloads occur only inside the explicit
    install command and are verified before extraction. Managed directories
    must be owner-controlled and not group/world writable; invalid managed
    tiers are skipped with their reason. Never point the trusted
    `library_path`/`YZMA_LIB` overrides at an untrusted directory.
  - A hand-built accelerator runtime (e.g. NVIDIA CUDA on Linux — see
    [embedded-cuda-linux.md](embedded-cuda-linux.md)) is selected the same
    way and is **not** hash-verified against the embedded manifest: llmtui
    only probes that the expected `libllama`/`libggml*` files exist and warns
    on a version-stamp mismatch. Build it from the pinned llama.cpp revision,
    install NVIDIA driver/CUDA packages only from NVIDIA's official
    repositories, and keep the runtime in an owner-controlled directory. If
    you expose a companion `llama-server` for headless image input, bind it
    to `127.0.0.1` and reach it over an SSH tunnel — never bind an
    unauthenticated model API to a routable address.
  - Installation stages under the destination parent, fully verifies the
    result, and publishes it with an atomic rename. An unknown or invalid
    existing destination is never deleted automatically. Uninstall removes
    only the embedded pin's filenames and refuses a forged or mismatched
    manifest.
  - GGUF parsing happens in native llama.cpp code. Treat model files as
    untrusted inputs, prefer reputable sources, and keep the pinned runtime
    current. Go can recover ordinary binding panics but not native faults such
    as segmentation violations.
  - Vision adds `libmtmd` and a projector GGUF to the same trust boundary. Use
    a main model/projector pair published together; llmtui never guesses a
    projector from neighboring files. Encoded PNG/JPEG bytes are validated and
    size/dimension-capped before FFI, remain in memory during preprocessing,
    and are never written to a temporary file or session/cache entry.
  - The first model load and its KV cache can consume substantial RAM/VRAM.
    The automatic context is capped at 8192 tokens; lower `context_size` when
    memory is constrained.
  - Projector, model, and context memory are released on provider switch and
    quit. The process-global llama.cpp/mtmd backends stay initialized until
    process exit; no library is unloaded while another runtime might use it.
  - Native embedded tool calls still pass through the same tool allowlists,
    workspace confinement, and approval gates below. A model emitting markup
    does not itself authorize execution. Unknown/malformed names or arguments
    are rejected before the TUI can run them.
  - Reasoning output is routed separately and may be expanded or collapsed in
    the current UI with `/thoughts show|hide`. The UI-only text is not saved,
    cached, or sent back to the model as answer history. `reasoning: on`
    requests thinking but cannot force a model to produce it.
  - On macOS, the FFI dependency normally extracts its bundled libffi into the
    user's cache. Locked-down/read-only-cache environments can opt out and use
    a trusted system libffi as described in the troubleshooting guide.
  - Linux uses a lazily initialized system `libffi.so.8`. Its absence returns
    an embedded-provider error only; process startup and Ollama, LM Studio, and
    OpenAI-compatible providers remain functional. Windows registers the
    verified absolute runtime directory with `AddDllDirectory` without
    modifying `PATH` or global default DLL search policy.
- Session names from `/history load` are validated against path traversal —
  they cannot escape the history directory.
- Provider responses, streaming tool-call arguments, and MCP JSON-RPC frames
  have fixed byte/count limits. Oversized input fails instead of growing
  memory without bound.
- All provider, tool, MCP, RAG, and web text crosses a terminal-sanitization
  boundary that strips C0/C1 controls and CSI/OSC/DCS sequences before
  rendering, including OSC 52 clipboard writes. The optional LaTeX-math
  expansion (`ui.math.enabled`, `internal/terminalmath`) runs *after* that
  boundary but invokes `termtex` without ANSI colour and re-sanitizes its
  output, so it cannot reintroduce escape sequences.
- Skills and plugins ([docs](skills.md)) are declarative text treated as
  potentially untrusted local input: strict schema and ID validation, size
  caps, UTF-8 and hidden-control-character rejection, and plugin manifest
  paths confined to the plugin directory (absolute paths, `..`, and symlink
  escapes rejected on the resolved path). Skills add instructions to the
  prompt under a preamble that subordinates them to core rules; they cannot
  grant tool permissions, skip approvals, enable web access, or start MCP
  servers — and neither can enabling a plugin, which parses files and runs
  nothing. Workspace plugins warn on enablement. The `skill_load` tool only
  changes prompt state; unknown or malformed requests return recoverable
  errors and activate nothing.
- Workspace tools (`/tools`) are off by default and follow the
  least-privilege posture of mainstream coding agents (per OWASP LLM Top 10,
  "Excessive Agency"):
  - **Disclosure** — while tools are on, a standing banner in the chat names
    the exact directory the model can act on and the approval mode; every
    executed action and its result are shown in the conversation.
  - **Approval gate** — writes and non-read-only commands require an
    explicit `y`/`a` from the user before anything happens (`tools.approve:
    ask`, the default). Only reads, listings, and allowlisted read-only
    commands without shell metacharacters run unprompted. Run `/tools check
    "<command>"` to preview how any command line would be classified and
    why.
    The prompt shows the whole request: the command, the content of a write,
    both sides of an edit, all MCP arguments, and where a path really leads if
    a link is involved. Scroll with `pgup`/`pgdn`; if something is too long to
    show, the prompt says how much is missing. Characters that could make it
    look like something else (direction overrides, invisible characters,
    terminal controls) are spelled out, as in `⟨U+202E⟩`. Credentials are
    masked only where the hidden text cannot be anything else: API keys with a
    recognizable format, and plain values of credential arguments of an MCP
    call. Other credentials in a command or file are shown, because the same
    text could be code.
    Choosing the second approval row creates a 15-minute grant for only the
    exact request (a command, a URL, a search with its path, pattern and
    options, or an MCP call with its arguments);
    it never enables session-wide approval. For `write_file` the grant also
    pins a hash of the content you reviewed, so it authorises re-writing
    exactly those bytes — not a licence to rewrite that path with anything.
    An `edit_file` grant is likewise pinned to the exact `old_text`→`new_text`
    pairs (every one, in order) and the dry-run flag: a different or extra
    replacement, or the real write after an approved dry run, re-prompts.
    A `move_file` grant is pinned to its exact source and destination, a
    `create_directory` grant to its exact path, and a `read_multiple_files`
    grant to its exact path set; no path pattern can blanket-approve any of
    them.
    `/tools ask` revokes all such grants. Global auto mode is an explicit
    high-trust override, not the recommended default.
  - **Surgical edits** — `edit_file` replaces one exact, unique text fragment
    in an *existing* file and shares every `write_file` guardrail (workspace
    confinement, `.git`/key-material/shell-startup blocks, symlink-escape
    rejection, a write-only rejection of a symlink target or symlinked
    parent directory, the `tools.max_file_kb` cap). It never creates a file,
    refuses a non-UTF-8 file, fails without writing on zero or multiple
    matches, and aborts if the file changed between the read it was computed
    from and the write, checked again immediately before the confined
    stage-then-rename publish — but this is optimistic staleness detection,
    not compare-and-swap: a writer outside llmtui's control landing after
    that last check can still have its change silently overwritten by the
    rename. A ranged `read_file` is still a `read_file`: the same
    secret-file approval and workspace confinement apply regardless of the
    line range. A multi-replacement `edit_file` is all or nothing, and a
    `dry_run` keeps every guardrail, writes nothing, and asks for a secret
    file like a read would.
  - **Structural writes** — `create_directory` and `move_file` always ask
    and share `write_file`'s admission (guardrails, symlink-evaluated
    confinement for not-yet-existing paths, no symlink path components).
    `move_file` checks both ends, never replaces an existing destination
    (an atomic no-replace rename where the OS offers one), never moves a
    symlink, and refuses renaming a likely-secret file to a name the secret
    classifier would not flag. Neither tool deletes anything; there is still
    no delete tool.
  - **Read-only inspection** — `read_multiple_files` asks when any path is a
    secret file; `get_file_info` and `directory_tree` return metadata and
    names only, never content, and never follow symlinks.
  - **Planning** — `sequential_thinking` (opt-in) keeps a bounded in-memory
    log, has no file/command/network effect, and is never persisted.
  - **Clarification is not authorization** — `ask_user` pauses for one
    bounded decision or missing fact and returns the answer through the
    original tool call. It cannot approve a write, command, web request, or
    MCP call; all normal approval gates still run afterward. Mixed batches
    containing `ask_user` execute nothing and tell the model to issue it alone.
  - **Bounded local context** — `local_context` makes no network requests and
    exposes no environment-variable dump, hostname, username, precise
    location, process command lines, or browser data. Process and recent-file
    results are capped. Recent files stay under the workspace, skip symlinks
    and likely secrets, and return metadata rather than contents. Clipboard
    text is capped, labeled untrusted, and always asks before it enters model
    context; it is not promoted to memory automatically. `kind=time` reads a
    local clock only — it never geolocates from an IP, never guesses a place
    from the zone, and never shells out to `date`/PowerShell/`timedatectl`;
    the zone name comes from `TZ` or the `/etc/localtime` symlink, and an
    invalid `context.timezone` is a clear error rather than a silent UTC
    fallback. `time` is read-only and non-sensitive, so it is not
    approval-gated.
  - **Volatile observations are not durable memory** — the deterministic
    summarizer reduces every `local_context` result to a provenance marker.
    An old `time`, `processes`, `workspace` (branch / dirty / file counts),
    or `recent_files` snapshot is never carried forward as the current
    state, and clipboard text is never written into a conversation summary,
    episodic memory, project memory, or logs. Summarized tool output is
    marked untrusted evidence so a line inside a tool result cannot become a
    system instruction. `Message.Reasoning` (raw chain-of-thought) is never
    summarized, and a leaked leading `<think>` / Harmony analysis block in
    visible content is stripped before summarization.
  - **Discovery is not permission** — `tool_search` performs deterministic
    local name/description/source matching only. It uses no LLM, embeddings,
    network, or telemetry. It searches only enabled tools from connected
    servers, discloses a bounded task-local set, and never bypasses the
    selected tool's approval policy. Hidden, disconnected, disabled, guessed,
    and unregistered tool names cannot execute.
  - **Command classifier** — a command is auto-approved only when its
    program is on a reviewed read-only list (`ls`, `cat`, `grep`, `rg`,
    `find`, `git status/log/diff/show/blame`, `go list/version/env`, …)
    **and every option in it is on that program's list** with the right
    number of values. An option the list does not know, an abbreviation, a
    missing value, shell metacharacters, wildcards, or quotes all ask. This
    is what keeps file-writing options (`git log --output`, `tree -R`, `file
    -C`), helper-launching options (`rg --pre`, `rg -z`, `git diff
    --ext-diff`, `go list -toolexec`), and module-changing ones (`go list
    -mod=mod`, or the same flag in `GOFLAGS`) behind a prompt. `go test`,
    `go vet`, and `go fmt` always ask: they compile, execute, or rewrite
    repository code. The parsed command that was classified is the one that
    runs, directly and without a shell; anything else runs through the shell
    exactly as it was shown to you. `/tools check <command>` prints the
    verdict and its reason.
  - **Secret reads** — reading a likely secret file asks, whether it is
    named directly, through a link inside the workspace, as a git revision
    path (`HEAD:.env`), or attached to an option (`-f.env`). A recursive
    content search (`grep -r`, `rg` over a directory) also asks, because it
    cannot be kept away from such files; the built-in `grep` tool skips them
    and runs without asking. Patches printed by `git diff` and `git show`
    leave likely secret files out (`--stat` and `--name-only` still list
    them); `git log` with patches asks.
  - **Confinement** — file tools reject absolute paths, `..`, and symlinks
    resolving outside the launch directory. Commands run with the workspace
    as their working directory; path-like arguments are symlink-resolved
    before classification, and external/secret paths, quoted/globbed paths,
    and `git diff --no-index` always require explicit approval. A search told
    to follow links (`find -L`, `rg --follow`, `grep -R`, `tree -l`, `du -L`)
    always asks, and is refused even after approval when a link it could
    reach leaves the workspace.
  - **Git configuration cannot repurpose an auto-approved git command** — a
    supplied full working tree carries its own `.git/config` (a normal clone
    never transports it), which can name programs for git to run. Every
    reviewed git command therefore runs with the filesystem monitor, hooks,
    pager, diff-filter, and signature-verification programs overridden, with
    external diff and textconv helpers off, without optional index writes or
    lazy fetches, and without descending into submodules. Content filters
    cannot be switched off without changing what git reports, so `git
    status`, `diff`, and `blame` ask when the repository's own configuration
    defines a filter, includes another file, or moves the working tree. Your
    global git configuration is trusted. The unapproved `git status` that
    `local_context` (`kind=workspace`) runs follows the same rules and
    reports git as unavailable where a command would ask. An approved
    command outside the reviewed forms (for example `git push`, which may
    need `credential.helper`) is never rewritten.
  - **Write guardrails** — writes into `.git/` (a model-written git hook
    would otherwise execute on your next git command), key-material
    directories (`.ssh`, `.gnupg`), `.llmtui/` (the workspace skill and
    plugin discovery roots, whose contents are loaded into later sessions'
    prompts), and shell startup files (`.bashrc`, `.zshrc`, `.profile`,
    `config.fish`, …) are blocked.
  - **Secret-read approval** — reads of likely secret files (`.env`,
    `*.pem`, `*.key`, `id_rsa`, `id_ed25519`, `.netrc`, credential-named
    files) require approval even though ordinary reads run unprompted.
    Each protection can be relaxed individually under
    `tools.guardrails.*` in config; all default on.
  - **Typed search hygiene** — `glob` and `grep` execute inside llmtui rather
    than through a shell, never traverse `.git`, skip symlinks, and cap their
    results. Recursive `grep` skips likely secret files; explicitly targeting
    one uses the same secret-read approval as `read_file`.
  - **Secret hygiene** — the environment passed to `run_command` is
    stripped of `LLMTUI_*` and anything matching key/token/secret/password
    patterns, so credentials cannot round-trip into model context via `env`.
    `RIPGREP_CONFIG_PATH` is also removed so ambient ripgrep configuration
    cannot inject helper-execution options after command approval.
  - **Bounded execution** — commands are time-limited
    (`tools.command_timeout`), reads/writes/outputs are size-capped, the
    tool loop stops after `tools.max_iterations` rounds per message, and
    there is no delete tool.
  - **Cancellation and crash recovery** — native and MCP batches run off the
    UI loop through one serialized, cancellable executor. Esc cancels shell
    process trees. Each write, command, and MCP call is fsynced to an
    append-only per-session journal before and after execution. The journal
    identifies one accepted request together with a digest of everything that
    shapes its effect, not the provider's call ID, which providers omit and
    reuse. So the same request delivered twice runs once and reports no result
    the second time, while asking for the same command or write again always
    runs it again. If an identical operation was interrupted before its outcome
    was recorded, repeating it always asks, whatever grants or auto mode say,
    and approving it closes the old record. A record cut short by a crash is
    repaired when the journal is next opened; any other damage keeps
    side-effecting tools closed. Journals written before this scheme are still
    read: their unfinished records hold back the same tool until you confirm
    once. Earlier releases refuse a journal written by this one. A call rejected for invalid arguments never executes, so it is
    not journaled and a corrected or repeated call is not refused. On Windows, child trees are contained in kill-on-close Job
    Objects; Unix uses process groups.
  - **Residual risk to know about** — content the model reads (files,
    command output) re-enters its context; a malicious file could try to
    instruct the model to take actions (prompt injection). The approval
    gate exists precisely so *you* are the final check on every mutating
    action — prefer `ask` mode when working on untrusted repositories.
- Web tools (`/web`) are off by default and add their own guardrails:
  - **SSRF guard** — only `http`/`https` URLs; hosts resolving to loopback,
    private (RFC 1918), carrier-grade NAT (RFC 6598, where tailnet-style
    overlays live), link-local, unique-local, multicast, benchmarking,
    class-E/broadcast, or unspecified addresses are refused. The check
    happens inside the dialer (the vetted IP is what gets connected, so DNS
    rebinding cannot bypass it) and re-runs on every redirect hop (max 5). A
    hostile page cannot use the model to probe `localhost`, your LAN, or your
    VPN.
  - **Per-URL approval for fetches** — a model-chosen URL can encode data
    in its query string (exfiltration), so `web_fetch` asks before every
    request. `web_search` sends only the model's query to DuckDuckGo and
    normally runs unprompted, but it asks when the query has a shape a real
    search never does — over 200 bytes, an embedded newline, or a single
    opaque token over 64 characters — since those are how workspace contents
    or a credential would be smuggled out through it. `web_research` always
    asks, once per request: it sends up to three model-written queries and
    then fetches the pages those searches returned, and the approval line
    shows the question and every query. A grant covers only that exact
    question, query set and page count.
  - **Bounded content** — response bodies are read up to 4 MB and reduced
    to readable Markdown capped at `tools.web.max_page_kb` (default 128 KB)
    before reaching the model; binary content types are refused.
  - **Request shape** — `web_fetch` presents a mainstream desktop-browser
    `User-Agent` (a tool-identifying string is rejected by much of the public
    web) and, on a transport failure or a `403`/`503`, retries once over
    HTTP/1.1. HTTP `429` is returned without retrying. Search replays its
    read-only DuckDuckGo POST once over HTTP/1.1 on transport failure, but
    never retries HTTP blocks or detected challenges. Both tools share one
    configured timeout across attempts; search rejects oversized or
    unrecognized result pages instead of reporting empty results. Fetch stays
    GET-only, adds no cookies or auth, and both the primary
    and fallback clients use the same SSRF-guarded dialer and 5-hop redirect
    limit. A deliberate SSRF rejection is never retried.
  - **Prompt-injection posture** — fetched pages are untrusted input. The
    result itself and the system prompt say so explicitly, and the result body
    is enclosed in matching, collision-checked untrusted-content markers. The
    fetch approval plus the write/command approvals mean injected instructions
    still cannot mutate anything without you seeing it.
  - **No API keys involved** — search uses DuckDuckGo's public HTML
    endpoint; nothing identifies you beyond the request itself.
- The optional HTTP tool registry ([tool-registry.md](tool-registry.md)) is
  disabled by default and read-only. Without bearer authentication it refuses
  non-loopback listeners. Remote binds require `tool_registry.token_env`, and
  the token value is read from the process environment rather than YAML. The
  response contains active tool metadata only: no provider credentials, MCP
  commands or environments, workspace paths, prompts, tool arguments, or
  results. There is no CORS opt-in and no HTTP tool-execution endpoint.
- Local RAG (`/rag`) is off by default; indexing and retrieval stay local (see
  [rag.md](rag.md)):
  - **Local indexing and retrieval** — keyword scoring (BM25-lite), index
    construction, and storage use no embeddings, vector database, or external
    retrieval service. Retrieved snippets are nevertheless included in the
    prompt sent to the configured model provider; a remote provider therefore
    receives those selected workspace excerpts.
  - **Indexing respects the same secret hygiene as the tools** — `.env`,
    `*.pem`, `*.key`, `id_rsa`, `.netrc`, and `.ssh`/`.gnupg` contents are
    never indexed. High-confidence private-key, cloud-token, bearer-token,
    and API-key content patterns also skip the whole file. Binary files are
    skipped; nothing outside the workspace root is read, and symlinks
    resolving outside it are rejected. Versioned indexes are re-scanned on
    load, and unversioned legacy indexes must be rebuilt.
  - **Retrieved context cannot override you** — snippets are added as a
    clearly-labeled reference section enclosed by matching, collision-checked
    untrusted-content markers. Those markers and the prose warning are defense
    in depth; the tool controller and approval policy remain the authorization
    boundary. Your raw message is never modified. What was retrieved is
    visible in `/prompt preview` and `/debug last`.
  - **The on-disk index** (`rag.index_path`) may contain workspace source
    excerpts and is written owner-only; remove it with `/rag clear`.
- MCP servers (`/mcp`) are off by default and connect over stdio only on an
  explicit user action (see [mcp.md](mcp.md)):
  - **Nothing starts on its own** — declaring or enabling a server does not
    launch it. A subprocess is spawned only by `/mcp connect <server>`, which
    runs the server's configured command; that explicit command is the
    authorization. A server can run only when both `mcp.enabled` and the
    server's own `enabled` are true.
  - **Controlled environment** — the server subprocess does not inherit your
    full environment, only a small safe base plus the values you configure
    under `env`; connected servers are stopped on disconnect/disable/quit.
  - **Bounded results** — every MCP call is time-limited (per-server
    `timeout`, default 30s) and its result is size-capped at
    `tools.max_file_kb` with a visible truncation marker, so an external
    server cannot flood the model's context or block the app indefinitely.
    Stdio JSON-RPC frames are capped at 4 MiB. Server names may not contain
    `__` (the tool-name separator), so a tool
    call can never be routed to a different server than the one that
    advertised it.
  - **Invalid config never blocks startup** — `/doctor mcp` validates config,
    but a malformed disabled server does not affect normal chat; command
    existence is only probed for enabled servers while MCP is enabled.
  - **Environments are redacted** — `/mcp inspect` shows only env variable
    names, never their values; `config show` and `/config show` redact
    every MCP env value, and env values are never logged.
- Debug output (`/debug last`) shows request shape, sections, token/category
  estimates, tool-spec counts and hashes, and privacy-safe tool-call metadata
  (name, argument byte count, JSON validity, and hash), never arguments or
  credentials.
- The `privacy` config section documents intent (`local_first`,
  `redact_api_keys_in_logs`, `store_prompts`) but these behaviors are
  hardcoded on — there is no switch that starts logging keys or sending
  data anywhere.

## Reporting

If you find a security issue, please open a GitHub issue on the repository
(or contact the author privately for anything sensitive) before publishing
details.
