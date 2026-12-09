# ADR 0018: A bounded, fixed task graph above the one kernel

Status: Accepted for `internal/taskgraph`: validation, scheduling, the
tool-free planner request and checkpoints. Execution and any user command are
**not** implemented.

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
| Staleness | Invalidation clears the node and its descendants. Read-only nodes rerun; mutating nodes block for reconciliation. |
| Budget | A node's whole limit must fit before dispatch; actual use is charged after. |
| Concurrency | One node at a time. |
| Data flow | A node receives only the artifact references it declares. No transcripts or bodies. |

```
pending -> running -> verifying -> succeeded
                  \-> failed (read, attempts left -> pending)
                  \-> blocked | waiting_for_input | cancelled | interrupted
                  \-> budget_exhausted | verification_unavailable
```

## What an executor must provide before this can be wired

`Executor` is the seam. A real one has to:

1. run each node as one verified agent run through `startVerifiedRun` and the
   existing kernel, without a second tool path or a copied TUI model;
2. restrict the offered **and** admitted tools to the node's list at dispatch,
   not only in the prompt;
3. enforce the node's request, token and tool limits at admission, and charge
   contract and verifier requests to them;
4. isolate each node's history from the conversation and from other nodes;
5. map the kernel's criteria and receipts to `Outcome.Evidence`.

Wiring also needs a plan view with approval. A checkpoint is untrusted when
read back: the budget and approval come from live policy, a run saved under
strict isolation does not resume without it, and a plan whose text looks like
it holds a secret is not saved at all.

## Alternatives

- **A workflow framework or Python orchestrator.** Rejected: new dependency,
  second execution path.
- **Parallel workers by copying `tui.Model`.** Rejected: shared mutable state,
  two approval owners.
- **Model-chosen next step at run time.** Rejected for v1: unbounded growth and
  no plan to approve.

## Rollback

Delete `internal/taskgraph`. Nothing imports it.
