# LLMTUIiOS architecture

The iOS app (`macos/setup/LLMTUIiOS`) is a SwiftUI chat client for local
model servers and for models that run on the device. It shares no code with the Go llmtui or with the macOS app,
and it does not read llmtui's `config.yaml`. Build settings: iOS 18.0
deployment target, iPhone and iPad, Swift with main-actor default isolation.

## Files

| File | Responsibility |
|---|---|
| `LLMTUIiOSApp.swift` | App entry point; shows `ContentView`. |
| `ContentView.swift` | Tabs (Chats, Providers, Settings), the chat list, chat screen, composer, tool cards, approval sheet, provider editor, Settings (appearance, tool approval, agent and task graphs, chat retention, memory) and the Archived screen. |
| `MobileAppModel.swift` | The main-actor model: chats, the open chat, providers, sending and queueing, the tool loop and the agent loop, tool dispatch and approval, attachment consent, citations, retention, archive and pin. |
| `ComposerEchoGuard.swift` | Drops a sent or queued message that the multi-line message field writes back right after Send cleared it (the keyboard committing pending text). |
| `AgentLoop.swift` | The agent loop's pure parts: policy and limits, plan and verdict parsing, the stop rules, the prompts built from state, and the run record. |
| `AgentViews.swift` | The agent progress card on a reply. |
| `TaskGraphModels.swift` | Task graph value types: plan, node, usage, states, assessments, artifacts, the Task Graphs settings (`TaskGraphPolicy`) and the execution modes. |
| `TaskGraphValidator.swift` | The strict JSON parser, the plan schema mapping, validation, the stable topological order and the canonical digest. |
| `TaskGraphRun.swift` | The graph scheduler (a pure state machine) and checkpoint restore. |
| `TaskGraphAcceptance.swift` | Graph acceptance, the strict verifier verdict, deterministic checks, and the planner, node and verifier prompts. |
| `TaskGraphBudget.swift` | The per-step request meter, plan bounding and the tool effect table. |
| `TaskGraphStore.swift` | Per-chat checkpoints under `Application Support/TaskGraphs`, and the graph record saved on a reply. |
| `MobileAppModel+TaskGraph.swift` | Planning, review and approval, step execution through the shared tool loop, deadlines, finishing, resume and `/graph` commands. |
| `TaskGraphViews.swift` | The graph run card and diagram, the plan review panel, the mode selector and Settings › Task Graphs. |
| `ChatRuntime.swift` | HTTP to the provider: model discovery, streaming chat completions (SSE), and the tool definitions sent to the model. |
| `ProviderModels.swift` | Provider profiles and types, chat messages, tool activity records, reasoning and approval modes, turn options, queued messages, errors. |
| `ProviderStore.swift` | Saves provider profiles in the app's preferences and API keys in the Keychain. |
| `ConversationStore.swift` | `MobileConversation` and its JSON file store under `Application Support/Conversations`. |
| `ChatRetention.swift` | The retention policy (period, archive or delete) and its evaluation. |
| `SafeToolRuntime.swift` | `MobileMemoryStore` (memories in preferences), `MobileLocalContext` (date, time and device facts) and `SafeWebFetcher` (DuckDuckGo search and public-page fetch). |
| `WebResearch.swift` | `web_research`: multi-query search (or given `urls`), result fusion, concurrent page reads, passage selection and the notes format. |
| `WebPageText.swift` | Fetched responses as model-readable text: HTML to compact Markdown, JSON and plain text passed through, and `web_fetch` paging by character `offset`, sized to the context window. |
| `DocumentModels.swift` | Attachment kinds, statuses, chunks, source references and limits. |
| `DocumentStore.swift` | Attachment storage under `Application Support/Attachments` and secure, coordinated import of external files. |
| `DocumentExtractor.swift` | On-device text extraction: PDFKit per page, Vision OCR for image-only pages and images, UTF-8 text by lines. |
| `DocumentLibrary.swift` | Attachment state per chat, import and extraction tasks, the chunk cache, retry, removal and recovery after relaunch. |
| `DocumentTools.swift` | `document_list`, `document_search` and `document_read`, and citation parsing and rendering. |
| `DocumentViews.swift` | The attachment bar and the source viewer (PDF page, text lines, image with OCR text). |
| `MobileRichMessageView.swift` | Reply rendering: Markdown, tables, code, KaTeX math and Mermaid in a web view, and images. |
| `MobileMediaViews.swift` | Inline images and the image viewer, Mermaid PNG export, the share sheet, and the Copy and Share buttons. |
| `MobileAppModel+Local.swift` | On-device chats: choosing a model, sending, the queue, stop, interruptions and retry. |
| `OnDevice/LocalModelIdentity.swift` | The model a chat is bound to, reply endings, the turn request, engine events, errors and prompt fitting. |
| `OnDevice/LocalRuntimeCoordinator.swift` | The single execution lease, the single resident model, loading and unloading, and the `LocalEngine` protocol. |
| `OnDevice/LocalResourcePolicy.swift` | The heat, power, memory and lifecycle rules as a pure function, the monitor that feeds it, and the GPU gate. |
| `OnDevice/SystemLanguageEngine.swift` | Apple's system model and its availability; session streaming shared with the bridge. |
| `OnDevice/MLXLanguageEngine.swift` | Direct MLX Swift (`LOCAL_MLX`). |
| `OnDevice/MLXSessionBridge.swift` | The same pack behind iOS 27's session API. Used by an opt-in test only. |
| `OnDevice/GGUFLanguageEngine.swift`, `UTF8Stream.swift` | llama.cpp (`LOCAL_GGUF`). |
| `OnDevice/LocalSampling.swift` | Sampler settings per model, control-token escaping and the Bonsai prompt format. |
| `OnDevice/LocalModelCatalog.*` | The pinned models: revision, files, sizes and hashes. |
| `OnDevice/LocalModelManager.swift`, `LocalModelDownloader.swift`, `LocalModelImporter.swift`, `LocalModelStore.swift` | Download, import, verification, promotion and deletion. |
| `OnDevice/ManageModelsView.swift` | Manage Models, the chat's model menu, the composer indicator and the reply footer. |
| `OnDevice/LocalInstrumentation.swift` | Signposts and reply timings; never text. |
| `OnDevice/LocalUITestSupport.swift` | A scripted engine for UI tests. Debug builds only. |
| `PrivacyInfo.xcprivacy` | Required-reason API declarations. |
| `Theme.swift` | Light and dark colors, the accent gradient and shared styles. |

## Sending a message

1. `send()` queues the message if a reply is already generating. Otherwise
   `dispatch` adds the user message and an empty streaming assistant
   message, and starts a task.
2. `runToolLoop` builds the request. The system message contains formatting
   rules, and, when they apply:
   - the tool and research rules;
   - the saved memories (newest first, bounded) with the memory rules;
   - the attachment metadata (ids, names, status) with the attachment rules.

   Attachment text is never put in the prompt.
3. `MobileChatRuntime.streamTurn` POSTs to `<base>/v1/chat/completions` with
   `stream: true` (Ollama's model list comes from `/api/tags`). Text deltas
   are applied to the message in batches about every 80 ms.
4. If the model returns tool calls, each one is executed and its result
   added as a `tool` message. A tool error is returned to the model as the
   result instead of ending the reply. The loop allows 8 rounds, then sends
   one request without tools so the reply ends with an answer.
5. When the task ends, the chat is saved and the next queued message, if
   any, is sent.
6. Stop cancels the task. URLSession may end the cancelled stream with
   `URLError.cancelled` rather than `CancellationError`; `streamModel` turns
   any failure of a cancelled task into a cancellation, so Stop always ends
   as "Stopped." and never as an error alert.
7. A reply that was still streaming when the app was killed is marked on the
   next launch with "(Interrupted: the app closed before this reply
   finished.)", or that line alone if nothing had arrived. Task graph replies
   keep their own interrupted state instead.

The context ring and graph budgets use the model's context window: the
provider's Context size, else the server's report. For OpenAI-compatible
servers vLLM's `max_model_len` or a loaded length wins; otherwise llama.cpp's
`/props` `n_ctx` (asked with `?model=`, which a router needs) caps the listed
`context_length`, which a llama.cpp router reports as the trained maximum
(for example 1,048,576 for a model loaded at 32,768).

## Screen lock and the background

iOS suspends a backgrounded app within seconds, screen lock included, which
cuts the open connection to the model server.
- While a reply generates, the app asks iOS for extra background time
  (`beginBackgroundTask`, about 30 seconds), so a short lock does not
  interrupt it.
- If a longer lock cuts a model request (a lost connection, a timeout, or a
  stream ended before `[DONE]` while the app was in the background),
  `streamModel` discards that request's partial text. Once the app is active
  again, it sends the same request again, at most twice. Only the model
  request is repeated: tool calls already ran and their results are in the
  messages, and a model request has no effects. The same failure in the
  foreground is reported as before.
- Replies using MCP still stop on background, as described under MCP servers.
- The stream allows 10 minutes of silence between bytes, since a slow local
  model can take minutes to read a long prompt before its first token.

This grace period and reconnection are for servers only. An on-device reply
stops when the app leaves the foreground and is never replayed.

## On-device models

### Routing

`MobileConversation.localBinding` names the exact model (engine, catalog ID,
revision, weights hash). `MobileProviderType` stays a list of servers.

- `send`, `dispatch`, the queue, `/graph` and graph approval and resume check
  the binding first. `dispatchLocal` reaches no Keychain, tool catalog, MCP
  or HTTP code.
- `activeProfile` and `profile(for:)` are nil for a bound chat, so probes and
  model discovery have nothing to contact.
- A queued message stores its target. If the chat has moved since, it is held
  until the user sends, edits or removes it.
- Each reply has a generation ID. Engine events for another ID, or after the
  reply ended, are dropped.

`isGenerating` stays true until the engine has drained, though Stop updates
the reply at once. That is what keeps a new reply from starting early.

An interrupted reply and its question are left out of later prompts. A reply
that reached the length limit is kept.

### Runtime

`idle → loading → ready → generating → draining → ready` or `idle`. One lease
covers Apple's and downloaded models. Every step checks it again after a
suspension. Freeing weights also holds the lease, so nothing loads beside
weights that are going away.

| Condition | Effect |
|---|---|
| Normal | 4,096 tokens with 512 for the reply; idle weights freed after 30 s |
| Low Power Mode or fair heat | 256-token replies, smaller prompt batches, weights freed after the reply, queue waits |
| Serious or critical heat | Running reply stops, nothing loads, weights freed, checking pauses |
| Memory warning | Running reply stops, weights freed |
| Too little free memory | The load is refused. Unknown free memory means 2,048 tokens, not unlimited |
| App inactive | The gate closes: no new decode step starts |
| Background | Running reply stops, weights freed |

These are starting values, not measurements. `requiredHeadroomBytes` is a
conservative guess until a device has been measured.

### Engines

| Engine | Where | Why |
|---|---|---|
| Apple `SystemLanguageModel` | App, iOS 26+ | On-device only; Private Cloud Compute is never used |
| Direct MLX Swift | App, all iOS versions, devices only | The only MLX route that can use the model's recommended sampler |
| iOS 27 MLX session bridge | Opt-in test | It accepts one sampling mode (top-k or top-p) and no presence penalty, and keeps its own model cache. `theSessionBridgeCannotUseTheRecommendedSampler` records this |
| llama.cpp | Target `LLMTUIiOSGGUF`, devices only | For comparison. The official archive has no Simulator library |

MLX refuses to generate unless the model has its Hadamard layers, because
the pack answers wrongly without them. Both engines use thinking off,
temperature 0.7, top-p 0.8, top-k 20 and presence penalty 1.5 over 64 tokens.
Control tokens typed into a message are broken up so they stay text.

MLX prompt processing checks for cancellation between batches but does not
check the gate. One batch can still be running when the app goes to the
background.

### Installing

Files go to `staging`, are checked for size and SHA-256, and reach
`installed` in one rename. A receipt records dates; only files whose date
changed are hashed again before use. Import copies only the catalog's own
file names and refuses links.

Nothing large may stay behind. Deleting renames to `trash` and removes; the
next launch finishes an interrupted deletion. Partial files iOS leaves in the
temporary folder are removed at launch and after every transfer, except one
that a paused download needs. Folders of models the catalog no longer lists
are removed at launch.

The downloader has its own session without cookies, credentials or cache and
follows HTTPS redirects only. It is a foreground session because iOS does not
report redirects to background sessions.

### Changing things

**Add a model.** Add an entry to `LocalModelCatalog.json` with a full commit
as the revision, and the exact size and SHA-256 of every file, taken from the
publisher and checked against your own copy. Set `sampling` to the
publisher's advice for text without thinking, and bundle the licence texts
named in `licenseTexts`. Add token fixtures from its official template, extend
`theBundledCatalogHoldsThePinnedPacks` and the tokenizer test, and leave `testedProfiles` empty until
it has been measured.

**Change a runtime pin.**
- MLX: change the version of `mlx-swift` or the revision of `mlx-swift-lm` in
  the project's package settings, commit `Package.resolved`, and check that
  `PrismHadamardQwen35Model` still exists.
- swift-transformers: 1.4.0 or later. Older versions split some LFM3 text
  differently, and the engine then refuses to load LFM3.
- llama.cpp: change the URL and checksum in `Packages/LlamaRuntime/Package.swift`
  (`swift package compute-checksum <zip>`). Never below `b11556`: older builds
  load the file but answer wrongly.
- Then repeat the device tests. Results for one pin do not carry over.

**Turn it off.** Users: turn off **Downloaded Models**. In code: return
`false` from `experimentalEnabled`, or remove `LOCAL_MLX`. Chats stay readable
and stay local; the user can move each to a server.

**Roll back.** Revert the change and remove the packages. An older build
ignores the new fields and opens on-device chats with the active server, so
only the next message is a risk: it would send the history there. Downloaded
files stay in `Application Support/LocalModels` until the app is deleted.

### Known gaps

- Downloaded models have only been checked by hand on one device, plus a
  measurement that unloading Qwen3.5 frees its weights. Speed, peak memory,
  heat and battery have not been measured. See
  [`On-Device-Testing.md`](On-Device-Testing.md) for what was checked.
- Installing continues only while the app is open.
- An app update that changes a catalog revision leaves existing chats bound
  to the old one. The user chooses the new model in each chat.
- The app grows by the MLX libraries even for people who only use servers.
- CI's Xcode must be able to build the MLX packages. This was checked with
  Xcode 27.3 only.
- The root `THIRD_PARTY_NOTICES.md` does not list the new iOS dependencies.

## Agent mode (∞)

With ∞ on, `runToolLoop` hands the turn to `runAgentLoop`, which wraps the
same tool rounds in a bounded plan → act → verify loop. The pure parts are in
`AgentLoop.swift`.

1. **Define done.** One request without tools asks for the goal, 2-5
   checkable completion criteria and a short plan. Nothing from it is
   streamed. An unreadable plan falls back to the request as the goal and
   one generic criterion. Code-level checks also apply: an empty answer is
   never done.
2. **Build the context.** Each pass's system prompt is the normal one plus
   the goal, the numbered criteria, the plan and the pass number. The
   conversation keeps the earlier passes' tool calls, answers and feedback.
3. **Act.** `runRounds` runs up to 6 tool rounds. `forceAnswer` asks for an
   answer without tools if they run out. The answer streams into the
   bubble, replacing the previous pass's answer.
4. **Verify.** A separate request with no tools and none of the chat's
   history checks the answer against each criterion. It also gets the
   run's tool calls and results as evidence (`AgentPrompts.evidence`). It
   returns JSON: `complete`, `met`, `missing` and `feedback`.
5. **Feed back or stop** (`AgentRules.decide`):
   - Stop as *verified* when every criterion is confirmed.
   - Stop as *unverified* when the check's reply cannot be read.
   - Stop at the pass limit (`Settings › Agent`, 1-8, default 5), the
     32-call tool limit, the 15-minute time limit, or 85% of the model's
     context window.
   - Otherwise, the missing items and the reviewer's note become the next
     pass's user message.

The run (phase, plan, pass, met criteria, every check, stop reason) is saved
on the reply as `agentRun` and drawn by `AgentRunCard`. Approvals, attachment
consent and the MCP rules apply to every tool call in every pass. Stop marks
the run as stopped. Queued messages keep the mode they were written in.

## Task graphs (experimental)

Off by default (Settings › Agent › Task Graphs). With them on, the composer
shows a Chat / Agent / Graph selector; `/graph on|off|plan|approve|cancel|
resume|status` typed in the composer does the same and is never sent to the
provider. Only the composer reaches the command parser, so text from a
model, attachment, artifact or tool can never run one. The model can never
turn Graph mode on. See [docs/task-graphs.md](../../../docs/task-graphs.md)
for the shared semantics; what is specific to iOS:

1. **Plan.** `dispatch` adds the user message and a reply carrying a
   `MobileTaskGraphRecord`, then `planGraph` sends one tool-free request (and
   at most one repair) with the task and the app's own tool list, effects and
   one-line summaries. No chat history, memories, attachment text or MCP
   descriptions. The reply is parsed by `StrictJSON` (duplicate keys,
   trailing data, nesting and size refused) with an exact key set, the goal
   and id are pinned, tools are checked against the turn's catalog, and
   `TaskGraphBounds` replaces every step's limits with an even share of the
   budget. Planning requests are charged to the graph.
2. **Review.** The plan waits in `graph.review`, shown above the composer.
   It holds the queue. Approve (button or `/graph approve <digest>`, at least
   8 characters) recomputes the environment hash — chat, provider and model,
   the tool catalog and effects, MCP server generations, attachments,
   attachment consent, the approval mode and the graph settings, never a
   credential — and refuses if anything changed. Approving the plan approves
   no tool call.
3. **Run.** One generation task runs every step, so Stop, queueing and the
   attachment and MCP taint flags (`documentContentInTurn`,
   `remoteContentInTurn`) span the whole graph: once any step reads
   attachment or MCP text, outbound tools ask in every later step. Each step
   gets a fresh context (its brief and declared inputs, framed as untrusted
   data), is offered only its own tools, and runs through `runRounds` with a
   `TaskGraphNodeScope`: the whole tool batch is checked before any call
   runs (a call outside the step's tools, `ask_user`, or a batch over its
   tool-call share runs nothing), then every call goes through `execute`
   with the usual approvals, consent and MCP checks. Step text never streams
   into the chat; only the final result replaces the reply's text.
4. **Verify.** A separate tool-free request must return one assessment per
   criterion. `TaskGraphAcceptance` accepts a step only when every mandatory
   criterion is satisfied, a conditional one is satisfied or not applicable,
   the answer is not empty, every attachment citation was returned by a
   document tool in that step, and every declared output exists. A
   `complete` flag is never read.
5. **Budgets.** `streamModel` admits every graph request with its reply
   reserved (`max_tokens` and `stream_options.include_usage` are sent only
   on graph requests) and bounds what is received: the bytes the model
   produced (answer, reasoning and tool calls, not each chunk's JSON
   envelope) and the number of streamed chunks. A verdict's allowance grows
   with the step's criteria (each assessment carries a note), and a planner
   request that fails or times out stays charged; usage the server does
   not report is estimated and marked "≈". Each step and the planner run
   under `withGraphDeadline`, which cancels through the same path as Stop.
6. **Stop and lifecycle.** Stop cancels the graph for good. A screen lock
   with MCP tools active (`suspendMCP`) interrupts it instead: a running read
   step goes back to pending, a running write or external step becomes
   `interrupted` and is never replayed. Model requests themselves resume
   after a suspension as in chat. An interrupted graph can be reviewed and
   resumed (`/graph resume` or the card's button), which needs a new
   approval, keeps spent budget and time, and refuses a different provider,
   model or changed attachments. Reconnecting MCP gives a new generation, so
   an MCP graph is re-approved under the new one.
7. **Checkpoints.** With Save Checkpoints on, the plan, step states,
   assessments, usage and artifact digests (never results) are written per
   chat before each step starts; a write or external step does not start if
   that write fails. They are deleted with the chat and by Clear. A loaded
   checkpoint is revalidated: digest, proof of every succeeded step, attempts
   and tools. Step results live only in memory, so after a relaunch a
   result still needed is recomputed (read) or blocks (write, external).
8. **Relaunch.** `MobileConversationStore.loadAll` marks a graph that was
   running as interrupted, and one still planning or under review as
   cancelled, since it has no approved plan to resume. Nothing resumes on
   its own.

## Approvals

`requiresApproval` decides which tools ask first:
- web tools and memory changes, according to the Settings approval mode;
- always, once a document tool has returned attachment text in the current
  reply.

Searching or reading attachments first needs a per-chat, per-provider consent
(`documentConsentProfileIDs`). The approval sheet resolves a continuation the
tool call is waiting on.

## Attachments

- **Import.** Files are copied into the chat's folder as read-only originals,
  using security-scoped access and `NSFileCoordinator`. Images are written
  directly.
- **Extraction.** It runs in a detached task. A PDF is processed page by
  page, and progress is saved every 5 pages. After a relaunch, unfinished
  work shows as interrupted, and Retry resumes it.
- **Cache.** Chunks are cached in `chunks.json` and reused by every search
  and read.
- **Tools.** The document tools resolve ids only within the current chat.
  Every passage they return is recorded on the reply (`sourceRefs`). A
  citation token becomes a `llmtui-cite://` link only if its passage is in
  that list.

## Retention

`ChatRetentionPolicy.evaluate` returns the chats to archive or delete for
the saved policy. It skips:
- pinned chats;
- the open chat, a chat generating a reply, and chats with queued messages;
- for archiving, chats that are already archived.

`ContentView` calls `applyRetention()` whenever the scene becomes active.
Settings previews a new policy and asks for confirmation before applying it
if it would act on existing chats.

## Tests

- `LLMTUIiOSTests` covers the core behaviour.
- `DocumentToolsTests` exercises extraction (real PDFKit and Vision), the
  document tools, citations and the attachment lifecycle.
- `ChatRetentionTests` covers the retention policy and the model behaviour.
- `AgentLoopTests` covers plan and verdict parsing, the stop rules and prompts, and full agent runs against a scripted server (`AgentLoopRunTests`).
- `TaskGraphTests` covers graph validation, ordering, digests, scheduling, acceptance, budgets, checkpoints and commands;
  `TaskGraphIntegrationTests` runs whole graphs against a scripted server (`GraphStubProtocol`): the A/B → C scenario,
  failures, refused batches, approval binding, cancellation, interruption and resume.
- `ProviderProtocolTests` runs the production `MobileChatRuntime` and app
  model against a loopback socket server (`ProviderFixtureServer`): streams
  split inside lines and characters, reasoning, tool-call fragments and ids,
  HTTP 400-503, malformed and cut streams, cancellation mid-transfer, chat
  switching, queueing, provider changes, prose that looks like a tool call,
  declined tools and the 8-round limit.
- `LiveProviderTests` is opt-in and runs against a real OpenAI-compatible
  server only when the endpoint is given (the simulator test runner only sees
  `TEST_RUNNER_`-prefixed variables):

  ```bash
  TEST_RUNNER_LLMTUI_IOS_TEST_BASE_URL=http://<mac-ip>:<port>/v1 \
  TEST_RUNNER_LLMTUI_IOS_TEST_MODEL=<fast model id> \
  TEST_RUNNER_LLMTUI_IOS_TEST_TOOL_MODEL=<tool/agent model id> \
  TEST_RUNNER_LLMTUI_IOS_TEST_GRAPH=1 \
  xcodebuild ... -only-testing:LLMTUIiOSTests/LiveProviderTests test
  ```

  Optional: `LLMTUI_IOS_TEST_API_KEY`, `LLMTUI_IOS_TEST_CONTEXT`. Report
  lines are saved as test attachments (`xcresulttool export attachments`).
- `LLMTUIiOSUITests` has the UI tests.

Simulator validation on 2026-12-21 (iOS 27.0): see
[`LLMTUIiOS-Simulator-Regression-Report.md`](LLMTUIiOS-Simulator-Regression-Report.md).

On-device models:

- `LocalPolicyTests`: resource rules, prompt fitting, the Bonsai format
  against the official template, split characters, the catalog.
- `LocalInstallTests`, `LocalDownloaderTests`: bad hashes, truncation, space,
  resume, relaunch, import, deletion, redirects and cancellation.
- `LocalRuntimeTests`: the lease, drain, load failures and admission.
- `LocalChatTests`: routing, Stop, interruptions, the queue and retry, with a
  recorder on the session used for provider requests. The recorder does not
  see the web view, image loading or MCP connections.
- `OnDeviceUITests`: first chat without a server, Stop and retry, and Manage
  Models at the largest text size, with a scripted engine.
- `LiveLocalModelTests`, `LocalPerformanceTests`: real models, opt-in. See
  [`On-Device-Testing.md`](On-Device-Testing.md).

## MCP servers (Swift only)

Settings → Tools → MCP Servers manages explicit Streamable HTTP
connections. A chat's MCP Servers menu selects its servers; older chats
select none. Tools must be on, and servers must already be connected.
Creating a profile or opening a chat starts no connection. Every external
tool call asks for approval showing its server, original tool name and
complete arguments. The app keeps its existing eight-round loop and
permits at most 16 MCP calls per reply.

`MobileMCPService` owns connections behind the injectable `MobileMCPClient`
actor interface. `MCPModernClient` implements `2026-07-28` using Foundation;
`MCPLegacyClient` uses official Swift SDK 0.12.1 for the initialized
`2025-03-26`, `2025-06-18`, and `2025-11-25` era. Only the iOS target links MCP.

Swift package pins:
- The project requires the SDK at exactly 0.12.1 (`exactVersion` in
  `project.pbxproj`). Every resolved package, the SDK and its dependencies, is
  recorded with its version and commit in the workspace's `Package.resolved`.
- `make macos-setup-test`, CI (`macos-setup.yml`) and the release script
  (`scripts/package-app.sh`) build with `-onlyUsePackageVersionsFromResolvedFile`,
  so a build fails instead of resolving other versions when the pins and the
  requirements disagree. To change a version, update it in Xcode and commit
  both files.
- Only `MCP` and what its library target needs (swift-log, EventSource,
  swift-system) are compiled into the app. The app calls the SDK only from
  `MCPClients.swift` (`MCPLegacyClient`, `MCPLegacyTransport`). swift-nio,
  swift-atomics and swift-collections are resolved only for the SDK's
  conformance-server executable and are not linked.
 The legacy SDK uses an app-owned HTTP transport
so both eras share bounded HTTP/SSE decoding, response-ID checking, ephemeral
sessions, disabled logging and rejected redirects.

Discovery starts with an observational modern request. Unrecognized legacy
initialization failures select the SDK adapter; a modern unsupported-version
error can explicitly advertise a compatible older version. Authentication,
header/capability errors and unsupported modern versions are surfaced rather
than blindly retried. Legacy session IDs stay in the legacy transport. The
modern adapter sends per-request metadata, required method/name headers and
validated `x-mcp-header` primitive arguments, using the specified Base64
sentinel when needed. Resources, prompts, sampling, elicitation, roots, MCP
Apps and asynchronous Tasks are not advertised. Unsupported input requests
and media produce explicit errors/notices, never external fetches or replay.

`MobileMCPController` provides observable metadata to the UI. Profiles use
`iosMCPProfiles`, independent of provider settings; bearer and OAuth access/
refresh credentials use a distinct Keychain service and never conversation
or preference files. Known access-token echoes in tool definitions are
excluded and in results redacted. OAuth uses `ASWebAuthenticationSession`,
PKCE S256, validated state/issuer, protected-resource and OAuth/OIDC discovery,
resource-bound refresh, scope accumulation, configured client IDs/metadata
URLs, or supported dynamic registration. The callback is
`llmtui-ios-mcp://oauth/callback`; an OAuth server must accept that native
client registration. No confidential-client secret is embedded in the app.
Additional scopes require explicit Sign in / update permissions; failed tool
calls are never automatically resubmitted after authentication.

HTTPS is the default. User-opted-in HTTP is restricted to explicitly
configured local addresses/`.local` endpoints without credentials. The
iOS-only plist permits local networking and registers the OAuth callback;
it does not add a global arbitrary-loads exception or change macOS policy.
The phone's `localhost` is the phone, not a desktop server. Desktop stdio
servers need a separately hosted HTTP endpoint or bridge.

The catalog keeps arbitrary nested input schemas and assigns deterministic
provider names, mapping them to server identity and original names. Discovery
and each offered catalog are limited to 64 tools and 256 KiB; each HTTP/SSE
message and request is limited to 1 MiB; model-visible results including
markers are limited to 32 KiB. Invalid header annotations are excluded with
visible warnings. Oversized catalogs fail explicitly, and oversized results
report truncation. MCP definitions contribute to the existing context ring.

Each sent or queued turn captures selected server IDs and connection generations.
Only advertised tools execute. Approvals are revalidated against the original
chat's selection, connection generation and a refreshed tool schema immediately
before transmission. Changes require a new reply/approval. MCP results remain
untrusted tool messages; outbound web and memory actions subsequently always
ask. Remote images in replies involving MCP also require a tap, matching the
existing attachment/web rule. Existing document consent and citation ownership
remain unchanged.

Backgrounding (screen lock, app switch) cancels an MCP-enabled reply, its
approval waiters, and connection/sign-in tasks. Established, idle connections
stay, so returning to the app needs no manual reconnect, and nothing is
resumed or replayed. A call interrupted while sent can have unknown effects;
its card says so, and that server then requires explicit reconnection.

Before each call, the tool list is fetched again (read-only). If that fails
because the session expired or the network changed, the app opens one fresh
session for the same server and protocol era and continues only if the new
session offers exactly the catalog the approval was given against. A call
that was sent is never retried. Tool calls may stay silent for up to five
minutes; handshakes and listing keep a 60-second limit. Editing/removing a
server or changing credentials revokes its connections and pending bindings.

### MCP validation and physical-device checklist

`MCPTests`, `MCPChatTests`, `MCPOAuthCallbackTests`, `MCPWireTests`, and
`MCPNetworkTests` cover both protocol eras,
real Swift loopback HTTP/SSE sockets, independently counted approved calls,
rejections, cancellation, changed schemas/profiles, scope discovery/PKCE/
registration/refresh, provider completion, malformed framing, catalog limits,
Unicode truncation, credential isolation and remote-image consent. The full
provider → approval → MCP → correlated tool-result → provider path is tested.
`MCPServerUITests` exercises the Settings entry, endpoint validation and Cancel.
The real Keychain round trip is explicitly enabled with
`LLMTUI_IOS_KEYCHAIN_TEST=1` on a signed host; unsigned simulator tests inject
credential storage because Security.framework returns missing-entitlement
error `-34018`.

Before distributing the feature, use a signed physical-device build to verify:

1. LAN permission, explicitly allowed unauthenticated HTTP, HTTPS and revoked
   access; verify tool cards and actual server-side call counts after approval.
2. Bearer Keychain persistence/deletion across relaunch with the signed-host
   test enabled. Confirm no credentials enter preferences or conversations.
3. Browser OAuth against a registered native client, user cancellation, refresh
   and incremental scopes. Check wrong-state/issuer rejection without code exchange.
4. Background during discovery, approval and a running tool; confirm no
   foreground replay and honest interruption. Background while idle and
   return: the server stays connected. Restart the server while idle: the
   next call opens a fresh session without a manual reconnect.

The simulator tests use local fixtures, not production accounts. Physical LAN,
interactive OAuth against a deployed authorization server, and signed-device
Keychain behavior are not established by an unsigned simulator pass.

Implementation validation on 2026-10-08: the iOS suite reported 97 tests passing
with the signed-host Keychain test skipped; the focused MCP Settings UI test
passed. Both simulator architectures and an unsigned generic iOS device build
compiled. The shared project's existing 110 macOS tests passed. Repository
`make check` passed formatting, vet, lint (zero issues) and race tests; the
signing-identity guard passed. These checks do not replace the device checklist.
