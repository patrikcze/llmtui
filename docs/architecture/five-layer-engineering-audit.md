# Five-layer agent engineering audit

Baseline: `76f419877e784889efad6db09088cd3afabbd513` (`master`, clean tree),
the same commit the external review referenced. Environment: macOS arm64,
Go 1.27.4. Scope: the Go program. The Apple apps in `macos/setup` have their
own tool loops and gain nothing from this work.

Baseline gates, all passing on the unmodified tree: `make check`
(golangci-lint ran, 0 issues), `go test -count=1 ./...`, `go vet ./...`,
`govulncheck ./...`. Native inference and Laya model tests are opt-in and were
not run.

This was a targeted audit. It traced the paths named below; it is not a claim
that nothing else is wrong. The earlier
[harness hardening audit](llmtui-agent-harness-hardening.md) holds the
admission-to-stop transition table, which was spot-checked, not re-derived.

## Status by layer

| Layer | Status at baseline | After |
| --- | --- | --- |
| Prompt | Implemented | Unchanged |
| Context | Partial | Fenced result bounding added; HTTP capacity discovery still missing |
| Harness | Application guardrails only | Opt-in strict isolation on Linux |
| Loop | Implemented | Unchanged |
| Graph | Missing | Pure validator and scheduler; not executable |

### Prompt

`internal/prompt/compose.go` keeps system, project, skill, RAG, memory, entity
and runtime sections separate, with the raw user message last.
`internal/untrusted.Frame` frames untrusted data
(`TestFrameUsesCollisionSafeMatchingBoundaries`). No failure was reproduced, so
no wording changed. Framing is defence in depth; tools are authorized by
approval and admission code, not by prompt text. Not added here: a new
injection corpus.

### Context

Confirmed and fixed:

- **C1. Fenced tool results were never bounded.**
  `tui/tool_result_budget.go` returned early for calls without an ID. Three
  200-line reads on an 8k window failed with `request overhead is too large`
  (system/user prompt 10943). Regression:
  `TestOversizedFencedBatchCompletesInSmallWindow`.
- **C2. A fenced result round could read the response cache** in ordinary
  tool-enabled chat, unlike a native continuation, so a cached reply's tool
  blocks could be parsed again. Found while fixing C1. Approval still applied.
  Regression: `TestFencedResultRoundBypassesCache`.

Found in review of this change and fixed before merge: the first version
counted turn messages that were still in the request and cut a batch even when
no cut could keep the user's request
(`TestFencedBatchIsNotCutWhenTheTaskCannotFitAnyway`).

Confirmed and open:

- **C3. No HTTP provider discovers context capacity.** `contextWindowFor` uses
  the configured override, then provider capabilities, then the model-name
  profile, then 8192. Embedded reports its effective length; the Ollama and
  OpenAI-compatible adapters read no `num_ctx`, `/props` or slot metadata. A
  profile value (up to 262144) is a model maximum and can exceed what the
  server admits per sequence. Workaround:
  `context.max_context_tokens`. Fixing it needs each backend's real semantics
  verified against live servers, which this work did not do.

### Harness

- **H1. `run_command` has no OS boundary** (`tools/tools.go`, `sh -c` /
  `cmd /C`). Approval, classification, path checks and a sanitized environment
  are admission and hygiene. Addressed by opt-in strict mode on Linux.
- **H2. Open, from the earlier audit (its H5):** an MCP stdio write already in
  flight does not observe cancellation (`mcp/stdio.go`). Unchanged for the
  reason given there.

#### Threat model for strict mode

In scope: a malicious or compromised repository script, or a command a model
was talked into, run by a normal user. It should not read or write host files
outside the workspace, reach the network, see credentials in the environment,
leave processes behind, or plant git hooks.

Out of scope: kernel or administrator compromise, resource exhaustion,
secrets stored inside the workspace, and later unisolated execution of files
the command wrote. Trusted: the kernel, bubblewrap, the host `/usr`, and
llmtui itself including its native libraries.

Two further defects in the new code were found in review and fixed before
merge. A command in a workspace without `.git` could create it as a symlink;
the next command's read-only mount of `.git` then failed and strict mode
refused everything after it (`TestEnforcedSymlinkedGitDir`,
`TestBwrapArgsRefusesSymlinkedGit`). In the task graph, a node labelled `read`
that named `run_command` needed no approval and was retryable
(`TestReadLabelCannotHideAMutatingTool`).

#### Alternatives considered

| Option | Result |
| --- | --- |
| bubblewrap | Chosen: namespaces, no new Go dependency, no process-model change |
| Landlock and seccomp | Needs a self re-exec helper because Go cannot run code between fork and exec; Landlock does not restrict all network traffic |
| `SysProcAttr` namespaces | No filesystem view without mount setup in the child |
| macOS `sandbox-exec` | Deprecated; not offered as a guarantee |
| Windows Job Objects / restricted tokens | Job Objects do not confine files or network; a token or AppContainer runner is separate work |
| Docker | Needs a daemon, images and effectively root-equivalent access |

### Loop

`internal/agent` (state machine, criteria, proof, yield), `agentverify` and
`tui/agent_loop.go` were left alone. The earlier audit's fixes for partial-read
proof and per-episode request ceilings are present with their tests
(`TestVerificationCannotOverrideRequiredReadCoverage`,
`TestAgentEpisodeCeilingBoundsPreStreamAttempts`). No new defect was confirmed
and no new loop tests were added.

### Graph

No DAG orchestration existed. See
[ADR 0018](decisions/0018-bounded-task-graph.md) for the design, state
transitions, alternatives and how the TUI executes it.

## Ownership, migration, rollback

| Change | Owner | Persisted state | Rollback |
| --- | --- | --- | --- |
| Fenced bounding | `internal/tui` | none | revert the commit |
| Strict isolation | `internal/isolation`, launched by `internal/tools` | none; one new config block | `tools.isolation.mode: off`, or revert |
| Task graph | `internal/taskgraph`, `internal/tui/graph_*.go` | optional checkpoints under `graph.path`; one new config block | `graph.enabled: false` (default), or revert |

No saved session, agent-run or cache format changed.

Unrelated observation: `docs/architecture/decisions` has two ADRs numbered
0013. They were not renumbered.
