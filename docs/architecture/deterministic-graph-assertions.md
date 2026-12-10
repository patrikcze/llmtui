# Deterministic assertions for task graph nodes (proposal)

Status: proposal, not implemented. Regression fixture:
`TestGraphSemanticVerifierAcceptsAWrongAggregation`
(`internal/tui/graph_semantic_limits_test.go`).

## The failure

A live durable-recovery run (SIGKILL, checkpoint restore, resume) finished,
but its synthesis node miscounted:

| Region | Source | Reported |
| --- | --- | --- |
| EMEA | srv01 healthy, srv02 critical, srv06 healthy → 2 healthy, 1 critical, 0 warning | 1 healthy, 1 critical, 0 warning |

The semantic verifier judged all four criteria satisfied and the graph
accepted the report (3/3 nodes, 12/12 criteria). Recovery worked;
verification did not. The run used Qwen on a separate machine, so the same
model family wrote and judged the answer.

## Why semantic verification cannot catch this reliably

- The verifier is a model reading prose. It judges whether the answer looks
  like it meets "the counts match the region results"; it does not recount.
  Small local models are weak at exactly this kind of aggregation.
- It is usually the same model, or one of the same family, as the executor,
  so their errors are correlated. A second inference is another sample, not a
  check: it can agree with a wrong count as easily as the first one made it.
- It sees bounded views of the evidence, not necessarily every source row.
- Today the only mechanical proofs in a graph are exact-read coverage
  (`required_reads`, the kernel's exact-read rule) and declared outputs. No
  number in an answer is ever checked.

So the fixture's verdict is not a bug in one prompt. Any requirement that a
program could check should be checked by one.

## Proposal: typed, bounded, declarative assertions

A node may declare `assertions`, part of the plan and its digest, so you see
and approve them. The controller evaluates them itself, from bytes it read
through `os.Root`, after the node's run ends and before acceptance. No model
code, shell command or expression language is ever executed.

### Inputs the controller trusts

1. **Sources:** a node's `required_reads`, parsed by the controller, not the
   model. Formats: CSV with a header row (`encoding/csv`) and JSON Lines.
   Bounded: at most 1 MiB and 10,000 rows per file, 64 columns, 256-byte
   cells. The file is hashed when parsed, and that digest must equal the
   version the node read in full; otherwise the assertion is not evaluated
   and the node fails (`assertion_source_changed`).
2. **Outputs:** a node output of a new type `json`. The node must end with one
   JSON object. The controller decodes it strictly (unknown fields refused,
   64 KiB limit) against a shape the plan declares. Prose numbers are never
   scraped: a regex over the answer is exactly the brittle keyword check this
   design avoids.

### Closed assertion vocabulary

| Kind | Meaning | Example |
| --- | --- | --- |
| `count` | rows of a source matching `where` (field = literal) | healthy rows in `emea.csv` |
| `sum` | sum of a numeric field over matching rows (integers or fixed decimals, no floats) | total cost |
| `crosstab` | counts grouped by one field and split by another | status by region |
| `records` | output records equal (or are a subset of) source records on key fields | every server listed once |
| `equals` | an output field equals a literal from the plan | `"region_count": 3` |

Each assertion names its source(s), the output field it checks (a dotted path
into the `json` output, no wildcards beyond one array level), and the
comparison (`eq`, or `eq` on every cell for `crosstab`). Expected values are
always computed by the controller from the source, never written by the
planner as numbers, except `equals`.

For the failure above, the synthesis node would declare:

```json
{
  "id": "z",
  "outputs": [{"name": "out", "type": "json"}],
  "assertions": [{
    "kind": "crosstab",
    "sources": ["emea.csv", "nam.csv", "apac.csv"],
    "group_by": "region", "split_by": "status",
    "output": "counts"
  }],
  "criteria": ["the report explains the critical servers"]
}
```

with the output `{"counts": {"EMEA": {"healthy": 1, "critical": 1, ...}, ...}}`.
The controller computes `EMEA.healthy = 2`, sees 1, and fails the node with
code `assertion_failed` and a reason naming the cell, the expected and the
reported value.

Sources of a consumer node are read through its own `required_reads`, or
through declared `json` outputs of its dependencies (phase 2), never through
another node's prose.

### How it joins acceptance

- Assertions are mechanical criteria, evaluated in `missingProof` order after
  mandatory and conditional criteria: a failed assertion fails the node even
  when the verifier passed everything (`assertion_failed`), and the verifier
  cannot override it. A passing assertion does not satisfy any semantic
  criterion.
- Semantic criteria stay for what no program can check: tone, explanations,
  whether a summary is faithful. The planner is told to move every countable
  claim into an assertion and keep criteria for the rest.
- Results (each assertion, expected, reported, pass or fail) are stored with
  the node's assessments in the checkpoint and shown in `/graph status`, and
  are re-evaluated on restore only if the source digests still match.
- Validation refuses unknown kinds, fields not present in a source header,
  more than 8 assertions per node, and outputs whose declared shape cannot hold
  the asserted field.

### What it does not do

- It does not verify arbitrary natural-language answers. An unparseable or
  missing `json` output fails the node (`assertion_unparseable`); it is not
  "passed by default".
- It does not check a planner that asserts the wrong thing. You approve the
  assertions with the plan; the overlay shows them in plain words.
- It does not run code, call a shell, or add a new tool.

### Phasing

1. `count`, `sum`, `crosstab` over CSV required reads; `json` outputs.
2. `records` and `equals`; JSON Lines sources; assertions over a
   dependency's `json` output.
3. Planner guidance and a live evaluation on the models people use,
   measuring how often small models produce valid `json` outputs.

## Token accounting after recovery

### What happens today

A graph keeps one `Usage` total (`Run.used`) for budgeting. It adds:

- each node attempt's `Outcome.Used.Tokens`, which is the run's
  `PromptTokens + CompletionTokens`. Those come from provider usage, but when
  a provider reports none the session's estimate is recorded, and
  `AgentRun.RecordUsage` drops the `Estimated` flag, so the node cannot tell
  which it was;
- planner and repair requests (`Run.Charge`);
- on cancel, the active attempt's whole reservation (`Run.Cancel`), not what
  it spent;
- on restore, the interrupted attempt's whole reservation
  (`Checkpoint.ActiveReserved`, `RestoreRun`), because what it spent before
  the process died is unknown.

`/graph status` prints that single total as "used". After a SIGKILL it
overstates tokens by up to one node's share (with the defaults, ~60k tokens
for a 4-node plan, ~80k for 3 nodes), and nothing says so.

Observed: the live crash-recovery run showed 28/48 requests and
132,766/240,000 tokens, about 3.15 times the tokens of a comparable
stale-recovery run without a restart. How much of that is a reservation
charged on restore cannot be told from the status line; the checkpoint's
`used` and `active_reserved` before the kill would say. Budget enforcement is right to be
conservative; the diagnostics are wrong to present it as consumption.

### Proposed split

Keep enforcing the conservative total, but record its parts separately in
`Run` and the checkpoint:

| Part | Source |
| --- | --- |
| `reported` | provider-reported usage of finished requests |
| `estimated` | requests whose usage the provider did not report |
| `reserved` | reservations charged for attempts cancelled or interrupted before reporting |

`/graph status` would show, for example, "used 71,200 tokens: 9,800 reported
by the provider, 1,400 estimated, 60,000 reserved for an attempt interrupted
by a restart". This needs `RecordUsage` to keep the `Estimated` flag (a
separate counter on `AgentRun`), and three fields on `taskgraph.Usage` or a
sibling type in the checkpoint. An older checkpoint has only the total; it
restores as one figure labelled "not itemised (older checkpoint)".

An attempt interrupted mid-run may have consumed real tokens that were never
reported. The `reserved` figure is an upper bound for it, not a measurement,
and the label must say so.

## Backlog mapping (live evaluation, 2026-12)

| ID | Finding | Where |
| --- | --- | --- |
| GRAPH-01 | conditional criterion judged not applicable failed the node | fixed in draft llmtui#242 (`conditional_criteria`) |
| GRAPH-02 | a missing mandatory source could look fulfilled | fixed in draft llmtui#242 (`required_reads`) |
| UI-01 | transient question picker during graph execution | fixed in draft llmtui#242 |
| VERIFY-01 | semantic verifier accepted a wrong aggregation | fixture here; assertions proposed above |
| OBS-01 | measured consumption vs recovery reservations | split proposed above |

Interrupted-write recovery is covered by `TestGraphResumeNeverReplaysAnInterruptedWrite`
and `TestGraphResumeFromEveryCheckpoint` with a scripted provider. A live run
(Qwen, 2026-12-10) killed llmtui after an approved `write_file` and during its
verification: on resume the write node was `interrupted`, no write was
reissued, its consumer was blocked and the graph stayed incomplete. That is
process-crash recovery, not exactly-once execution: a reconciliation step
that lets you inspect an interrupted operation and record its outcome is a
possible follow-up, but it must never mark a mutation succeeded on its own.
