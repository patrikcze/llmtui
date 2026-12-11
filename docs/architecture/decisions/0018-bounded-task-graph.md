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
| Shape | Fixed DAG, schema version 1 (`conditional_criteria` and `required_reads` are optional and omitted when empty, so older plans keep their digest). Bounded bytes, nodes, edges, depth, criteria, text and attempts. Stable topological order, smallest ID first. |
| Trust | A plan is untrusted. Unknown fields are rejected. It names tools from the caller's allowed set only and cannot approve itself or add budget. A node labelled `read` may name only tools the caller lists as read-only; the label alone proves nothing. |
| Approval | A plan with a `write` or `external` node runs only when the approved digest equals the plan's digest. This approves the plan, never a tool call. |
| Success | Only the executor's outcome counts: a verdict; for every mandatory criterion, evidence that it was satisfied; for every conditional criterion (`conditional_criteria`), that evidence or a `not_applicable` verdict; every required read (`required_reads`) delivered in full; every declared output with its type and digest; within limits and deadline. A verifier calling a mandatory criterion not applicable is a failure, never a pass. |
| Verdicts | The per-criterion statuses (satisfied, failed, pending, not applicable) cross from the agent run to the graph unchanged, with the verifier's bounded, redacted note, and stay on the node whatever its outcome. A failure carries a code: `mandatory_criterion_not_applicable`, `criterion_unmet`, `required_read_missing`, `required_source_unavailable` or `output_missing`. |
| Sources | A required read is proven by the read windows `read_file` delivered, unioned within one source version (the kernel's exact-read rule), never by model text. A definitive read failure (`not_found`, `safety_block`) on a required file fails the node, even when the run ended asking for input. |
| Failure | A required failure blocks its consumers. Independent branches continue. Completion means every required node succeeded. |
| Retry | `failed` read-only nodes only, except `required_source_unavailable`. Unavailable verification never reruns a node. Mutating nodes are never replayed. |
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

Acceptance outcomes of one attempt:

| Agent run ended | Graph sees | Node becomes |
| --- | --- | --- |
| done, mandatory criteria satisfied, conditional ones satisfied or not applicable, required reads delivered | accepted | `succeeded` |
| done, a mandatory criterion not applicable | `mandatory_criterion_not_applicable` | `failed` (read: retried while attempts remain) |
| done, a required read not delivered in full | `required_read_missing` | `failed` |
| any, a required read failed definitively and was never delivered | `required_source_unavailable` | `failed`, never retried: another attempt cannot make the file appear |
| needs user input, no definitive source failure | — | `waiting_for_input`; no prompt opens |

Tests: `TestGraphAcceptanceSemantics`, `TestGraphMissingMandatorySourceFailsItsNodeOnly`,
`TestGraphMandatoryCriterionJudgedNotApplicableFails`,
`TestGraphFabricatedContentAfterAFailedReadIsNotAccepted`,
`TestGraphPartialReadDoesNotSatisfyARequiredRead`,
`TestGraphNodeWithAnUnavailableRequiredSourceFailsInsteadOfWaiting`,
`TestGraphNodeNeedingInputNeverOpensAPicker`,
`TestGraphUnavailableRequiredSourceIsNotRetried`.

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
   tool is rejected before every other batch handler, with a refusal that lists
   the node's tools; the node's tool guidance and schema descriptions name only
   those tools (`graphNodeToolInstructions`, `tools.NodeInstructions`,
   `tools.NodeSpecDescription`), while ordinary chat keeps its guidance byte
   for byte;
3. request, token and tool-call limits apply at admission, executor and
   verifier alike, whatever `agent.enforce_budgets_live` says;
4. entity context and memory promotion are off, and under strict
   `run_command` isolation MCP tools are neither offered nor admitted, because
   MCP servers run outside that sandbox;
5. success needs a completed run that a semantic verdict or mechanical proof
   accepted, and then the graph's own acceptance check (see Decision);
6. a needs-input stop opens no question prompt; the graph records it;
7. a mutating node is dispatched only after its `running` checkpoint is saved.

A node's run is never written to the agent run store: resumed there, it would
have every tool, no node limits and no plan approval. Its `Request` is the
approved objective alone, because kernel rules read it for intent; the executor
and verifier get the brief. A `read` node is not asked for a file-write receipt.

The controller replaces the planner's per-node limits with an even share of the
run budget before the plan is shown, so the digest covers them. Outputs are
`text` only; bodies stay in memory.

Checkpoints are schema version 2: version 1 plus node assessments, delivered
required reads and failure codes. Version 1 files still restore, because their
successes were accepted only with evidence for every criterion and their plans
cannot hold the new fields; a version 1 file that claims a version 2 field is
corrupt. A restored success is re-checked against the acceptance rules.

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
