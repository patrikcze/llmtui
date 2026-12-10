# ADR 0018: A bounded, fixed task graph above the one kernel

Status: Accepted. `internal/taskgraph` holds validation, scheduling, the
tool-free planner and checkpoints; `internal/tui/graph_run.go` executes a graph
through `/graph` ([user guide](../../task-graphs.md)).

## Context

Some work splits into independent analyses followed by a synthesis. The agent
loop has one objective at a time. ADR 0001 forbids a second tool execution
path, and the TUI model that owns that path cannot be copied to get a second
worker.

## Decision

A graph is an ordering layer over verified agent runs, not a second kernel.

| Concern | Rule |
| --- | --- |
| Shape | Fixed DAG, schema version 1. Bounded bytes, nodes, edges, depth, criteria, text and attempts. Stable topological order, smallest ID first. |
| Trust | A plan is untrusted. Unknown fields are rejected. It names tools from the caller's allowed set only and cannot approve itself or add budget. A node labelled `read` may name only tools the caller lists as read-only; the label alone proves nothing. |
| Approval | A plan with a `write` or `external` node runs only when the approved digest equals the plan's digest. This approves the plan, never a tool call. |
| Success | Only the executor's outcome counts: a verdict, evidence for every criterion, every declared output with its type and digest, within limits and deadline. |
| Failure | A required failure blocks its consumers. Independent branches continue. Completion means every required node succeeded. |
| Retry | `failed` read-only nodes only. Unavailable verification never reruns a node. Mutating nodes are never replayed. |
| Staleness | Invalidation clears the node and its descendants. Read-only nodes rerun; mutating nodes block for reconciliation. The TUI records the complete file versions (path, SHA-256) a node's built-in tools read and, before each node, re-hashes those behind results an unfinished node still consumes, through `os.Root`. Partial reads, listings, searches, shell and MCP output are not tracked. |
| Budget | A node's whole limit must fit before dispatch; actual use is charged after. |
| Concurrency | One node at a time. |
| Data flow | A node receives only the artifact references it declares. No transcripts or bodies. |

```
pending -> running -> verifying -> succeeded
                  \-> failed (read, attempts left -> pending)
                  \-> blocked | waiting_for_input | cancelled | interrupted
                  \-> budget_exhausted | verification_unavailable
```

Transitions outside a single attempt:

| From | Event | To |
| --- | --- | --- |
| `succeeded` (read) | stale, attempts left | `pending` |
| `succeeded` (read) | stale, no attempts left | `failed` |
| `succeeded` (write/external) | stale | `blocked`, needs reconciliation |
| any descendant of a stale node | the same invalidation | as above, by its own effect and attempts |
| `pending` | a dependency did not succeed | `blocked` |
| `running`/`verifying` (read) | restart, attempts left | `pending` (the interrupted attempt counts) |
| `running`/`verifying` (read) | restart, no attempts left | `failed` |
| `running`/`verifying` (write/external) | restart | `interrupted`, never replayed |
| `succeeded` with an in-memory output | restart, and a `pending` node consumes it | `pending` |
| any non-terminal | `/graph cancel`, esc, ctrl+c | run cancelled; a cancelled run is never resumed |

Each row has a test: `TestGraphRerunsAReadNodeWhoseFileChanged`,
`TestGraphBlocksConsumersOfAStaleResultWithNoAttemptsLeft`,
`TestGraphNeverReplaysAWriteWhoseFileChanged`,
`TestGraphFailedPredecessorBlocksConsumersButNotSiblings`,
`TestGraphResumeFromEveryCheckpoint`,
`TestRestoreInvalidatesEphemeralProducerOnlyWhileNeeded`,
`TestGraphInterruptKeysStopEveryPhase`, `TestGraphCancelledRunCannotBeResumed`.

## How the TUI executes a graph

`Run.Execute` and `Executor` block, so the TUI does not use them. It calls
`Ready`, `Start` and `Finish` from `Update`, after each node's verified run has
ended. While a node runs, one scope (`graphNode`) changes the kernel:

1. the node starts through `startVerifiedRun`, with its criteria pinned from
   the plan (no contract request) and empty start history;
2. offered tools are filtered to the node's list, and a batch naming any other
   tool is rejected before every other batch handler;
3. request, token and tool-call limits apply at admission, executor and
   verifier alike, whatever `agent.enforce_budgets_live` says;
4. entity context and memory promotion are off, and under strict
   `run_command` isolation MCP tools are neither offered nor admitted, because
   MCP servers run outside that sandbox;
5. success needs a completed run that a semantic verdict or mechanical proof
   accepted, with every criterion satisfied;
6. a mutating node is dispatched only after its `running` checkpoint is saved.

A node's run is never written to the agent run store: resumed there, it would
have every tool, no node limits and no plan approval. Its `Request` is the
approved objective alone, because kernel rules read it for intent; the executor
and verifier get the brief. A `read` node is not asked for a file-write receipt.

The controller replaces the planner's per-node limits with an even share of the
run budget before the plan is shown, so the digest covers them. Outputs are
`text` only; bodies stay in memory.

A checkpoint is untrusted when read back: the budget and approval come from
live policy, a run saved under strict isolation does not resume without it,
and a plan whose text looks like it holds a secret is not saved at all.

## Alternatives

- **A workflow framework or Python orchestrator.** Rejected: new dependency,
  second execution path.
- **Parallel workers by copying `tui.Model`.** Rejected: shared mutable state,
  two approval owners.
- **Model-chosen next step at run time.** Rejected for v1: unbounded growth and
  no plan to approve.

## Rollback

Delete `internal/tui/graph_*.go`, their few hooks and the `graph` config
section, then `internal/taskgraph`.
