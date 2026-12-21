# LLMTUIiOS simulator regression report — 2026-12-21

Simulator and local-model validation of LLMTUIiOS on the
`feat/ios-task-graphs` branch. Every PASS below was run in this session;
nothing here was checked on a physical iPhone or iPad.

## Environment

| Item | Value |
| --- | --- |
| Base revision | `1c0f9d0` (`feat/ios-task-graphs`), clean before this work |
| Xcode / Swift | Xcode 27.3 (27C47), Apple Swift 6.4.4 |
| Simulators | iPhone 18 Pro, iPhone 18 Pro Max, iPhone Air — all iOS 27.0 |
| Build | Debug; tests unsigned (`CODE_SIGNING_ALLOWED=NO`); UI checks on a simulator-signed build (the Keychain needs it) |
| Project / scheme | `macos/setup/LLMTUIGUI.xcodeproj`, scheme `LLMTUIiOS`, targets `LLMTUIiOSTests`, `LLMTUIiOSUITests` |
| Provider | A llama.cpp router (`llama serve`, OpenAI-compatible) on the Mac's own LAN address, plain HTTP, no API key |
| Models | `ggml-org/LFM3-Omni-2B-GGUF:Q8_0` (loaded with a 65,536-token context) and `AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF:IQ2_XXS` (32,768-token context) |

The server is on the same Mac as the simulator, so this does not test Wi-Fi
LAN access or iOS's Local Network permission (see the device checklist).

No existing iOS test plan with P0/P1/P2 identifiers was found in the
repository, so the identifiers below are new. The four-item MCP device
checklist in `iOS-Architecture.md` is carried into the device section.

## Summary

| Area | Result |
| --- | --- |
| Baseline (before changes) | 219 tests: 218 passed, 1 skipped (signed-host Keychain test), 0 failed. Warnings: test code only. |
| Final full run (unit + UI, iPhone 18 Pro Max) | 256 results: 244 passed, 10 skipped (the opt-in live tests and the signed-host Keychain test), 2 failed. Both failures are the UI test runner crashing while preparing (`XCTWaiter` stall) while the Mac was also running a model and another simulator; no UI test had started. |
| UI target rerun alone | 3 of 3 passed. |
| Rerun after the last edit | The interruption note's wording changed after the full run started; the 9 affected tests (relaunch and context window) were rerun: 9 of 9 passed. |
| Live provider tests | All pass after the fixes except one test whose own wait was wrong (fixed in the test, not rerun). |
| Defects found and fixed | 3 app defects (D1–D3) and 1 broken test assertion (D4). D1 and D2 have tests that failed before the fix; D3's test was written with its fix and was not run against the old code. |
| Findings left open | 8 (F1–F8). |
| Signing guard | `make macos-setup-guard` passed. |
| Not run | Thread Sanitizer; macOS app tests (no macOS code changed); simulator background/foreground during streaming; the live Stop test after its wait was corrected. |

## Confirmed defects (fixed)

**D1 — Stop showed an error instead of stopping (P0).** Tapping Stop while
a reply streamed could show an alert reading "cancelled", with no "Stopped."
marker. URLSession ends a cancelled stream with `URLError.cancelled`; only
`CancellationError` was treated as a stop.
- Seen live: 6 of 6 stops against LFM3-Omni-2B (`live-full`).
- Reproduced deterministically: `stoppingDuringAContinuousStreamIsAStop`
  (5 of 5 rounds), `stoppingWhileTextStreamsIsAStopNotAnError`,
  `stoppingAReplyThenSendingAgainWorks` all failed on the Pro Max before the fix.
- Fix: `MobileAppModel.streamModel` turns any failure of a cancelled task
  into `CancellationError` (one line plus a comment). Graph deadlines are
  unaffected: they check the deadline flag, not the error type.
- After: the three tests pass; live stops show no error (`live-fixed`).

**D2 — A reply killed mid-stream looked finished or blank (P1).** On
relaunch, an unfinished reply was only marked not-streaming. One killed
before its first token stayed an empty "Assistant" bubble; one killed
mid-text looked complete.
- Seen in the simulator: `simctl terminate` during "Thinking…", relaunch.
- Tests (failed before): `aReplyCutBeforeItsFirstWordIsExplainedAfterRelaunch`,
  `conversationsPersistNewestFirstAndFinishInterruptedReplies`.
- Fix: `MobileConversationStore.loadAll` adds "(Interrupted: the app closed
  before this reply finished.)", or that line alone for an empty reply.
  Graph replies keep their own interrupted state.
- After: tests pass; the relaunched simulator shows the note.

**D3 — The context window came from the trained maximum (P1).** A llama.cpp
router lists `context_length` as the model's trained maximum (1,048,576 for
Qwen4, 128,000 for LFM3), while `/props` `n_ctx` is what it loaded. The probe
read `context_length` first, overstating the window up to 32×. Graph step
budgets are sized from this window, so a graph could plan requests the
server would reject. (The live graph test passed only because it set the
window explicitly.)
- Test (new): `aLlamaCppRouterReportsTheLoadedWindowNotTheTrainedMaximum`,
  with the router's real response shapes. Written together with the fix, so
  it was not seen failing on the old code.
- Fix: `ContextWindowProbe.openAICompatible` keeps `max_model_len` or a loaded
  length first, then asks `/props?model=<id>` (a router needs the name) and
  uses `min(listed, n_ctx)`.
- After: test passes. `curl` of `/props?model=` returned 65,536 (LFM3) and
  32,768 (Qwen4); the simulator's context ring showed 65,536 for LFM3.

**D4 — A task-graph test assertion could never fail.**
`TaskGraphIntegrationTests.swift:174` put `as? String ?? ""` inside
`#expect(...contains...)`; the macro discarded the `contains` result
(compiler warnings "result of call to 'contains' is unused" and "right side
is never used"). Rewritten as a local `let` plus `#expect`; the warnings are gone.

## Open findings (not fixed)

- **F1 (UX)** "Create Provider" on the empty start screen adds an
  unconfigured Ollama provider and switches to Chats without opening its editor.
- **F2 (UX)** After an invalid task-graph plan, the chat header shows
  "Assistant unavailable" with a red dot, although the server is fine.
- **F3 (Accessibility)** The context ring covers the Send button for
  accessibility hits (VoiceOver may be affected); a finger tap works.
- **F4 (Rendering)** Wide Markdown tables are cut at the screen edge in the
  reply bubble; whether they scroll sideways was not checked.
- **F5 (Correctness, from reading the code)** An ordinary reply that ends
  with `finish_reason: "length"` is shown as complete; `ChatTurnResult` does
  not carry the finish reason. Not reproduced live.
- **F6 (Test setup)** An unsigned simulator build cannot use the Keychain
  ("A required entitlement is not present", `-34018`), so saving a provider
  fails there. Use a signed simulator build for UI checks; this is the
  known limitation already in `iOS-Architecture.md`.
- **F7 (Rendering)** A Markdown table cell whose text wraps to a third line
  overflows its row and overlaps the next row's text (seen in dark mode on
  the iPhone Air in the Qwen4 graph answer). **Fixed afterwards:** columns
  get a fixed width so each cell's text is measured at the width it is
  drawn; cells align to the top and rows are separated by full-width lines.
  `MarkdownTableLayoutTests` failed before (table 136.7 pt, rows need 236 pt)
  and passes after; the same reply rechecked in the simulator.
- **F8 (UX)** The chat list preview shows Markdown syntax raw (a leading
  "# " from a heading).

## Regression matrix

Statuses: PASS, FAIL, BLOCKED, NOT_IMPLEMENTED, NOT_APPLICABLE,
DEFERRED_PHYSICAL_DEVICE. Evidence names are result bundles or tests.

### Deterministic (fixture) tests — `ProviderProtocolTests`, real loopback sockets

| Test ID | Priority | Component | Expected | Actual | Status | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| PRV-01 | P0 | Model list | IDs parsed from a llama.cpp router catalog, Bearer header sent | As expected | PASS | `modelsAreListedFromALlamaCppRouterCatalog` |
| PRV-02 | P0 | SSE decoder | Text and reasoning reassembled from 7-byte writes cut inside lines, `ý` and `🙂` | As expected | PASS | `aStreamSplitAcrossWritesAndInsideCharactersIsReassembled` |
| PRV-03 | P0 | Tool calls | Two calls interleaved across chunks keep ids, names and order | As expected | PASS | `toolCallArgumentsSpreadOverChunksKeepTheirIDsAndOrder` |
| PRV-04 | P0 | HTTP errors | 400/401/403/404/429/500/503 reported with status; key never in the message | As expected | PASS | `httpErrorsCarryTheirStatusAndNeverTheKey` |
| PRV-05 | P0 | Malformed JSON | Turn fails | As expected | PASS | `aMalformedChunkFailsTheTurn` |
| PRV-06 | P0 | Cut stream | Close without finish or `[DONE]` is an error | As expected | PASS | `aStreamThatEndsWithoutFinishingIsAnErrorNotAnAnswer` |
| PRV-07 | P1 | Termination | `finish_reason` without `[DONE]` completes | As expected | PASS | `aFinishReasonWithoutDoneIsAComplete` |
| PRV-08 | P1 | Truncated call | Tool call cut by `length` rejected | As expected | PASS | `aToolCallCutByTheLengthLimitIsRejected` |
| PRV-09 | P1 | Empty reply | Empty answer, no calls | As expected | PASS | `anEmptyStreamIsAnEmptyAnswer` |
| PRV-10 | P0 | Cancellation | Stalled request cancels within 5 s; next request works | As expected | PASS | `cancellingAStalledRequestEndsItAndTheNextRequestWorks` |
| PRV-11 | P1 | Connection | Refused connection reported | As expected | PASS | `aRefusedConnectionIsReported` |
| CHT-01 | P0 | Chat | 503 shown, empty reply removed, next message works with full history | As expected | PASS | `aServerErrorIsShownAndTheNextMessageStillWorks` |
| CHT-02 | P0 | Chat | Stream cut mid-reply keeps text and reports failure | As expected | PASS | `aStreamCutMidReplyKeepsTheTextAndReportsTheFailure` |
| CHT-03 | P0 | Chat | Multi-turn history sent in order | As expected | PASS | `multiTurnHistoryIsSentInOrder` |
| CHT-04 | P0 | Stop | Stop before, during and mid-transfer ends as "Stopped.", no error | Failed before D1 fix, passes after | PASS | `stop2` (before), `fixed-unit2` (after) |
| CHT-05 | P1 | Input | Empty or whitespace draft sends nothing | As expected | PASS | `anEmptyDraftSendsNothing` |
| CHT-06 | P1 | Config | Invalid base URL fails without a request | As expected | PASS | `anInvalidBaseURLFailsWithoutARequest` |
| CHT-07 | P1 | Queue | Rapid sends queue in order with their own tool choice | As expected | PASS | `rapidSendsQueueInOrderWithTheirOwnOptions` |
| CHT-08 | P1 | Concurrency | Reply stays in its chat when another opens | As expected | PASS | `aReplyStaysInItsChatWhenAnotherChatIsOpened` |
| CHT-09 | P1 | Concurrency | Provider change mid-reply: reply finishes on the original, next uses the new one | As expected | PASS | `changingTheProviderMidReplyFinishesOnTheOriginalOne` |
| CHT-10 | P1 | Persistence | Killed reply marked interrupted on relaunch | Failed before D2 fix, passes after | PASS | `relaunch-before`, `final3` |
| CHT-11 | P1 | Context | Loaded window, not trained maximum | Passes with the D3 fix (not run on the old code) | PASS | `final3` |
| AGT-01 | P0 | Tools | Prose or `<tool_call>` text never runs a tool | As expected | PASS | `toolCallsWrittenAsProseNeverRun` |
| AGT-02 | P0 | Approval | Declined `web_fetch` runs nothing; model gets "User rejected the tool." with the call id | As expected | PASS | `aDeclinedToolRunsNothingAndTheModelIsTold` |
| AGT-03 | P0 | Budget | Endless tool calls stop after 8 rounds; final request offers no tools | As expected | PASS | `aModelThatNeverStopsCallingToolsIsCutOffAndAnswersWithoutTools` |
| AGT-04 | P0 | Agent / tools | Unknown tools, invalid arguments, verdict rules, scripted agent runs | Existing suites pass | PASS | `AgentLoopTests`, `ToolArgumentsTests` |
| GRF-01 | P0 | Graph | Validation, cycles, unknown deps/tools, budgets, digest, approval binding, A/B→C, failures, refused batches, cancellation, interruption, resume, no replay | Existing suites pass | PASS | `TaskGraphTests`, `TaskGraphIntegrationTests` |

### Live provider tests — `LiveProviderTests` (opt-in)

| Test ID | Priority | Component | Model | Expected | Actual | Status | Evidence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| LIV-01 | P0 | Model list | Router | Both models listed | 3 models listed | PASS | `live-fixed` |
| LIV-02 | P0 | Streaming chat | LFM3 / Qwen4 | "PONG", saved, not streaming | "PONG" (3.7 s / 8.8 s) | PASS | `live-fixed` |
| LIV-03 | P0 | Multi-turn | LFM3 / Qwen4 | Recalls code word | "ORCHID-7" both | PASS | `live-fixed` |
| LIV-04 | P0 | Stop | LFM3 | Stop shows no error | Before fix: 6 of 6 stops showed "cancelled". After: 3 rounds stopped while generating, all without an error; in the other 3 the 2B model had already finished, which the test's old wait counted as a failure. The wait was corrected; the test was not rerun. | FAIL before D1 fix; behaviour fixed, test not rerun | `live-full`, `live-fixed` |
| LIV-05 | P1 | Errors | Router | Unknown model reported | "Provider error 400 … not found", reply removed | PASS | `live-fixed` |
| LIV-06 | P1 | Reasoning | Qwen4 | Reasoning kept out of the answer | ~200 reasoning chars separate; answer "No. 91 = 7 × 13" | PASS | `live-fixed` |
| LIV-07 | P0 | Native tools | LFM3 / Qwen4 | `local_context` runs, result correlated by id, year in answer | Both: 1 call, 2 requests, "2026" | PASS | `live-fixed` |
| LIV-08 | P0 | Agent mode | Qwen4 | Run ends verified | Verified in 1 pass, 4 requests, 1 tool call, 65 s | PASS | `live-fixed` |
| LIV-09 | P0 | Graph | Qwen4 | Planner tool-free, nothing before approval, accounting matches the wire | 3/3 verified, 8 requests = 8 sent, 1 tool call, 6,762 tokens, 119 s | PASS | `live-fixed` |
| LIV-10 | P1 | Graph | Qwen4 | Invalid plan refused | Read step given `web_research`: refused, nothing ran | PASS (fail-closed) | `live-full` |

### Simulator UI (iPhone Air, signed simulator build)

| Test ID | Priority | Flow | Expected | Actual | Status |
| --- | --- | --- | --- | --- | --- |
| UI-01 | P0 | Cold launch, no provider | Empty state with Create Provider | As expected | PASS |
| UI-02 | P0 | Provider create/edit, discovery | Discover lists models; Save | Wrong type (Ollama) → readable 404; OpenAI-compatible lists 3 models | PASS |
| UI-03 | P0 | Chat with Markdown/code | Heading, list, Python block | As expected (LFM3) | PASS |
| UI-04 | P1 | Kill mid-reply, relaunch | Chat intact, nothing stuck | Intact; unfinished reply blank before D2 fix, noted after | PASS (after D2) |
| UI-05 | P0 | `/graph status`, `/graph on`, `/graph off` | Handled on device, never sent | As expected; selector appears / disappears | PASS |
| UI-06 | P0 | Graph plan, review, approve, run | Review before anything runs; card; verified result | Qwen4: 3/3 verified, 7 requests, 0 tools, 16,403 tokens, 6:17 | PASS |
| UI-07 | P1 | Invalid plan in UI | Refused, shown | LFM3 plan invalid ("limits … must be a JSON object"), 2 requests charged, nothing ran | PASS (fail-closed) |
| UI-08 | P1 | Existing UI tests | 3 pass | 3/3 on rerun | PASS |
| UI-09 | P1 | Background/foreground while streaming | Resume or honest interruption | Not run in the simulator; scripted-server unit tests cover the resume logic | DEFERRED_PHYSICAL_DEVICE |

### Physical device (not run)

| Test ID | Item | Status |
| --- | --- | --- |
| DEV-01 | Wi-Fi LAN access to a server on another machine, Local Network permission prompt | DEFERRED_PHYSICAL_DEVICE |
| DEV-02 | Screen lock and backgrounding during a reply, an approval and a graph step | DEFERRED_PHYSICAL_DEVICE |
| DEV-03 | Signed Keychain persistence of API keys and MCP bearers across relaunch | DEFERRED_PHYSICAL_DEVICE |
| DEV-04 | MCP: LAN/HTTPS servers, OAuth, background during a tool call (checklist in `iOS-Architecture.md`) | DEFERRED_PHYSICAL_DEVICE |
| DEV-05 | VoiceOver and Dynamic Type on the composer, the graph card and the review panel | DEFERRED_PHYSICAL_DEVICE |

## Security checks performed

- The API key appears in the `Authorization` header and in no error message
  (PRV-04). No key was sent to the live server (none configured).
- Tool execution comes only from structured `tool_calls`; text that looks
  like a call runs nothing (AGT-01). A declined tool has no effect (AGT-02).
- The planner request carried no tools, and nothing was sent while a plan
  waited for review (LIV-09). Plan approval still leaves each tool call to
  the approval setting (existing graph tests).
- Test instrumentation: the recording URL protocol and the socket fixture
  exist only in the test target. No App Transport Security change was made;
  the app's existing `NSAllowsLocalNetworking` covered the LAN server.
- Tests that switch chats or providers restore the simulator's saved active
  provider, so a test run does not change the user's selection.

## How to reproduce

```bash
# Deterministic unit + UI tests
DEVELOPER_DIR=/Applications/Xcode.app xcodebuild -project macos/setup/LLMTUIGUI.xcodeproj \
  -scheme LLMTUIiOS -destination 'platform=iOS Simulator,id=<UDID>' \
  -onlyUsePackageVersionsFromResolvedFile CODE_SIGNING_ALLOWED=NO test
```

```bash
# Live tests against a local OpenAI-compatible server
TEST_RUNNER_LLMTUI_IOS_TEST_BASE_URL=http://<mac-ip>:<port>/v1 \
TEST_RUNNER_LLMTUI_IOS_TEST_MODEL=<fast model> \
TEST_RUNNER_LLMTUI_IOS_TEST_TOOL_MODEL=<tool model> \
TEST_RUNNER_LLMTUI_IOS_TEST_GRAPH=1 \
DEVELOPER_DIR=/Applications/Xcode.app xcodebuild -project macos/setup/LLMTUIGUI.xcodeproj \
  -scheme LLMTUIiOS -destination 'platform=iOS Simulator,id=<UDID>' \
  CODE_SIGNING_ALLOWED=NO -only-testing:LLMTUIiOSTests/LiveProviderTests test
```

Live report lines are test attachments:
`xcrun xcresulttool export attachments --path <bundle>.xcresult --output-path <dir>`.

The result bundles named above (`baseline`, `protocol`, `stop2`,
`live-full`, `live-fixed`, `fixed-unit2`, `ui`, `relaunch-before`, `final3`)
and the live report lines are kept locally in the git-ignored
`.claude/regression-2026-12-21/`; they are not committed.

## Remaining risks

- Only one model (Qwen4-35B-A3B at IQ2_XXS) has produced verified graphs;
  2B-class models write invalid plans.
- F5 (silently truncated ordinary replies) is untested.
- No Thread Sanitizer run; the concurrency checks are behavioural tests only.
- Everything above ran in the simulator against a server on the same Mac.
