# Five-layer agent engineering: implementation report

Baseline `76f4198`; branch `feat/five-layer-agent-engineering`; last code
commit `0af6cb5` (later commits change docs only). Findings, threat model and
test plan: [five-layer-engineering-audit.md](five-layer-engineering-audit.md).

## Delivered

1. **Fenced tool results are bounded to the context budget** and keep the
   user's request in the request (`internal/tui/tool_result_budget.go`).
   Fenced result rounds bypass the response cache (`internal/tui/pipeline.go`).
2. **Opt-in strict isolation for `run_command` on Linux**
   (`internal/isolation`, `tools.isolation.*`, an `llmtui doctor` section).
3. **Opt-in task graphs** (`internal/taskgraph`, `internal/tui/graph_run.go`,
   ADR 0018): a planned, approved, serial graph of verified runs, driven by
   `/graph` ([task-graphs.md](../task-graphs.md)), with stale-result
   detection between nodes. Tested with a scripted provider and one live
   smoke run.
4. **Per-sequence context capacity discovery** for Ollama, LM Studio,
   llama.cpp server and vLLM (`internal/provider/*/context_capacity.go`,
   [provider-capability-matrix.md](provider-capability-matrix.md)). Uncertain
   capacity is reported as unverified rather than guessed; a model loaded on
   first use is probed again after the first reply.
5. **Regression tests** for prompt injection and the verified loop, and one
   framing fix they exposed (`internal/untrusted/frame.go`).

With default configuration the only behaviour changes are item 1 and the new,
inert `/graph` command.

## Evidence (measured)

| Check | Environment | Result |
| --- | --- | --- |
| `make check`, `go test -count=1 ./...`, `go vet`, `golangci-lint`, `gofmt`, `govulncheck` | macOS arm64 | pass |
| `go build ./...`; vet of isolation, tools, taskgraph | cross: linux/amd64, linux/arm64, windows/amd64 | pass |
| `go test -count=1 ./...` with `LLMTUI_TEST_BWRAP=1` | Linux arm64 container, bubblewrap 0.12.0, unprivileged user inside a privileged container | pass |
| `go test -race` | `internal/taskgraph`; the CI subset via `make check` | pass |
| `FuzzDecode`, 20 s | macOS | no failure |
| Fenced regression before the fix | macOS | failed as described in the audit |

Enforcement tests check effects from outside the sandbox: host read and write
through absolute, relative, symlink and `/proc/1/root` paths; `.git` writes;
environment and file-descriptor leakage; a host loopback listener, with a
positive control under `allow_network`; and detached children after exit and
after timeout.

Task graph tests drive the TUI with a scripted fake provider. Besides the
execution rules, they cover: a file changed, removed or redirected out of the
workspace after a node read it (read node reruns or fails, write node is never
replayed, consumers blocked); changes no unfinished node depends on (ignored);
a denied write (node fails, consumer blocked, sibling runs, nothing written);
approval bound to the exact plan, including a checkpoint edited on disk;
`json` and `file` outputs and dangling inputs refused at planning; and resume
from every checkpoint of a read-write-report run, plus a cancelled run.

## Live smoke run

One session on 2026-12-10: LM Studio on macOS arm64, `google/gemma-4-e2b`
(MLX, 4-bit, 131,072-token context loaded), native tools,
`agent.verifier.mode: adaptive`, a throwaway config and workspace. This is a
smoke run, not an evaluation: one small model, one kind of task, a handful of
attempts.

| What | Result |
| --- | --- |
| Context capacity | First showed 8.2k: at startup the model was not loaded yet and the probe never ran again. Fixed (re-probe after the first reply); then 131.1k |
| Planning, before the planner prompt fix | 2 of 2 plans refused, repair included: file names listed as `inputs` |
| Planning, after it | 3 of 3 plans valid (4 or 3 nodes) |
| Read, read, summarise, write (4 nodes) | Complete, 4/4 verified, about 28k tokens; the write asked for approval; the summary was correct |
| `notes.txt` changed after its read node finished | Read node failed as stale (one attempt allowed), summary node blocked, the other read node unaffected |
| Working line while planning | Showed "2562047h" (no start time). Fixed |
| A user config with `chat.max_tokens: 32000` | A 4-node plan was approved, then its first node stopped on its 60k share (each request needed about 36k). Fixed: such a plan is now refused at planning, naming the setting to change |

## Not verified

- Strict mode on a bare-metal or VM Linux host, on amd64, or with a
  distribution that restricts unprivileged user namespaces (such as recent
  Ubuntu with AppArmor). The self-test should refuse there; this was not tried.
- Windows and macOS refusal of strict mode beyond the macOS unit test.
- Any live model other than the smoke run below. No fenced-protocol run
  against a real server.
- No A/B evaluation. This change claims **no** gain in task success, speed or
  token use. The fenced fix turns one deterministic failure into a completed
  turn with truncated results.
- CI's `isolation-linux` job (ubuntu-24.04, amd64 and arm64) runs the
  enforcement tests with real bubblewrap, after lifting the AppArmor
  user-namespace restriction on that disposable runner. It first checks that
  strict mode refuses while the restriction is on. A bare-metal host, other
  distributions and a non-ephemeral machine are still untested.

## Changed files

66 files against `master` (`git diff --stat master...HEAD`):

| Area | Files |
| --- | --- |
| `internal/tui` | 21: fenced bounding, graph runner (`graph_run.go`, `graph_commands.go`, `graph_freshness.go`), capacity re-probe, agent loop hooks, tests |
| `internal/taskgraph` | 8: new package (spec, run, planner, store) and tests |
| `internal/provider` | 8: capacity discovery for Ollama, OpenAI-compatible and embedded |
| `internal/tools` | 5: strict-isolation launch, `IsReadOnlyBuiltin`, tests |
| `internal/config` | 4: `tools.isolation`, `graph`, capacity overrides, schema |
| `internal/isolation` | 3: new package (bubblewrap boundary) and tests |
| `internal/untrusted` | 2: marker re-salt fix and test |
| `internal/prompt`, `internal/cli` | 1 each: injection tests; `doctor` sections |
| `docs` | 11 |
| other | `CLAUDE.md`, `.github/workflows/ci.yml` (job `isolation-linux`) |

## Not implemented

| Item | Why |
| --- | --- |
| Parallel nodes | Serial execution must exist and be proven first |
| Graph outputs other than `text`, and artifacts backed by the entity store | Node results are held in memory |
| Staleness for anything but whole-file reads by built-in tools | Partial reads, listings, searches, shell and MCP output leave no complete file version to re-check; changes during a node are seen only at the next node boundary |
| Task graph evaluation against real models | Only the smoke run above; success and false-completion rates, and graph vs. plain `/agent`, are unmeasured |
| Automatic routing of ordinary messages into graphs | Deliberately left explicit |
| Live verification of context capacity discovery beyond LM Studio | LM Studio checked in the smoke run; llama.cpp server and vLLM only against fixtures |
| Isolation on macOS or Windows; CPU/memory limits; seccomp | No validated mechanism here |
| Isolation of MCP servers and other subprocesses | Separate trust decisions |
| Interruptible MCP stdio writes (H2) | Not safe as an incidental change |

## Trying strict mode

On Linux, install bubblewrap yourself, then set:

```yaml
tools:
  enabled: true
  isolation:
    mode: strict
    read_only_paths: []   # toolchains outside /usr, e.g. a Go or Node install
```

`llmtui doctor` reports what is enforced, or why commands will be refused.
`git commit` and downloads fail inside the boundary by design. Read the limits
in [security.md](../security.md#run_command-isolation).

## Migration and rollback

Nothing to migrate. Unset or `off` keeps the previous launch path. A misspelt
`tools.isolation.mode` is a configuration error, not a silent `off`. Each of
the three changes is committed separately.
