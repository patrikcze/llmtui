# Configuration

## Location

- macOS/Linux: `~/.config/llmtui/config.yaml`
- Windows: `%APPDATA%\llmtui\config.yaml`

`llmtui config init` writes an annotated starter file with no embedded
credentials or machine-specific paths. Optional execution and external-data
features (tools, web, MCP, RAG, and agent mode) start disabled, and mutating
tools default to `approve: ask`. The command refuses to overwrite an existing
config and uses user-only permissions (`0600`) on Unix. `config path` shows
where it lives, `config show` prints the effective merged config with secrets
redacted.

`config validate` loads the config like every command does and then reports
what loading accepts but llmtui would fail on or ignore later:

- errors: a `default_provider` with no provider block of that name, and a
  provider `type` llmtui does not support;
- warnings: a value outside a key's accepted set, a malformed duration, and
  unknown keys (usually typos, which llmtui ignores).

It exits non-zero only on errors; `--json` prints the findings as JSON.

Loading itself refuses a list setting written as a quoted string that looks
like a list, such as `stop: "[]"` or `paths: "[a, b]"`. YAML reads the quotes
as a string, and llmtui would turn it into a one-item list (`stop: "[]"`
becomes the stop string `[]`) instead of the list you meant. The error names
every such key; write the list without quotes (`stop: []`). Older versions of
the macOS settings app wrote empty lists this way.
`config schema` prints every key a config file can set, as JSON, with its
type, default, accepted values and whether it holds a secret (provider
`api_key`, MCP server `env`). It does not read the config file. Both commands
are meant for tools that edit the config, such as the macOS setup app.

Inside the chat, `/config reload` re-reads the file and rebuilds the
cache, memory store, profiles, and the active provider — CLI flag and env
overrides survive the reload. If the file is invalid or the active provider
cannot be built from it, nothing changes and the error says what is still in
use. A successful reload closes the previous provider and MCP connections;
connect MCP servers again with `/mcp connect`. It is refused while work runs.

## Precedence

Highest wins:

1. CLI flags (`--provider`, `--model`, `--base-url`, `--api-key`,
   `--temperature`, `--top-p`, `--max-tokens`, `--system`, `--theme`,
   `--context-size`, `--gpu-layers`, `--no-stream`, `--debug`, `--config`)
2. Environment variables, prefix `LLMTUI_` (`LLMTUI_PROVIDER`,
   `LLMTUI_MODEL`, `LLMTUI_BASE_URL`, `LLMTUI_API_KEY`,
   `LLMTUI_CONTEXT_SIZE`, `LLMTUI_GPU_LAYERS`,
   `LLMTUI_CHAT_TEMPERATURE`, `LLMTUI_CHAT_MAX_TOKENS`,
   `LLMTUI_NETWORK_TIMEOUT`, …; dots become underscores). This lets you tune
   the common knobs without a config file, e.g.
   `LLMTUI_NETWORK_TIMEOUT=600s ./llmtui chat`.
3. The YAML config file
4. Built-in defaults

## Sections

### `providers`

Each entry has `type` (`ollama`, `openai_compatible`, `embedded`, `mock`),
`base_url`, `api_key`, `api_key_env`, and `default_model`. Prefer
`api_key_env` so secrets never live in the file:

```yaml
providers:
  lmstudio:
    type: openai_compatible
    base_url: http://localhost:1234/v1
    api_key: "" # local LM Studio normally needs no key
    default_model: local-model

  openai_compatible:
    type: openai_compatible
    base_url: http://localhost:8080/v1
    api_key_env: LLMTUI_API_KEY
    api_key: ""
    default_model: local-model
```

`api_key_env` names an environment variable; it is not the credential itself.
An unset variable falls back to `api_key`, which should remain empty for local
servers that do not require authentication.

Provider capability overrides are optional and tri-state. Omit a field to
retain automatic/unknown behavior; set an explicit `true` or `false` when a
backend is known to support or reject it:

```yaml
providers:
  local_server:
    type: openai_compatible
    base_url: http://localhost:8080/v1
    capabilities:
      native_tools: true
      parallel_tool_calls: false
      reasoning_events: false
      structured_output: true
      context_window_tokens: 32768
```

The effective values are shown by `/doctor`. A runtime native-tool rejection
is remembered only for the exact provider/model pair and switches that pair to
the fenced fallback protocol; it does not disable native tools globally.

`ollama`, `lmstudio`, `openai_compatible`, `embedded`, and `mock` are always
available as built-ins even with an empty config. `default_provider` and
`default_model` at the top level pick the starting point; a provider's
`default_model` wins over the global one. For an embedded provider,
`model_path` wins over both defaults; an explicit `--model` or
`LLMTUI_MODEL` wins over `model_path`.

Run `llmtui provider switch <name>` to persist a built-in or configured
provider as `default_provider` for future sessions. It changes only that YAML
setting and preserves the rest of the file, including `api_key_env` references.
An explicit `--provider` flag or `LLMTUI_PROVIDER` environment variable still
overrides the saved default for that invocation and is never written to config.

Embedded-only provider keys:

| Key | Default | Meaning |
| --- | --- | --- |
| `engine` | `llama.cpp` | Inference engine: `llama.cpp` (GGUF, in-process) or the experimental `mlx` (an imported MLX checkpoint directory in a managed worker; macOS on Apple Silicon only, see [embedded-mlx.md](embedded-mlx.md)). Never inferred from `model_path`. With `mlx`, the llama.cpp-only keys below are refused |
| `mlx.runtime_dir`, `mlx.store_dir` | `~/.local/share/llmtui/mlx/{runtime,store}` | `engine: mlx` only: the verified worker build and the private import store |
| `model_path` | empty | Local GGUF model file (an MLX checkpoint directory with `engine: mlx`) |
| `mmproj_path` | empty | Optional matching multimodal-projector GGUF; enables vision and fixes this provider to the configured pair |
| `library_path` | automatic | Advanced override for a trusted llama.cpp library directory; otherwise resolution checks `YZMA_LIB`, the release archive, the managed runtime, then a matching stamped legacy directory |
| `context_size` | `0` | `min(n_ctx_train, 8192)`; positive values are capped at the trained context unless an extrapolating `rope_scaling_type` is explicitly selected |
| `gpu_layers` | `-1` | `-1` all possible layers; `0` CPU only; positive = exact count. The **only** GPU control — no `tensor_split`/`split_mode`/`main_gpu`/device selection; multi-GPU uses llama.cpp's default split, constrained by `CUDA_VISIBLE_DEVICES` etc. at launch |
| `threads` | `0` | Automatic CPU thread selection |
| `threads_batch` | `threads` | Optional prompt/batch thread count |
| `batch_size` | `512` | Prompt-decode batch size |
| `ubatch_size` | llama.cpp default | Optional physical micro-batch size; must not exceed the effective batch size |
| `moe_cache_mib` | `0` | Experimental GPU LRU cache (MiB) for MoE experts kept in host memory; `0` disables it. Only useful when experts are offloaded to host memory — see [embedded.md](embedded.md) |
| `chat_template` | GGUF metadata | Inline Jinja template override |
| `swa_full` | `false` | `true` restores full-size sliding-window KV caches (more memory) |
| `kv_cache_type` | `f16` | `q8_0` halves KV memory with a small quality cost |
| `kv_cache.type_k`, `kv_cache.type_v` | `kv_cache_type` | Independent `f16`, `q8_0`, or `q4_0` K/V cache types; explicit sides override the legacy shared type |
| `kv_cache.offload` | runtime default | Optional K/Q/V GPU-offload override; omitted retains llama.cpp's native default |
| `flash_attention` | `auto` | `auto`, `on`, or `off` |
| `reasoning.effort` | `auto` | Embedded compatible-template effort: `auto`, `low`, `medium`, `high`, or `xhigh` |
| `reasoning.preserve` | `false` | Keep hidden reasoning in in-memory compatible-template history; never session-persisted |
| `speculative.type` | `off` | `off` or explicit `draft-mtp`; llmtui currently rejects `draft-mtp` safely because neither it nor the pinned Yzma binding implements an MTP decoder |
| `tool_format` | `auto` | Native tool grammar: `auto`, `standard`, `qwen`, `glm`, `mistral`, `gemma`, `gpt`, or `phi` |
| `rope_scaling_type` | GGUF metadata | Optional override: `none`, `linear`, `yarn`, or `longrope` |
| `rope_freq_base` | GGUF metadata | Positive RoPE base-frequency override |
| `rope_freq_scale` | GGUF metadata | Positive RoPE frequency-scale override |
| `yarn_ext_factor` | llama.cpp/model default | YaRN extrapolation mix factor |
| `yarn_attn_factor` | llama.cpp/model default | YaRN attention magnitude factor |
| `yarn_beta_fast` | llama.cpp/model default | YaRN low correction dimension |
| `yarn_beta_slow` | llama.cpp/model default | YaRN high correction dimension |
| `yarn_orig_ctx` | llama.cpp/model default | Positive original context size used by YaRN |
| `sampling.top_k` | `40` | Top-k sampler; omit the field to use the default, or set `0` to explicitly disable top-k filtering |
| `sampling.min_p` | `0.05` | Min-p sampler; omit the field to use the default, or set `0.0` to explicitly disable min-p filtering |
| `sampling.repeat_penalty` | `1.1` | Repetition penalty |
| `sampling.repeat_last_n` | `64` | Repetition-history length |
| `sampling.presence_penalty` | `0.0` | Flat per-token penalty for any token already seen, independent of `repeat_penalty` |
| `sampling.dry_multiplier` | `0.0` | DRY anti-repetition strength; `0` disables DRY |
| `sampling.dry_base` | `1.75` | Exponential base used when DRY is enabled |
| `sampling.dry_allowed_length` | `2` | Repeated sequence length allowed before DRY applies |
| `sampling.dry_penalty_last_n` | `-1` | DRY history window; `-1` resolves to the active context size |
| `sampling.dry_sequence_breakers` | `["\\n", ":", "\\\"", "*"]` | Sequence boundaries; the listed llama.cpp defaults apply when DRY is enabled and this key is omitted. The embedded runtime uses at most 64 distinct breakers |
| `sampling.seed` | `0` | Random; nonzero is deterministic |
| `sampling.stop` | `[]` | Case-sensitive stop strings |

See [embedded.md](embedded.md) for installation, platform support, examples,
vision pairing, image limits, native tools/reasoning, and limitations, and
[embedded-cuda-linux.md](embedded-cuda-linux.md) for the validated Linux
NVIDIA CUDA / multi-GPU procedure.

RoPE/YaRN and DRY are embedded-runtime controls. Ollama, LM Studio, vLLM,
llama.cpp server, and other OpenAI-compatible backends own equivalent model
loading/sampling configuration; llmtui does not send non-standard fields that
could make otherwise compatible servers reject requests.

### `chat`

| Key | Default | Meaning |
| --- | --- | --- |
| `system_prompt` | helpful-assistant text | First system section of every request |
| `temperature` | `0.7` | Sampling temperature; `0` is honored (deterministic) |
| `top_p` | `0.9` | Nucleus sampling |
| `max_tokens` | `4096` | Maximum response budget; embedded requests clamp it to the positions remaining after the prompt. A response cut off by this limit is flagged (not silently accepted) — raise it for models/tasks that rewrite whole files with `write_file` (small changes should use `edit_file` instead) |
| `stream` | `true` | Stream tokens (`--no-stream` overrides) |
| `save_history` | `true` | Enables sessions + `usage.jsonl` under `history_dir` |
| `history_dir` | `~/.local/share/llmtui/history` | Where history lives |
| `force_vision` | `false` | Allow image paste for unrecognized models |
| `model_profile` | auto | Pin a model profile by name |
| `reasoning` | `auto` | `auto` \| `on` \| `off` for generic reasoning models; GPT-OSS also accepts `low` \| `medium` \| `high` and resolves `auto`/`on` to `medium` |
| `strip_leaked_thinking` | `true` | Reroute a leading `<think>…</think>` block leaked into content by a misconfigured backend template out of the visible answer, history, and cache |

`llmtui chat --resume <name>` and `--continue` read saved sessions from
`history_dir` the same way `llmtui history` does — regardless of the current
`save_history` value, since they only read existing files rather than write
new ones.

### `memory`

Local memory is disabled by default. Retrieval is local and lexical; enabling
it does not install an embedding model or make a network request.

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Include eligible local memory in prompts (`/memory on|off` overrides per session) |
| `path` | `~/.local/share/llmtui/memory.yaml` | User-memory file; typed project records live in `memory/projects/` beside it |
| `max_snippets` | `100` | Maximum user preference records |
| `auto_extract` | `false` | Reserved; no automatic durable model-written memory |
| `episodic.capture` | `false` | Refresh compact episodes during automatic quit save; explicit `/save` and Ctrl+S always capture |
| `retrieval.enabled` | `true` | Use unified deterministic ranking and one Active Context block when memory/RAG/run sources are eligible |
| `retrieval.max_context_tokens` | `1800` | Hard total Active Context budget, independent of response reserve |
| `retrieval.top_k` | `10` | Maximum selected records across all sources |
| `retrieval.user_tokens` | `256` | Soft user-memory tier cap |
| `retrieval.project_tokens` | `512` | Soft typed-project tier cap |
| `retrieval.episodic_tokens` | `384` | Soft saved-episode tier cap |
| `retrieval.agent_tokens` | `512` | Soft active-run tier cap |
| `retrieval.source_tokens` | `768` | Soft workspace-source/RAG tier cap (`rag.retrieval.max_context_tokens` lowers it and hard-caps source chunks) |

Dots map to underscores for environment variables, for example
`LLMTUI_MEMORY_EPISODIC_CAPTURE=true` and
`LLMTUI_MEMORY_RETRIEVAL_MAX_CONTEXT_TOKENS=900`.

See [memory.md](memory.md) for storage, ranking, promotion, and trust behavior.

### `entities`

Ephemeral runtime entities keep bounded references to selected file, web, and
MCP tool results. They are held in memory for the current session only; they
are not saved to history, cache, memory, or agent evidence. The default is
enabled because the feature is read-only and bounded:

```yaml
entities:
  enabled: true
  max_session_entities: 256
  max_payload_bytes: 65536
  max_total_payload_bytes: 4194304
  max_context_tokens: 1200
  max_full_expansions: 8
  vision_enabled: true
  vision_max_tokens: 800
```

`max_context_tokens` limits compact references included in each prompt and
`max_full_expansions` limits full detail lookups per request. Use `/entities
status`, `/entities list`, and `/entities inspect <id>` for local,
payload-free diagnostics. When Entity Context tools are active and the
selected model supports images, each new image gets one additional bounded,
tool-free visual observation capture. The capture stores model-derived text only; successful
capture removes the raw image from future in-memory provider history, while a
failed capture leaves the raw image available. `vision_max_tokens` is the first
capture attempt's output budget (default 800, capped at 4096). An incomplete
capture is retried once with twice that budget, up to 4096; incomplete JSON is
never retained. See
[`architecture/entity-context-runtime.md`](architecture/entity-context-runtime.md).

| Key | Default | Meaning |
| --- | --- | --- |
| `output_storage` | `memory` | Retained entity bodies use bounded process memory; `disk` opts into the private session spool and `off` disables body retention |
| `output_storage_path` | OS temporary directory | Optional owner-controlled root for the explicit disk spool; invalid or unavailable roots fall back to bounded memory with a diagnostic |
| `max_output_bytes` | `4194304` (4 MiB) | Cap on one output body retained in the entity registry |
| `max_total_output_bytes` | `16777216` (16 MiB) | Cap on all output bodies the entity registry retains together |

### `agent`

Optional bounded multi-cycle execution with a pre-execution task contract and
independent verification. Disabled by default; `/agent on` toggles it for the
current session. Agent mode does not enable tools or change approvals. See
[agent-loop.md](agent-loop.md) for the lifecycle, stop policy, persistence,
cancellation, and local-model behavior.

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Start verified runs for user messages (`/agent on|off` overrides for the session) |
| `max_cycles` | `8` | Maximum executor/verifier cycles per run |
| `max_tool_calls` | `32` | Hard limit on executed tool calls across all cycles; `ask_user`, and calls that were rejected for invalid arguments, blocked, or denied, do not count |
| `max_tokens` | `100000` | Task-contract, executor, and verifier token budget when usage is available |
| `max_elapsed` | `30m` | Active run time limit; time waiting for your answer is excluded |
| `max_repeated_failures` | `3` | Identical verification failures before stopping |
| `persist` | `true` | Atomically store bounded resumable run state; forced off by `privacy.store_prompts: false` |
| `path` | `~/.local/share/llmtui/agent-runs` | Private versioned run-record directory |
| `max_memory_kb` | `64` | Maximum serialized bytes per run record; an oversized record is compacted (older cycle detail first) rather than rejected |
| `max_runs` | `32` | Number of newest records retained |
| `skip_trivial_contract` | `false` | Experimental: for a short, single-sentence request with no attachment and no file/command/web/code intent, skip the task-contract model request and pin one criterion ("answer the user's request as stated") locally; the verifier still checks the answer. Saves one request (~2 s on Gemma 4 E4B). Off by default because no real-model trial has measured its effect on false completions |
| `review_criteria` | `false` | Pause after the task contract proposes acceptance criteria so you can accept, edit, add, or drop criteria (or send feedback for a new proposal) before the executor starts. Off keeps runs fully automatic — see [agent-loop.md](agent-loop.md) |
| `verifier.enabled` | `true` | Legacy toggle; when `verifier.mode` is empty, `true` derives `adaptive` and `false` derives `deterministic` |
| `verifier.mode` | empty | Verification policy: `off`, `deterministic`, `adaptive` (deterministic evidence first, semantic evaluation only when it cannot decide), or `always` (semantic evaluation every cycle) |
| `verifier.model` | empty | Optional evaluator model ID on the active provider; empty reuses the executor model |
| `verifier.max_tokens` | `1024` | Tool-free control-response cap shared by task-contract and evaluator requests; raise it if a weaker model gets cut off mid-JSON |
| `verifier.timeout` | `120s` | Whole task-contract or evaluator-request deadline |
| `verifier.max_attempts` | `2` | Verifier-inference attempts per cycle (a provider error, timeout, or exhausted internal format repair) before the run stops as `verification_unavailable` (resumable) instead of restarting the executor — see [agent-loop.md](agent-loop.md#verification) |
| `enforce_budgets_live` | `true` | Check `max_tool_calls`/`max_tokens` on every tool round using the run's true running totals, not only when a cycle completes. Set `false` to fall back to the cycle-boundary-only check if this causes an unexpected early stop — see [agent-loop.md](agent-loop.md#stop-conditions-and-budgets) |
| `yield.enabled` | `true` | Same-episode yield continuation: a clean no-tool completion that still owes an exact-read criterion gets a bounded nudge in the same cycle instead of going straight to verification. `false` restores direct verification — see [agent-loop.md](agent-loop.md#same-episode-yield-continuation) |
| `yield.max_episode_requests` | `64` | While `yield.enabled`, executor requests per cycle (first request, tool rounds, yield continuations, transport retries, and stream replays); the run stops as `budget_exhausted` when exceeded |
| `yield.max_nudges_without_progress` | `2` | Yield continuations allowed without new coverage progress before the run stops as `no_progress` |

### `graph`

[Task graphs](task-graphs.md), off by default.

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | `/graph` is on at startup |
| `review_plan` | `true` | Every plan waits for approval. With `false`, a plan of read-only nodes starts at once; write and external plans always wait |
| `max_nodes` | `8` | Nodes per plan (at most 16) |
| `max_model_requests` | `48` | Planner, executor and verifier requests for the whole graph |
| `max_tokens` | `240000` | Tokens for the whole graph. Each node gets an even share, and a plan is refused when a share cannot pay for its replies' reservations: `chat.max_tokens` for each answer or continuation and `agent.verifier.max_tokens` for the verdict. The error names the value to set |
| `max_tool_calls` | `32` | Tool calls for the whole graph |
| `max_elapsed` | `30m` | Deadline for an approved graph |
| `planner_timeout` | `120s` | Planner request timeout |
| `persist` | `true` | Save checkpoints (needs `privacy.store_prompts`) |
| `path` | `~/.local/share/llmtui/graph-runs` | Checkpoint directory |
| `max_memory_kb` | `128` | Size limit per checkpoint |
| `max_runs` | `32` | Checkpoints kept |

### Context controls

Context inspection and mutation controls are runtime slash commands, not
persisted state. `/context status`, `/context summary`, `/context preview`,
`/context refresh`, and `/context strategy` are read-only. `/context summarize`
(and its `/context compact`, `/context rebuild`, and `/compact` aliases),
`/context clear-summary`, and `/context strategy <value>` mutate only when the
turn and agent lifecycle are idle. See [context-management.md](context-management.md)
for safe boundaries, summary scope, and `/prompt preview` for the exact prompt.

### `tools`

Workspace file tools let the model list, read, and write files under the
directory llmtui was launched from (see the README's "Workspace tools"
section and [security.md](security.md)):

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Master switch (or `/tools on` per session) |
| `approve` | `ask` | `ask` prompts y/n before writes and non-read-only commands; `auto` runs them unprompted |
| `native` | `auto` | Tool-calling protocol: `auto` uses standard function calling (tools declared in the request, results returned as `role:"tool"` messages) and falls back automatically to the fenced-block prompt protocol when the backend rejects tools; `off` always uses fenced blocks |
| `max_iterations` | `10` | Tool rounds per user message. When spent, a prompt asks whether to grant more rounds or have the model answer with what it already has |
| `max_file_kb` | `512` | Whole-file read/write, command output, and MCP tool result output cap; ranged `read_file` output keeps this cap while scanning is separately bounded |
| `command_timeout` | `30s` | Wall-clock limit for one `run_command` execution |
| `read.default_lines` | `200` | Line window `read_file` returns when the model gives no explicit range |
| `isolation.mode` | `off` | `off`: application guardrails only, not a sandbox. `strict`: run `run_command` in a Linux bubblewrap sandbox and refuse it anywhere that cannot be enforced. See [security.md](security.md#run_command-isolation) |
| `isolation.bwrap_path` | `/usr/bin/bwrap` | Absolute path to bubblewrap; `PATH` is never searched |
| `isolation.read_only_paths` | `[]` | Extra absolute directories mounted read-only (toolchains outside `/usr`). `/`, your home directory and its parents are refused |
| `isolation.allow_network` | `false` | Share the host network with sandboxed commands |

The core set also includes `ask_user`, bounded `local_context`, and local
`tool_search`. `local_context(kind="clipboard")` always enters the sensitive
read approval flow under the default policy; its other kinds (`time`, `system`,
`workspace`, `processes`, `recent_files`) are bounded local reads that run
without approval. `local_context(kind="time")` returns the authoritative
current local and UTC time from a local clock — no network call, no shelling
out — so models can retrieve the current or a relative date instead of
guessing. None of these tools enables another tool or grants permission.

### `tools.sequential_thinking`

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Offer the `sequential_thinking` planning tool while tools are on: numbered thoughts with revisions and branches, kept in memory for the current conversation or `/agent` run only (at most 64 thoughts). Off by default because small local models tend to spend their tool budget on it. It is meant for models **without built-in reasoning**: with a thinking model and reasoning on (`/think on`, `chat.reasoning`), every call is a second, visible layer of planning on top of the hidden one, and each costs a full model turn. See [tools-architecture.md](tools-architecture.md#sequential_thinking). |

### `tools.guardrails`

Hardens the workspace tools. Every protection defaults **on**; set one
`false` only to loosen it. Use `/tools check "<command>"` to preview how a
command line would be classified, and `/tools list` / `/tools inspect
<name>` to review each capability's safety class and approval policy. See
[security.md](security.md):

| Key | Default | Meaning |
| --- | --- | --- |
| `block_git_dir_writes` | `true` | Reject `write_file`/`edit_file`/`create_directory`/`move_file` into `.git` (a written hook would run on your next git command) |
| `block_symlink_escape` | `true` | Reject paths whose symlinks resolve outside the workspace root |
| `protect_secret_files` | `true` | Reject writes into key-material directories (`.ssh`, `.gnupg`) |
| `protect_shell_startup_files` | `true` | Reject writes to shell startup files (`.bashrc`, `.zshrc`, `.profile`, `config.fish`, …) |
| `require_approval_for_secret_reads` | `true` | `read_file` of likely secret files (`.env`, `*.pem`, `*.key`, `id_rsa`, …) asks first |

### `tools.no_progress`

Blocks repeated calls individually when they have produced no new evidence
(an unchanged result), in both ordinary tool-enabled chat and `/agent on`.
Fresh calls in the same batch still execute and results retain their original
order. Legitimate repetition — polling, pagination, retries — never trips it,
since any change in the result resets the count. See
[agent-loop.md](agent-loop.md#repeated-tool-calls-and-no-progress-detection):

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `true` | Master switch. Set `false` to revert to pre-v1 pass-through behavior if this produces a false positive in practice |
| `threshold` | `3` | Consecutive no-new-evidence repeats of the same call allowed before the next one is blocked |

`local_context` reads (including `kind=time`) are volatile and are not
permanently blocked by this ledger; normal tool-round and agent-run budgets
still bound polling.

### `tools.discovery`

Progressively discloses large connected MCP catalogs to reduce schema overhead
for small local models. The full eligible catalog remains controller state;
only the visible snapshot is sent to the provider and mirrored by the HTTP tool
registry. A bounded names-only directory remains in the system prompt so the
model knows which connected services and capabilities exist without receiving
every schema. Discovery is capability lookup, not authorization.

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `true` | Enable progressive disclosure for large catalogs |
| `threshold` | `16` | Keep all eligible tools visible while the total catalog is at or below this size; above it, hide undisclosed MCP tools first |
| `max_results` | `5` | Maximum matches one `tool_search` call can disclose; the hard safety cap is 8 |

Disclosures are bounded to the current human task. Agent retries within that
task may retain them; a new human request clears them. Disabled, disconnected,
or unregistered tools are never searchable, and disconnecting an already
disclosed server removes its schemas immediately. Search results include
`total_matches` and explicitly identify a bounded shortlist as truncated.
Before retaining a returned dynamic schema, llmtui checks that the next normal
request can fit it under the active context strategy and response reserve. A
context-bound result leaves `tool_search` visible and asks the model to refine
the query instead of advertising an unavailable schema.
Several searches may share one search-only batch; all are validated first and
one invalid search rejects the batch atomically. Discovery mixed with an
executable call is always rejected.

For a moderate stable catalog and a small model that cannot reliably perform
discovery, raising `threshold` above the total eligible tool count keeps every
schema visible (for example, `48`). This uses more context and affects all MCP
servers; keep the default for large catalogs. It changes visibility only:
per-server `approve: auto` separately skips human confirmation and should be
used only for a fully trusted server and all of its advertised side effects.

### `tools.web`

Optional web tools (`web_search` via DuckDuckGo — no API key — and
`web_fetch`, which returns one page as readable Markdown, and
`web_research`, which searches, reads several pages and returns cited
notes). Off by default; toggle per session with `/web on`. `web_search` runs
automatically; `web_fetch` asks for approval per URL and `web_research` once
per request. See the README's "Web tools" section
and [security.md](security.md):

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Master switch (or `/web on` per session) |
| `max_results` | `5` | Search hits returned per `web_search` call |
| `max_page_kb` | `128` | Fetched page content cap sent to the model |
| `timeout` | `20s` | Per-request limit for searches and fetches |

### `skills` and `plugins`

Declarative task-instruction packages and the plugin packages that
contribute them. Documented in detail in [skills.md](skills.md).

| Key | Default | Meaning |
| --- | --- | --- |
| `skills.enabled` | `true` | Master switch for discovery and activation |
| `skills.paths` | `[]` | Extra skill search directories |
| `skills.expose_catalog_to_model` | `true` | Offer tool-capable models a compact catalog plus the `skill_load` tool (requires `/tools on`) |
| `skills.max_active` | `8` | Concurrently active skills |
| `skills.max_skill_kb` | `64` | Per-skill file cap; oversized skills are rejected, never truncated |
| `skills.max_total_active_kb` | `256` | Combined active skill content cap |
| `plugins.paths` | `[]` | Extra plugin search directories |
| `plugins.enabled` | `[]` | Plugin IDs (or `<id>@sha256:<digest>` pins, required for workspace plugins) enabled at startup (`/plugins enable` adds more per session) |

### `rag`

Optional local workspace index and keyword retrieval, off by default.
Indexing skips likely secret filenames and high-confidence secret content;
retrieved snippets are sent to the configured model provider as prompt
context. Documented in detail in [rag.md](rag.md).

### `mcp`

Optional Model Context Protocol servers, off by default. Servers connect
over stdio only on an explicit `/mcp connect`. Documented in
[mcp.md](mcp.md).

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Master switch; a server runs only when this and its own `enabled` are true |
| `servers.<name>.enabled` | `false` | Enable one declared server |
| `servers.<name>.transport` | — | Wire protocol (`stdio`) |
| `servers.<name>.command` / `args` | — | Command to launch the server |
| `servers.<name>.env` | — | Environment for the server; supports secure `env:NAME` and `file:/path` references; values redacted in `/mcp inspect`, never logged |
| `servers.<name>.approve` | `ask` | `ask` or `auto` for the server's tool calls |
| `servers.<name>.timeout` | `30s` | Per-call timeout |

### `personal_apps`

Optional Apple Mail/Calendar integration on macOS, off by default. Enabling
it in config grants nothing by itself: an empty account/calendar allowlist
authorizes no content, and a human still has to run `/personal-apps connect
mail|calendar` before the model can call any read operation. Mutations
(moving mail, saving a draft, creating or updating an event) additionally
require `mutations.enabled` and, per attempt, a human approval bound to one
exact prepared plan — never covered by `/tools auto` or a standing "always
allow" grant. See the personal-apps integration plan under
`.claude/tasks/plans/` for the full design.

For setup, Calendar companion installation, passive diagnostics, privacy, and
the supported mutation boundary, see [personal-apps.md](personal-apps.md).

Mail has a real adapter on darwin builds (`mail_search`, `mail_read`,
`mail_accounts`, `mail_mailboxes`), talking to Apple Mail through a fixed,
embedded JXA script over `osascript`. Calendar reads use the separately
installed EventKit companion when `calendar.helper_path` is configured;
otherwise every `calendar_*` operation reports `unsupported_operation`.

Mutations also have real adapters now — Mail's `mail_move`/`mail_set_read`/
`mail_set_flag`/`mail_save_draft` over the same JXA bridge, Calendar's
`calendar_create_event`/`calendar_update_event` over the same EventKit
companion — gated on `mutations.enabled` on top of each adapter's own gate.
Every mutation re-reads its target immediately before applying and compares
it against the state observed when it was last read (an approval bound to
stale state is refused, not silently applied to whatever the item has
become), and Slice 5's write-ahead journal records an approved mutation's
identity before it runs, so an interrupted or unknown effect is never
retried automatically across sessions or workspaces. `set_read`/`set_flag`
are simple property assignments; `move`, `save_draft` and the two calendar
mutations have not yet been exercised against a real Mail/Calendar (the
calendar side is a Swift EventKit companion, and it does compile/type-check
against the real framework — see `native/personal-apps-calendar/main.swift`
— which the JXA move/save_draft paths have no equivalent static check for).
Treat these four as unverified until tested on a disposable account.

`mail.allowed_accounts` takes each account's **native identifier**, not its
display name — Apple Mail account objects have a stable UUID
(`00000000-0000-0000-0000-000000000000`-shaped) distinct from the
human-readable name shown in Mail.app, and that UUID is what scope matching
compares against. There is currently no command that prints it; the most
direct way to find it today is a one-off read-only script, for example:
`osascript -l JavaScript -e 'Application("Mail").accounts().map(a => a.name() + " => " + a.id())'`.
Mailbox scoping (`allowed_mailboxes`, when added to config) will similarly
use the resolved path Mail reports, not a name you type in. Mail allows two
sibling mailboxes with the identical display name and gives them no stable id,
so llmtui cannot tell them apart later. It says how many there are, but they
cannot be selected, and an account with several mailboxes named Inbox is not
searched as a whole, until you rename them in Mail.

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Master switch; registers the `personal_apps` tool when true |
| `mail.enabled` | `false` | Enable the Mail adapter |
| `mail.allowed_accounts` | `[]` | Native mail account UUIDs in scope (see above); empty means no mail account is authorized |
| `calendar.enabled` | `false` | Enable the EventKit Calendar adapter; it remains inert until explicitly connected |
| `calendar.allowed_calendars` | `[]` | Native calendar identifiers in scope; empty means no calendar is authorized |
| `calendar.helper_path` | `""` | Absolute path to the separately installed EventKit companion. Empty means calendar reads remain unsupported; llmtui never searches `PATH`, downloads, or compiles it at runtime. See `native/personal-apps-calendar/README.md` for a source-build helper. |
| `mutations.enabled` | `false` | Allow `change_prepare`/`change_apply` and wire the Mail/Calendar mutation adapters (gated further by `mail.enabled`/`calendar.enabled`); every apply still needs a fresh human approval bound to one exact plan |
| `mutations.ledger_path` | user config dir + `/llmtui/personal-apps` | Absolute user-level journal directory; `~` is accepted. It stores only digests and outcome categories, never mail/calendar content, addresses, raw arguments, or model call IDs. |
| `limits.*` | see below | Bounds passed straight to the domain package's own defaults (`read_timeout` 15s, `mutation_timeout` 30s, `page_size` 25, `max_page_size` 100, `max_messages_per_read` 10, `max_body_bytes` 32768, `max_result_bytes` 131072, `max_scan_candidates` 1000, `max_calendar_days` 31, `max_changes_per_plan` 25) |

### `tool_registry`

Optional read-only HTTP discovery for agent hosts and other clients that need
the exact native tool schemas llmtui will attach to its next provider request.
It is disabled by default and exposes only `GET /api/v1/tools`; it cannot call
tools or bypass approvals. See [tool-registry.md](tool-registry.md).

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Start the registry with the chat TUI |
| `listen` | `127.0.0.1:7834` | TCP listen address; unauthenticated listeners must be loopback |
| `token_env` | empty | Environment variable containing a bearer token; required for non-loopback listeners |
| `shutdown_timeout` | `5s` | Grace period for in-flight registry requests when the TUI exits |

The snapshot changes with session state. `/tools off`, `/web off`, loss of
native-tool support, and MCP disconnect/disable remove affected schemas. After
`/mcp connect <server>` completes its MCP `tools/list`, a small catalog's
prefixed `mcp__<server>__<tool>` schemas appear immediately. In a large catalog,
only task-locally disclosed matches appear. In both cases the registry response
and each subsequent native LLM request use the same visible snapshot.

### `cache`, `memory`, `prompt`, `context`, `network`

Documented in detail in [cache.md](cache.md), [memory.md](memory.md),
[prompt-composition.md](prompt-composition.md), and
[context-management.md](context-management.md). The opt-in Laya
`decision_engine.*` keys (off by default) are documented in
[decision-engine.md](decision-engine.md).

`prompt.fresh_runtime_context` (default `auto`) places a turn's first-request
runtime context: `message` keeps the system message identical across turns so
a prompt cache survives from one task to the next (needs a chat template that
accepts two consecutive user messages; LM Studio with Gemma 4 and gpt-oss
does), `system` keeps it in the system message, and `auto` uses `message` for
the embedded provider only. See [prompt-composition.md](prompt-composition.md).

`context.timezone` (default `""`) selects the zone reported by
`local_context(kind="time")`. Empty uses the system-local zone. A non-empty
value must be a valid IANA name such as `Europe/Prague`; an unloadable name is
reported by `llmtui doctor` and makes `kind=time` return a clear error rather
than silently falling back to UTC. Windows has no standard IANA mapping, so
without an override the result carries the zone abbreviation and numeric UTC
offset but omits the IANA name.

Network:

```yaml
network:
  # Inactivity timeout: the maximum wait for the *next* streamed token. It
  # resets on every token — and on reasoning activity — so a model that keeps
  # producing output is never cut off, however long the full answer is. Only
  # a genuine stall trips it. See docs/providers.md.
  timeout: "120s"
  connect_timeout: "10s"   # connection-attempt timeout
  retry:
    enabled: true          # retries only transient network errors
    max_attempts: 2
    backoff: "750ms"
```

`network.timeout` is the value to raise for a slow model with a long pause
before its first token (a cold load, or lengthy thinking that produces no
tokens at all). Set it in the file, or without a config file via
`LLMTUI_NETWORK_TIMEOUT=600s`, or per run with `--config`. Precedence is the
usual flags > env > file > defaults, so an env var overrides the file.

### `templates` and `model_profiles`

`templates` are reusable conversation presets (`/template use <name>`):
`description`, `system_prompt`, `prompt_mode`, `temperature`. Custom
`model_profiles` match by model-ID substring and are checked before the
built-ins (`/profile list`). If several of them match, the longest matching
pattern wins, then the first profile by name.

Keep profile matches lowercase and set `context_window` to the context size
actually loaded by the server, not automatically to the model's advertised
maximum. A generalized non-reasoning local-model profile looks like this:

```yaml
model_profiles:
  local-gemma-12b:
    match: ["vendor/gemma-12b", "gemma-12b"]
    context_window: 65536
    preferred_temperature: 0.2
    supports_json_mode: true
    prompt_style: direct
    reasoning_hint: false
```

`reasoning_hint` only controls the helper text added to the prompt. It does
not set `/think`. Keep `chat.reasoning: auto` to omit `enable_thinking` for
non-reasoning models; use `/think on|off` only as a session override for a
backend and model that support it.

### `ui` and `privacy`

`ui.theme` (`claude_inspired` (default), `midnight`, `forest`, or `hud`), `ui.markdown`,
`ui.math.enabled`, and `ui.show_reasoning` are honored today. `show_reasoning`
defaults to `true` and can be changed for the current session with
`/thoughts show|hide`; it affects only presentation and does not enable or
disable model reasoning.

`ui.math.enabled` (default `false`) turns on terminal rendering of LaTeX-style
math found in Markdown answers: `$…$` and `$$…$$`, and the `\(…\)` and `\[…\]`
forms many models write, become Unicode (`≈`, `m³`, `α`, fractions, roots,
binomials) before Glamour renders the Markdown. It is display-only —
provider messages, history, prompts, and cache keys are untouched — and has no
effect unless `ui.markdown` is also `true`. Toggle it for the current session
with `/math on|off`. Currency (`$100`), escaped dollars (`\$100`), inline code,
and fenced code blocks are left alone; an expression that cannot be rendered
safely (including inside a Markdown table cell) is kept as its original LaTeX.

`ui.show_usage_chart` controls the persistent usage sparkline when the terminal
has room for it. `ui.show_token_stats` controls session-token and speed
telemetry in the status area. `ui.compact_mode` forces compact status and
attachment chrome at every terminal width. `ui.provider_probe` (default `true`)
lets the `/providers` dialog check each configured provider (health and model
list, 3 s timeout, two at a time) while it is open — only configured
endpoints, never at startup, embedded checks are stat-only; `false` shows the
dialog without contacting anything, and `r` rechecks. `use_nerd_font` remains reserved;
`animations` controls live spinner animation. The
`privacy` section is declarative — the behaviors it describes (local-first,
key redaction) are hardcoded and not configurable off; see
[security.md](security.md).

## Explicit harness experiment flags

Harness experiments add no YAML/environment configuration hierarchy. Existing
changed-flags > environment > YAML > defaults precedence continues to resolve
the provider/model and chat sampling used by explicit proposal requests.
`harness run` defaults to offline fixture simulations; `--model-proposals`
explicitly permits two tool-free requests through that effective provider.
An explicit `harness adopt ID` selects guidance privately; only a subsequent
`chat --experimental-harness` uses it during `/agent`. No ordinary startup
reads experimental state. `--harness-state-dir DIR` overrides the private
state location (default: `harness/` beside the selected config, or under the
default config directory). Config files and workspace sources are never edited
by activation. See [harness-experiments.md](harness-experiments.md).
