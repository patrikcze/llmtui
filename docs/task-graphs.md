# Task graphs (`/graph`)

A task graph runs one task as a few ordered steps, for work such as several
independent analyses followed by a synthesis. It is opt-in and experimental:
its behaviour with real local models has not been evaluated.

Task graphs exist only in the terminal app (`llmtui`). The macOS settings app
and the iOS app do not have them.

Each node is one verified agent run, the same kernel `/agent` uses. The graph
only decides the order. See
[ADR 0018](architecture/decisions/0018-bounded-task-graph.md).

## Use

| Command | Effect |
| --- | --- |
| `/graph on` / `off` | Enable or disable for this session (`graph.enabled` sets the default) |
| `/graph plan <task>` | One tool-free model request proposes a plan; nothing runs |
| `/graph approve <digest>` | Run the shown plan; give at least 8 characters of its digest |
| `/graph` / `status` | Plan, node states, satisfied criteria and budget use |
| `/graph cancel` | Discard a plan under review, or stop the running graph |
| `/graph resume [id]` | Reload a saved run; it must be approved again |

Esc and Ctrl+C also stop a running graph. Ordinary messages are never turned
into graphs, and a message typed while a graph runs waits in the queue.

## Requirements

- `agent.verifier.mode` must be `adaptive` or `always`. A node that no
  verifier judged is never a success.
- A node gets only the tools its plan lists. Write and command tools need
  `/tools on`; every call still follows `tools.approve`. Approving a plan
  approves no tool call.
- A node's prompt names only its own tools and says that other steps of the
  plan do the rest; no tool description points it at a tool it lacks. If it
  asks for another tool anyway, the refusal lists the tools it has. The
  planner gets a one-line summary of each built-in tool, and is told that
  `web_search` returns snippets only, so a node that must read a page also
  needs `web_fetch` or `web_research`. Check each node's tools before
  approving: a plan that leaves one out cannot be fixed mid-run.
- With `tools.isolation.mode: strict`, nodes never get MCP tools: MCP servers
  run outside the `run_command` sandbox. A plan naming one is refused at
  approval, and a call is refused if strict mode is turned on mid-run.

## What a node can and cannot do

- It sees its objective, the overall goal, and the results of the nodes it
  names as inputs, framed as untrusted data. It does not see the conversation,
  other nodes, or session entities. Memory and RAG work as in any agent run.
- It cannot ask you a question, discover tools, load a skill or look up
  entities. A node that needs an answer ends as `waiting_for_input`, and no
  question prompt opens for it.
- It produces text only. A result passed to later nodes is cut at 4 KiB.
- Nodes run one at a time.

## When a node counts as done

A node's agent run can end "done and verified" and the graph can still refuse
it. The run card shows the run; `/graph status` shows the graph's verdict,
each criterion's assessment (satisfied, failed, pending or not applicable,
with the verifier's note) and a failure code. A failed node keeps them.

- Every criterion is **mandatory** unless the plan lists its number in
  `conditional_criteria`. A mandatory criterion needs the verifier to judge it
  satisfied. If the verifier calls it not applicable, the node fails with
  `mandatory_criterion_not_applicable`. Marking every criterion not
  applicable therefore never succeeds.
- A **conditional** criterion states the condition it applies under ("if a row
  is malformed, it is named"). It may be judged not applicable. At least one
  criterion of every node stays mandatory.
- `required_reads` lists workspace files the node must read in full with
  `read_file`. Proof comes from the read windows the tool delivered, unioned
  within one version of the file, never from the answer: a partial read, a
  failed read followed by plausible text, or a report that the file is missing
  does not count (`required_read_missing`). When reading a required file fails
  because it does not exist or the guardrails refuse it, the node fails with
  `required_source_unavailable`, even if the model then asked a question.
  The plan allows no substitute, and the node is not retried: another attempt
  cannot make the file appear.
- Every declared output must exist (`output_missing`).

The planner is told to write unconditional criteria for nodes that gather a
source and to list those files in `required_reads`. Both fields are part of
the plan you approve and of its digest. A small model may still leave them
out; then only the criteria apply.

## States and limits

A failed or unverified node blocks the nodes that depend on it; the others
still run. The graph is complete only when every required node succeeded.

The budgets in `graph.*` cover the planner, every node and every verifier
request. Each node gets an even share and stops there even when
`agent.enforce_budgets_live` is off; a retry must fit in what is left. A plan
whose nodes would get too little to answer and be verified is refused.

Every request reserves its full reply allowance before it is sent:
`chat.max_tokens` for an answer or continuation, `agent.verifier.max_tokens`
for the verdict. A node with tools needs two answers and a verdict, one
without needs one of each. With `chat.max_tokens: 32000`, a 4-node plan in
the default 240000-token budget is refused, because each node's 60k share
cannot hold 2 × 32000 + the verdict. Lower `chat.max_tokens` (a few thousand
is plenty for a node) or raise `graph.max_tokens`. The check counts the
reservations only; prompts come on top, so a share that barely passes can
still run out.

Node runs are not saved as agent runs, so `/agent resume` never revives one.

### Stale results

A node's result counts as stale when a file it read in full has changed by the
time a later node needs that result. Before each node starts, those files are
hashed again, without following any path out of the workspace. A changed,
missing or redirected file makes the result stale:

- a `read` node runs again if it has attempts left; otherwise it fails and
  the nodes that need it are blocked;
- a `write` or `external` node is never run again; it is blocked until you
  reconcile the workspace yourself.

A change made by a later node of the same plan that depends on the reader,
such as an edit after a read, is expected and does not count. A change by an
unrelated node or from outside the graph does. If the workspace itself cannot
be opened, every tracked result counts as stale.

Only results that a node which can still run needs are checked. The check runs
between nodes, not during one, and it covers only whole-file reads by the
built-in file tools: partial reads, directory listings, searches, shell
output and MCP results are not tracked.

## Saving and resuming

With `graph.persist` and `privacy.store_prompts` both on, a checkpoint is
written before each node starts, under `graph.path` (files `0600`). It holds
the plan, node states, result digests, and each node's criterion assessments,
delivered required reads and failure code, never result text. A finished node
is checked against the rules above again when it is restored; one that does
not pass makes the checkpoint corrupt. Checkpoints written by v1.0.59 and
earlier (version 1) still resume. So after a restart:

- a node that was running with `write` or `external` effect stays
  `interrupted` and is not replayed;
- a `read` node that was running runs again if it has attempts left; the
  interrupted attempt counts, so on its last attempt it fails instead;
- a finished node runs again only if a node that can still run needs its
  result;
- a run you cancelled cannot be resumed.
