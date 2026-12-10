# Five-layer agent engineering audit

Baseline: `76f419877e784889efad6db09088cd3afabbd513` (`master`, clean tree),
the same commit the external review referenced. Environment: macOS arm64,
Go 1.27.4. Scope: the Go program. The Apple apps in `macos/setup` have their
own tool loops and gain nothing from this work.

Baseline gates, all passing on the unmodified tree: `make check`
(golangci-lint ran, 0 issues), `go test -count=1 ./...`, `go vet ./...`,
`govulncheck ./...`. Native inference and Laya model tests are opt-in and were
not run.

The findings below are as audited at baseline; the "After" column and the
notes marked *Later in this branch* record what the branch then changed.

This was a targeted audit. It traced the paths named below; it is not a claim
that nothing else is wrong. The earlier
[harness hardening audit](llmtui-agent-harness-hardening.md) holds the
admission-to-stop transition table for a single agent run, which was
spot-checked, not re-derived. Task graph node transitions, including
staleness and restart, are tabled in
[ADR 0018](decisions/0018-bounded-task-graph.md); the tests that cover each
layer are listed under [Test plan](#test-plan).

## Status by layer

| Layer | Status at baseline | After |
| --- | --- | --- |
| Prompt | Implemented | Injection regressions added; framing re-salts on a colliding marker |
| Context | Partial | Fenced result bounding; per-sequence capacity discovery for Ollama, LM Studio, llama.cpp server and vLLM, re-probed once a model loads |
| Harness | Application guardrails only | Opt-in strict isolation on Linux, tested in CI |
| Loop | Implemented | Regression tests added; no behaviour change |
| Graph | Missing | Executable via `/graph`: planned, approved, serial verified runs with stale-result detection |

### Prompt

`internal/prompt/compose.go` keeps system, project, skill, RAG, memory, entity
and runtime sections separate, with the raw user message last.
`internal/untrusted.Frame` frames untrusted data
(`TestFrameUsesCollisionSafeMatchingBoundaries`). No failure was reproduced, so
no wording changed. Framing is defence in depth; tools are authorized by
approval and admission code, not by prompt text.

*Later in this branch:* adversarial injection regressions
(`TestAdversarialInjectionsPreserveBoundariesPrefixAndRawTask`,
`TestPhase1InjectedContentCannotBypassApprovalSatisfyProofOrPromoteMemory`).
Making them able to fail exposed one defect: content holding the candidate
boundary marker was not re-salted. Fixed in `internal/untrusted/frame.go`
(`TestFrameResaltsWhenContentHoldsTheCandidateMarker`).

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
  `context.max_context_tokens`.

  *Later in this branch:* fixed. Each adapter now probes the server's
  per-sequence capacity and reports uncertainty instead of guessing
  (`internal/provider/*/context_capacity.go`,
  [provider-capability-matrix.md](provider-capability-matrix.md)). The live
  smoke run on LM Studio found that a model loaded on first use was never
  re-probed; it now is (`TestContextCapacityIsProbedAgainOnceTheModelHasLoaded`).
  llama.cpp server, vLLM and Ollama are checked against fixtures only.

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
`TestBwrapArgsRefusesSymlinkedProtectedDirs`). In the task graph, a node labelled `read`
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
`TestAgentEpisodeCeilingBoundsPreStreamAttempts`). No new defect was confirmed.

*Later in this branch:* regression tests for the loop, with no behaviour
change: `TestPhase4MultiCallToolBatchEnforcesHardToolBudgetAtAdmission`,
`TestPhase4ResumePreservesCumulativeBudgetsAndStaleEventsAreIgnored`,
`TestPhase4SemanticPassCannotOverrideFailedTestExitOrUnavailableVerifier`,
`TestPhase4StaleVerifierResultCannotCompleteTheRun`.

### Graph

No DAG orchestration existed. See
[ADR 0018](decisions/0018-bounded-task-graph.md) for the design, state
transitions, alternatives and how the TUI executes it.

## Test plan

Every test below fails if the guard it names is removed; for the ones marked
†, that was checked by breaking the guard and watching the test fail.

| Layer | What must hold | Tests |
| --- | --- | --- |
| Prompt | Untrusted text cannot leave its frame, change the system prefix, rewrite the user's message, approve a tool, satisfy proof or be promoted to memory | `internal/prompt/adversarial_injection_test.go`, `TestPhase1InjectedContentCannotBypassApprovalSatisfyProofOrPromoteMemory`, `TestFrameResaltsWhenContentHoldsTheCandidateMarker` |
| Context | Fenced results fit the window and keep the request; capacity comes from the server, not the model name | `TestOversizedFencedBatchCompletesInSmallWindow`, `TestFencedResultRoundBypassesCache`, `TestProbeContextCapacityAcrossLMStudioLlamaServerAndVLLM`, `TestProbeContextCapacityDistinguishesNumCtxFromModelMaxAndRefreshesStale`, `TestContextCapacityIsProbedAgainOnceTheModelHasLoaded` |
| Harness | Strict mode confines files, network, environment and processes, or refuses | `internal/isolation/*_linux_test.go` (CI job `isolation-linux`), `TestStrictIsolationRefusesWhereTheSandboxCannotStart`, `TestEnforcedSymlinkedGitDir` |
| Loop | Budgets are enforced at admission and across resume; a failed test or missing verifier is never a pass; stale verdicts are ignored | the `TestPhase4…` tests above |
| Graph: approval | Nothing runs before approval of the exact plan; a plan never approves a tool call | `TestGraphNeedsExplicitApprovalAndTheRightDigest`†, `TestGraphApprovalCoversOnlyTheExactPlan`†, `TestGraphWriteNodeStillAsksForToolApproval` |
| Graph: scope | A node uses only its own tools, budget and inputs; no session entities, summary or MCP under strict isolation | `TestGraphNodeCannotUseToolsOutsideItsList`, `TestGraphEnforcesNodeRequestLimit`, `TestGraphNodeDoesNotSeeSessionEntities`, `TestGraphNodeNeverSeesTheSessionSummary`, `TestGraphStrictIsolationKeepsMCPToolsFromNodes`†, `TestGraphRefusesAPlanWhoseNodesCannotAffordTheirRequests`† |
| Graph: success | Only a verified result succeeds; a denial or unverified pass never does | `TestGraphUnverifiedPassIsNotSuccess`, `TestGraphNodeAcceptedWithoutSemanticVerificationIsNotSuccess`, `TestGraphDeniedWriteFailsTheNodeAndBlocksItsConsumers`† |
| Graph: staleness | A changed, missing or redirected file invalidates results still needed; the plan's own later edits do not | `graph_freshness_test.go`† |
| Graph: restart | Resume from every checkpoint obeys the transition table; a write is never replayed | `TestGraphResumeFromEveryCheckpoint`†, `TestGraphResumeNeverReplaysAnInterruptedWrite`, `TestGraphCancelledRunCannotBeResumed`† |

Not covered by any test here: a real model's plan quality and node success
rate (one live smoke run only), and strict mode on hosts other than Ubuntu
24.04 and Debian.

## Ownership, migration, rollback

| Change | Owner | Persisted state | Rollback |
| --- | --- | --- | --- |
| Fenced bounding | `internal/tui` | none | revert the commit |
| Strict isolation | `internal/isolation`, launched by `internal/tools` | none; one new config block | `tools.isolation.mode: off`, or revert |
| Task graph | `internal/taskgraph`, `internal/tui/graph_*.go` | optional checkpoints under `graph.path`; one new config block | `graph.enabled: false` (default), or revert |

No saved session, agent-run or cache format changed.

Unrelated observation: `docs/architecture/decisions` has two ADRs numbered
0013. They were not renumbered.
