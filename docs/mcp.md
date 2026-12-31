# MCP servers (Model Context Protocol)

llmtui can connect to MCP servers over stdio, list their tools, and call
them. It is **optional and disabled by default**, and no server is ever
contacted or started unless you explicitly enable **and** connect it.

The transport is **JSON-RPC 2.0 over newline-delimited stdio**: llmtui runs
the server's command as a subprocess, performs the MCP `initialize`
handshake, then uses `tools/list` and `tools/call`.

The tool list may span several pages. llmtui reads them all within the
server's `timeout`, up to 100 pages, 2,000 tools and 16 MiB, and reports an
error instead of offering a list it knows is incomplete. It answers a server's
`ping` and declines other requests from the server. When a server stops
reading its input, the connection is closed and its process ended; a call that
was under way is reported as failed and never repeated. Run `/mcp connect`
again to use the server.

## Commands

```text
/mcp                     # same as /mcp status
/mcp status | list       # table of configured servers and their state
/mcp tools               # tools advertised by connected servers
/mcp inspect <server>    # one server's config (env values redacted)
/mcp enable <server>     # mark a server as intended-to-run
/mcp connect <server>    # launch the server and list its tools
/mcp disconnect <server> # stop the server's subprocess (keep it enabled)
/mcp disable <server>    # disconnect and disable a server
/doctor mcp              # validate MCP config
```

Typical flow: `/mcp enable files` → `/mcp connect files` → `/mcp tools`.

## Configuration

Declare servers under `mcp.servers`. Everything defaults to off:

```yaml
mcp:
  enabled: false
  servers:
    filesystem:
      enabled: false
      transport: stdio
      command: "mcp-server-filesystem"
      args: ["/path/to/workspace"]
      approve: ask # ask | auto
      timeout: "30s"
    custom:
      enabled: false
      transport: stdio
      command: "/path/to/server"
      args: []
      env:
        SERVICE_TOKEN: "env:SERVICE_TOKEN"
      approve: ask
      timeout: "30s"
```

A server runs only when **both** `mcp.enabled` and the server's own
`enabled` are true.

Environment values may be literals, but credentials should use a reference so
the secret is not stored in llmtui's YAML:

```yaml
env:
  SERVICE_TOKEN: "env:SERVICE_TOKEN" # inherit this one variable
  OTHER_TOKEN: "file:/path/to/secret" # absolute path; value stays outside YAML
```

`env:NAME` reads `NAME` from llmtui's launch environment at connect time;
`file:/path` reads a secret file and removes its final newline. A missing or
empty reference makes `/mcp connect` fail without exposing the value. Literal
values remain supported for non-secret settings and backwards compatibility.
For a direct pass-through, use the same spelling on both sides as shown above;
llmtui preserves the reference's case-sensitive environment name even though
the YAML configuration loader normalizes map keys internally.

## Tool calling

Once a server is connected (`/mcp connect <server>`), its advertised tools
become eligible whenever `/tools on` — the same switch native workspace tools
use. There is no separate toggle. Small catalogs are offered directly, without
`tool_search` (nothing is hidden, so there is nothing to search). When the
total eligible catalog exceeds `tools.discovery.threshold`, core tools remain
visible with a compact names-only MCP directory in prompt context, and
`tool_search` is offered. The directory also carries the discovery rules
(search before a web or shell fallback, never pass an MCP name to
`run_command`, a truncated result is not the whole catalog), so they cost
nothing in a session without hidden MCP tools.
`tool_search` discloses bounded matching MCP schemas for the current human task.
Use the directory for inventory and search a likely exact name with
`max_results: 1` to avoid loading unrelated schemas.

A model may emit several `tool_search` calls in one batch. llmtui validates
all of them before doing any search, preserves their call IDs and order, and
performs one continuation inference after returning every result. If one
search is invalid, the whole search-only batch fails without disclosure. A
batch that mixes discovery with any executable call is rejected atomically:
new schemas cannot become callable partway through the batch that found them.
Search remains local and read-only; it never calls an MCP server or grants
approval.

Each tool is exposed to the model as `mcp__<server>__<tool>` (e.g.
`mcp__jiraWorklog__session_start`), so tools from different servers can
never collide by name. Because `__` is the server/tool separator, a server
name must not itself contain `__` — `/mcp connect` refuses such a name so a
call can never be routed to the wrong server. Native providers receive selected
schemas in their standard `tools` array. Fenced fallback models receive the
same visible MCP names, descriptions, and full JSON input schemas in bounded
prompt guidance and call them with a JSON tool-block body.

**Approval.** The prompt shows all arguments. The second approval choice grants
only the same tool on the same server with the same arguments, for 15 minutes.
The order and layout of the JSON do not matter; any other difference asks
again, and arguments that are not unambiguous JSON must match exactly. `/tools ask`
revokes temporary grants. Per-call approval is otherwise governed by each server's own
`approve: ask | auto` config.

**Execution.** Native and MCP batches share one asynchronous, serialized,
cancellable executor. Each MCP call is bounded by that server's `timeout`
(default 30s). Press Esc or Ctrl+C to cancel an in-flight batch, the same as
an in-flight streaming response. Calls that already finished keep their
results; calls not yet started are reported to the model as not executed (see
[Cancellation and safety](agent-loop.md#cancellation-and-safety)).

MCP calls in a model-emitted batch execute sequentially in the order the model
provided. Some MCP servers serialize session state or explicitly disallow
parallel calls, so parallel execution could violate their expectations. This
is a deliberate correctness and compatibility tradeoff. Only consecutive
built-in read-only calls (`read_file`, `grep`, `glob`, `list_dir`,
`web_search`, `web_fetch`, `web_research`) run concurrently, at most four at a
time; writes, edits, commands and MCP calls always run alone, and results
always return in the model's order.

MCP results are labeled as untrusted external data, enclosed in matching
collision-checked begin/end markers, and share the workspace tools' output
cap (`tools.max_file_kb`, default 512 KB). An oversized reply is retained only
to that bounded body limit and is marked partial; structured non-text parts
are reported as bounded metadata and are never dereferenced as URIs. An MCP
`isError: true` result remains an errored tool result. `/tools output` toggles
the complete detail for human inspection.

**Small-model name mangling.** Some smaller local models reproduce
`mcp__server__tool` names imperfectly (e.g. collapsing the double
underscores to `mcp_server_tool`). Such a call cannot be routed, but the
error returned to the model may include up to three close exact-name
suggestions, so tool-capable models can correct themselves without injecting
the entire connected-tool catalog into conversation history. Suggestions are
advisory only: llmtui never aliases, rewrites, or fuzzily executes a mangled
name. If a model keeps mangling names, that is a model limitation — try a
stronger tool-calling model.

Visible MCP tools are sent in the same native `tools` array as workspace tools.
Request composition snapshots that exact array once; the provider request,
cache fingerprint, context estimate, and `/debug last` tool hash all refer to
that same snapshot. `tool_search` searches the full currently connected and
enabled MCP catalog, including already-disclosed tools, so repeated inventory
queries remain stable. A returned name receives its complete schema on the next
inference, but invoking it still follows the server's normal approval policy.
Guessing a hidden or unregistered name never executes it.

For the embedded native provider, an exact call to a connected, eligible but
currently hidden MCP name is a typed generation error before the call reaches
the TUI executor. llmtui may recover once per turn by disclosing only that
exact registered schema and asking the model for a fresh inference. The failed
call is not executed or added as a tool call, fuzzy/unknown/disconnected names
do not recover, and any newly generated call still passes the ordinary exact
approval check. Fenced fallback already reaches the controller and receives
the normal “use `tool_search`” rejection instead.

Disclosures reset when the next human message begins; conversation messages
and earlier correlated tool calls/results do not. `/retry` performs a fresh
inference with the current visible schema set—it does not replay a failed MCP
call or silently change its arguments. Disconnect and disable still remove
affected schemas immediately.

For a moderate, stable server catalog and a small model that struggles with
discovery, set `tools.discovery.threshold` above the total eligible tool count
(native + web + MCP), for example `48`, to offer all schemas directly. This
spends more context and applies globally, so the default bounded discovery is
better for large or changing catalogs. `approve: auto` is unrelated to
visibility: it removes the human confirmation for that server's calls and
should be used only when every advertised side effect is trusted.

The provider/execution identity is always `mcp__<server>__<tool>`. The shorter
`server: tool` spelling is display-only; it never changes routing, approval,
history identity, or typo handling.

When the optional [HTTP tool registry](tool-registry.md) is enabled, its next
snapshot reads this same model-visible array. A successful `/mcp connect`
makes tools eligible, but a large catalog may remain compact until
`tool_search` discloses matches. Disclosure adds those schemas to both the next
native LLM request and registry snapshot. Disconnecting or disabling the server
removes them from both. Configured but unconnected servers are neither exposed
nor searchable.

A timeout means *llmtui* gave up waiting — it does not mean the server
rolled anything back. A slow `session_start` may still have created a
session on the server's side even though the timeout fired locally; check
the server's own state (e.g. `/mcp inspect <server>`, or the server's own
tools) if that matters for what you're doing.

## Safety

- **Nothing starts on its own.** Building the registry at startup does not
  contact or launch any server. A server subprocess is spawned only when you
  run `/mcp connect <server>` — that explicit command is your authorization
  for running its `command`.
- **Controlled environment.** The server subprocess does not inherit your
  full environment: it gets a small safe base (`PATH`, `HOME`, `USER`,
  `SHELL`, `LANG`, `TMPDIR`, `TERM`) plus the values you configure under
  `env`, so unrelated host secrets are not exposed to the server.
- **Clean shutdown.** Connected servers are stopped when you disconnect,
  disable them, or quit llmtui. Unix process groups and Windows Job Objects
  terminate descendant processes as well as the direct server.
- **Bounded framing.** One newline-delimited JSON-RPC frame may be at most
  4 MiB; an oversized or unterminated frame disconnects instead of growing
  memory without bound.
- **Invalid config never blocks startup.** `/doctor mcp` reports config-shape
  problems for every server, but a malformed **disabled** server does not
  affect normal chat. Command existence on `PATH` is only checked for servers
  that are enabled while `mcp.enabled` is true.
- **Environments are redacted.** MCP server environments often carry
  credentials; `/mcp inspect` shows only variable names, and both config
  display commands redact every env value. Values are never logged.

## Disabling everything

MCP is off unless you turn it on. Keep `mcp.enabled: false` (the default), or
`/mcp disable <server>` any server you no longer want available.
