# llmtui for macOS and iOS

`macos/setup` holds one Xcode project, `LLMTUIGUI.xcodeproj`, with two
SwiftUI apps. Neither is part of the Go module: `make check` and
`go test ./...` do not build or test them.

| App | Platform | What it is | Shipped in releases |
|---|---|---|---|
| **LLMTUIGUI** | macOS 26+ | Setup app for llmtui's `config.yaml`, plus a chat with an agent loop | Yes, as a zip on every `v*` tag |
| **LLMTUIiOS** | iOS / iPadOS 18+ | Standalone chat with local LLMs on a server or on the device itself, with tools, memory, attachments and citations | No, run it from Xcode |

Both apps talk to LM Studio, Ollama or an OpenAI-compatible server. The iOS
app can also chat [on the device](#on-device-models), without a server. The
macOS app does not run models itself; embedded GGUF inference on a Mac stays
a terminal llmtui feature (`llmtui runtime install`).

```text
macos/setup/
  LLMTUIGUI.xcodeproj    the project (targets below)
  LLMTUIGUI/             macOS app sources      → target LLMTUIGUI
  LLMTUIGUITests/        macOS unit tests       → target LLMTUIGUITests
  LLMTUIiOS/             iOS app sources        → target LLMTUIiOS
  LLMTUIiOSTests/        iOS unit tests         → target LLMTUIiOSTests
  LLMTUIiOSUITests/      iOS UI tests           → target LLMTUIiOSUITests
  LLMTUIiOSGGUFTests/    llama.cpp comparison   → target LLMTUIiOSGGUFTests
  Packages/LlamaRuntime  pinned llama.cpp XCFramework, for LLMTUIiOSGGUF only
  Config/                signing xcconfig (see Signing)
  Documentation/         architecture notes for both apps
  scripts/               packaging and the signing guard
```

Source folders are Xcode *synchronized folders*: a file added under one of
them joins its target automatically, with no `project.pbxproj` edit.

## LLMTUIGUI — macOS setup app

A graphical editor for the same `~/.config/llmtui/config.yaml` the terminal
app reads. It is aimed mainly at Personal Apps (Mail and Calendar), and also
covers providers, model profiles, the agent, entities, tools and other
settings. Saving refuses if the file changed on disk since it was loaded,
copies the current file to `config.yaml.bak`, and replaces the file
atomically, keeping its permissions (`0600` for a new file).

A secondary chat view uses the provider settings from that config. It has
its own agent and tool loop, with a separate verifier that checks the
final answer against the tool results. It can also render images, Markdown,
math and Mermaid diagrams (with PNG export), and copy replies.

In that chat, file changes, commands and every web page fetch ask first, and
the sheet shows the exact address, command or content. A web search does not
ask.

**More Settings** lists every llmtui setting, taken from the llmtui binary
itself (`llmtui config schema`; see "How the app finds llmtui"), grouped by
section and searchable. Settings with their own screen (providers, model
profiles, chat, tools, agent, Personal Apps) stay there.
- A setting shows llmtui's default until you change it, and only changed
  settings are written; **Reset** removes one from the file again.
- Switches, menus of the accepted values, and number and duration fields
  are checked as you type. Lists take one entry per line.
- MCP servers and templates can be added. A new MCP server starts disabled
  and set to ask before each tool call.
- Secrets are never shown or written: provider `api_key` values and MCP
  server `env` values stay as they are in the file. Use `api_key_env`.
- Before Save replaces `config.yaml`, llmtui checks the new text
  (`llmtui config validate`, from a user-only temporary file next to it).
  An error leaves the file untouched; warnings, such as unknown keys, are
  shown. The saved file is checked again when loaded. With an llmtui that
  is missing or too old for these commands, only the keys already in the
  file are listed and Save says the file was not checked.

The macOS chat and model discovery resolve each provider’s `api_key_env` from
the app process environment on every request, then from launchd, falling back
to its existing `api_key` when the variable is empty or absent. An app opened
from Finder or the Dock does not see variables exported in a shell profile;
set the variable with `launchctl setenv NAME value` instead, and the app picks
it up without a relaunch. A configured variable with no
usable credential produces a local error. Providers with neither field remain
unauthenticated, as supported by local Ollama and LM Studio servers.

Provider profiles are the `providers:` entries of `config.yaml`, shared with
the terminal app. On the **Providers** screen:
- **Chat uses** picks the profile for this app's chat. The choice is kept in
  the app's preferences, not in `config.yaml`, so it does not change what
  `llmtui` starts with.
- **llmtui starts with** shows `default_provider`; **Use <name>** changes it
  on Save. A `default_provider` that names no defined or built-in provider is
  flagged, because llmtui will not start with it.
- **Delete** removes a profile's whole block on Save (the last profile
  stays). Deleting llmtui's default moves the default to another profile.
- Names are lowercase letters, digits, `_` and `-`, because llmtui reads
  provider names in lowercase.

Apart from sharing the config file and calling the `llmtui` binary for
commands such as `config path` and `doctor`, the app is independent of the
Go code. See [`Documentation/Architecture.md`](Documentation/Architecture.md).

### How the app finds llmtui

In order:

1. `LLMTUI_EXECUTABLE`;
2. the bundled `Contents/Helpers/llmtui` (release builds);
3. `~/.local/bin`, `~/go/bin`, `/opt/homebrew/bin`, `/usr/local/bin`.

The llama.cpp runtime is not bundled.

### Releases and Gatekeeper

Each `v*` tag attaches `LLMTUIGUI-<version>-macos-arm64.zip` (and a
`.sha256`) to the GitHub release, built with that tag's llmtui embedded.
The workflow is `.github/workflows/macos-setup.yml`: one job packages the app
on macOS, another waits for the release and uploads it. If the upload gives up
before the release exists, run that job again. The app's version is the llmtui
version.

The app is ad-hoc signed, not notarized, so macOS quarantines the downloaded
copy. After unzipping, either right-click the app and choose **Open** once,
or run:

```bash
xattr -dr com.apple.quarantine /Applications/LLMTUIGUI.app
```

Ad-hoc signatures change on every build. After an update, macOS may ask
again for the Automation (Mail) and Calendars permissions.

## LLMTUIiOS — iOS chat app

A chat app for iPhone and iPad. It talks to a model server on your network
(LM Studio, Ollama or any OpenAI-compatible server) or runs a model on the
device. It is **independent of
`config.yaml`**:
- Providers are set up in the app's **Providers** tab, and saved on the
  device.
- API keys are kept in the iOS Keychain.

On a phone, `localhost` is the phone itself, so for a server on your Mac use
the Mac's Wi-Fi address and let the server listen on the local network.

### Features

| Area | What it does |
|---|---|
| **Chats** | Several chats, newest first, each with its own provider. Rename by tapping the title. Pin (swipe right) to keep a chat at the top. Archive (swipe left). Saved on the device. |
| **Tools** | The **Tools** switch runs a bounded tool loop: up to 8 rounds, then one last request without tools so the reply ends with an answer. Tools: `web_research`, `web_search`, `web_fetch`, the memory tools, `local_context` (date, time, device facts), `ask_user`, the `document_*` tools when the chat has attachments, and the chat's selected MCP servers. |
| **Agent (∞)** | The **∞** switch runs an agent loop around that. It first writes the goal and 2-5 checkable completion criteria. Then it works in passes: one tool loop, then a separate no-tools check of the answer against the criteria and the tool evidence. Anything missing is sent back as the next pass's prompt. It stops when every criterion is confirmed, or at the pass limit (**Settings › Agent**, default 5, at most 8), the tool-call, time or context limit, or when the check cannot be read. A card on the reply shows the plan, the ticked criteria, every check and why it stopped. Approvals apply as usual. |
| **Task graphs (experimental)** | Off by default; turn on in **Settings › Agent › Task Graphs** or with `/graph on`. The composer then offers Chat / Agent / Graph. In Graph, one tool-free request plans a few steps; you review the plan and Approve and Run or Cancel, and each step is an agent run checked against its own criteria. Plan approval approves no tool call. Tried in the simulator with local models: Qwen4-35B-A3B (reasoning off) completed verified three-step graphs; 2B-class models wrote invalid plans, which were refused. Not yet tried on a physical device. See [`docs/task-graphs.md`](../../docs/task-graphs.md#ios-llmtuiios). |
| **Web research** | `web_research` runs up to 3 DuckDuckGo searches, reads up to 6 pages (4 by default, at most 2 per site), keeps only the relevant passages, and returns numbered sources to cite. |
| **Memory** | Short facts and preferences shared by every chat. The newest saved memories are added to each chat's instructions, and `memory_search` finds older ones. The model is instructed to check memory before asking you or searching the web, and to save lasting facts itself; saving asks first unless the approval mode is *Never ask*, and once a reply has read attachment or MCP text, reading memories asks too. Text that looks like a secret (API keys, tokens, private keys) is refused. Turn memory off or manage it in **Settings › Memory**. |
| **Attachments** | Attach PDFs, plain text and Markdown files, or read the text of screenshots and images. Text is extracted on the device with PDFKit and Vision OCR. The model lists, searches and reads passages through `document_*` tools. |
| **Citations** | Answers cite attachment passages; tap a citation to open the PDF at the page (with the passage highlighted when the page has a text layer), a text file at the lines, or an image with its OCR text. Only passages a tool actually returned in that reply become links. |
| **Rich replies** | Markdown, tables, code, KaTeX math, Mermaid diagrams (**Export PNG**), and images from `![alt](url)` with a full-screen viewer. **Copy** and **Share** on every reply. |
| **Composer** | Send while a reply is generating to queue the message. Reasoning effort menu. Hide the keyboard from the composer row or by tapping the chat. On iPhone in landscape the composer is one row, the tab bar is hidden in a chat and the top bar while typing (Stop moves into the composer). |
| **Appearance** | Light (white cards, violet-to-pink accent) and Dark (charcoal cards, magenta accent), following **Settings › Appearance**. |

### On-device models

Choose one in **Providers › Manage Models**, or from the model menu of a
chat. No server, account or API key is needed.

| Model | Needs | Notes |
|---|---|---|
| **Apple Intelligence** | iOS 26, a supported device, Apple Intelligence turned on | iOS installs and updates it. If it is unavailable, the app says why. |
| **Ternary Bonsai 2 2B** (experimental) | A physical device and a 1.21 GB download | Off until you turn on **Downloaded Models**. Runs with MLX. Speed, heat and battery use have not been measured yet. |
| **LFM3 1.7B** (experimental) | A physical device and a 0.99 GB download | As above. Its license does not cover commercial use by companies with yearly revenue of 10 million US dollars or more. |
| **Qwen3.5 2B** (experimental) | A physical device and a 1.74 GB download | As above. |

First chat on a new install:

1. On the empty **Chats** tab tap **On This Device**.
2. Tap **Use This Model** under Apple Intelligence; or turn on **Downloaded
   Models**, tap **Download** (or **Import from Files**), wait for the check
   to finish, then tap **Use This Model**.
3. Start a new chat. After the download it also works in Airplane Mode.

How it behaves:

- **Text only.** Tools, Agent, Task Graphs, MCP, web research, attachments
  and photos need a server. Your choices for server chats are kept.
- **Bound to its model.** An on-device chat is never sent to a server on its
  own, also not after you delete the model. Moving it to a server asks
  first, because the whole history goes along.
- **Only while the app is open.** Leaving the app, heat, low memory or Stop
  ends the reply. It is labelled, and runs again only when you tap **Try
  Again**.
- **Low Power Mode or a warm device** shortens replies, and queued messages
  wait for a tap.
- **Limits:** 4,096 tokens with 512 for the reply (Apple's model uses its own
  context size). Older exchanges are left out when needed, and the reply says
  so.
- **Downloads** come from huggingface.co at a pinned revision and are
  installed only if every file matches its SHA-256. They use Wi-Fi unless you
  allow cellular, pause when you leave the app, and continue when you return.
- **Deleting a model** keeps its chats.

What has and has not been tested, and how to test on a device:
[`Documentation/On-Device-Testing.md`](Documentation/On-Device-Testing.md).

### Guardrails

The iOS app keeps these rules; keep them when changing the app.

- **Tool approval.** In **Settings › Tools › Approval**:
  - *Ask every time* (the default): web and memory-changing tools ask first.
  - *Ask for memory changes*: web tools run without asking; saving or
    forgetting a memory still asks.
  - *Never ask*: nothing asks.
- **Attachment text cannot trigger outbound actions.** Once a reply has
  read attachment text, web and memory tools always ask, even in
  *Never ask*.
- **Attachment consent.** Before the first search or read of a chat's
  attachments, the app asks once per chat and provider, naming the provider.
  Only metadata goes into the prompt; text reaches the model only through
  the document tools.
- **Documents stay out of memory.** Attachment content is never saved to
  memory unless you ask.
- **Images.** Only http(s) images are fetched. In a reply that read web or
  attachment content, images wait for a tap that shows the host, so injected
  text cannot send chat data out in an image URL.
  Images in on-device chats and replies always wait for a tap.
- **On-device chats stay on the device.** Sending, the queue, slash commands
  and resuming a graph all check the chat's model before anything that could
  use the network. Text that looks like a tool call is shown as text.
- **Citations are validated.** A citation becomes a link only if a document
  tool returned that passage in the same reply. Anything else is shown as
  "[unverified citation]", and link targets the model writes are disabled.
- **Chat retention.** In **Settings › Chat Retention**:
  - Choose a period: 1, 3, **7 (default)**, 14, 30 or 90 days, 1 year, or
    Forever.
  - Then choose **Archive** (default, reversible) or **Delete** (removes the
    chat with its attachments and extracted text, including archived chats).
  - Pinned chats, the open chat, a chat that is replying, and a chat with
    queued messages are never touched.
  - It runs when the app opens or returns to the foreground. A settings
    change that would act on existing chats right away asks first.
- **Storage and cleanup.** Chats (`Application Support/Conversations`) and
  attachments with their extracted text (`Application Support/Attachments`)
  are written with iOS data protection. Imported files are read-only copies
  owned by their chat, and deleting a chat deletes its files. Providers,
  memories and settings are kept in the app's preferences, and API keys in
  the Keychain. Downloaded models are in `Application Support/LocalModels`,
  excluded from backups.

### Limits

PDF 50 MB / 300 pages (OCR on at most 40 image-only pages), text 5 MB,
image 25 MB, 10 attachments per chat. A PDF that hits a limit is marked
**partial**, and searches say which pages were not covered.

### Run it

- **Simulator:** open the project, choose the `LLMTUIiOS` scheme and an
  iPhone simulator, and run.
- **Your iPhone:** set up signing (below), plug the phone in, pick it as the
  run destination, and run. With a free Apple ID, the app expires after 7
  days and you run it again from Xcode.

Unit and UI tests run on a simulator. There is no Makefile target for the
iOS app yet:

```bash
DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer \
  xcodebuild -project macos/setup/LLMTUIGUI.xcodeproj -scheme LLMTUIiOS \
  -destination 'platform=iOS Simulator,name=iPhone 18 Pro' \
  CODE_SIGNING_ALLOWED=NO test
```

`LiveProviderTests` also run against a real local server when you pass its
address (they are skipped otherwise, and CI never sets it); see
[`Documentation/iOS-Architecture.md`](Documentation/iOS-Architecture.md#tests).

On pull requests that touch `macos/**`, CI (`macos-setup.yml`) runs these
unit tests (`-only-testing:LLMTUIiOSTests`, unsigned) on the newest iPhone
simulator of the runner. The job runs in parallel with the macOS tests and
reports the test counts in the job summary. The UI-test target and device
builds are not run in CI.

See [`Documentation/iOS-Architecture.md`](Documentation/iOS-Architecture.md)
for how the app is built.

## Requirements

- macOS app: macOS 26 or later (`MACOSX_DEPLOYMENT_TARGET = 26.0`).
- iOS app: iOS or iPadOS 18 or later (`IPHONEOS_DEPLOYMENT_TARGET = 18.0`).
- The project is maintained with Xcode 27, and building the iOS app needs it:
  the Swift compiler in Xcode 26.6 fails on the MLX package. CI uses the
  newest Xcode on each runner: `macos-26` for the macOS app and `xcode-27`
  for the iOS app's simulator tests.
- The iOS app also needs Xcode's Metal Toolchain, a separate download, to
  compile MLX: `xcodebuild -downloadComponent MetalToolchain`.

## Signing (local only)

No signing team is committed. To run on your own Mac or iPhone (a free
personal team is enough):

```bash
cp macos/setup/Config/Signing.local.xcconfig.example macos/setup/Config/Signing.local.xcconfig
```

Then set `DEVELOPMENT_TEAM` in the copy to your Team ID (Xcode → Settings →
Accounts). That file is git-ignored, and every target, macOS and iOS,
inherits the team from it.

Do **not** pick a team in a target's Signing & Capabilities tab. Xcode would
write it into `project.pbxproj`, and CI rejects a committed team ID. When
adding a new target, leave its Team set to **None**.

Xcode can still write `DEVELOPMENT_TEAM` into `project.pbxproj` on its own.
Before committing, check with:

```bash
make macos-setup-guard
```

To run that check on every commit, install it as a pre-commit hook:

```bash
ln -s ../../macos/setup/scripts/check-no-signing-identity.sh .git/hooks/pre-commit
```

If it fails, delete every `DEVELOPMENT_TEAM = …;` line from
`project.pbxproj`, including empty ones (`DEVELOPMENT_TEAM = "";`). An empty
value hides the team from your local xcconfig, so Xcode asks for a team
again and writes it into a target.

## Build and test the macOS app

If `xcode-select` points at the Command Line Tools, the Makefile targets set
`DEVELOPER_DIR` to `/Applications/Xcode.app` for you.

```bash
make macos-setup-test
```

```bash
make macos-setup
```

`make macos-setup` builds llmtui, then runs `scripts/package-app.sh`. That
script:
- builds the app in Release mode and embeds the llmtui binary at
  `Contents/Helpers/llmtui`;
- signs it ad hoc with the hardened runtime, keeping the Apple Events,
  Calendars and network-client entitlements but dropping `get-task-allow`;
- verifies the signature and writes
  `dist/LLMTUIGUI-<version>-macos-<arch>.zip` plus a `.sha256` file.
