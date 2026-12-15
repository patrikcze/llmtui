# Independent MLX Implementation Audit, Native Architecture Verification and Engineering Review

**Repository:** `github.com/patrikcze/llmtui`  
**Branch audited:** `feat/mlx-runtime-feasibility` (draft PR `#246`)  
**Audited HEAD:** `966512d2cd653631dc9a2eb9503c2311751d1acc`  
**Production baseline compared:** `0b94049` (`v1.0.61`, `master`)  
**Audit date:** 2026-12-15  
**Audit hardware / OS:** Apple M5 (Mac17,3, 32 GiB unified memory), macOS 27.2.1 (`darwin/arm64`), Go 1.27.5  
**Scope:** Read-only engineering audit. No production code, configuration, runtime pin, or installed binary was modified.

---

## 1. Executive summary

The experimental `engine: mlx` implementation on `feat/mlx-runtime-feasibility` is **architecturally sound, genuinely native Apple MLX running on Apple Silicon Metal GPU, and cleanly isolated from LLMTUI's production baseline**. It is **not** a wrapper around an installed Ollama daemon, **not** pure Go inference, and **not** in-process embedded inference. Its precise architectural classification is:

> **Pure-Go orchestration inside `llmtui` driving an LLMTUI-managed, CGO-built local native worker (`llmtui-mlx-worker`) over private stdin/stdout pipes, reusing Ollama `v0.40.22`'s Go MLX model/runner packages via a separate Go module and a 190-line additive shim, which invoke Apple's native MLX-C (`libmlxc.dylib`) and Apple MLX C++ (`libmlx.dylib` + `mlx.metallib`) on Apple Silicon Metal GPUs.**

Independent binary, `dyld`, `lsof`, and live isolated-environment verification established that:

- **`llmtui` itself remains completely untouched in dependencies and native linkage.** `go.mod`, `go.sum`, `Makefile`, `.github/workflows/`, `third_party/`, `internal/runtime/`, and `internal/provider/embedded/llamart/` have **zero diff** from `v1.0.61` (`0b94049`). The compiled `llmtui` binary links only four macOS OS libraries (`libSystem`, `libresolv`, `CoreFoundation`, `Security`) and contains zero `github.com/ollama/ollama` packages.
- **No Ollama installation, daemon, API, Python, or Swift runtime is required.** In an isolated test with `env -i HOME=<empty-tmp> PATH=/usr/bin:/bin`, `llmtui-mlx-worker` opened zero network sockets, created zero files under `$HOME`, loaded only its colocated `lib/ollama/mlx_metal_v4/` libraries, mapped Apple's M5 GPU shader binary (`AGXMetalG17G.bundle/Contents/Resources/ds.binary.metallib.g17g-a0`) and `mlx.metallib`, and completed native inference cleanly (`exit 0`).
- **Existing production functionality is preserved.** All 47 packages pass `go test -count=1 ./...`, the CI `-race` subset passes, all 5 non-NDK cross-builds (`linux/amd64`, `linux/arm64`, `windows/amd64`, `windows/arm64`, `darwin/amd64`) succeed with `CGO_ENABLED=0`, and the pre-MLX `llama.cpp` response-cache fingerprint golden test (`0b94049`) passes byte-identically.

At the same time, the audit identified **concrete defects and gaps that prevent stable release or redistribution today**:

1. **Redistribution licensing gap (P1):** `lsof` proved `libollama_xgrammar.dylib` (statically linking Apache-2.0 MLC-AI `xgrammar v0.2.7` + `NOTICE`, Apache-2.0 `dlpack`, and BSD-2-Clause `picojson`) is loaded at every model load, yet `workers/mlx/build-mlx-libs.sh` does not copy the upstream license/NOTICE files that Ollama's CMake generates, and `THIRD_PARTY_NOTICES.md` has no MLX/Ollama/XGrammar entries.
2. **macOS deployment target mismatch & untested script (P1):** `workers/mlx/build-mlx-libs.sh` hardcodes `metal_v4` (`minos 26.2`), making the runtime incompatible with macOS 14–26.1 despite `build.sh` compiling the worker for `minos 14.0`. Moreover, `build-mlx-libs.sh` has never been executed end-to-end.
3. **Unpatched library fallback search paths (P1):** Ollama's `mlx/dynamic.go` is not patched to remove `exeDir/../lib/ollama` and `repoBuildDirs()` (`cwd`/`go.mod`-relative `build/` and `dist/`). If `mlx_metal_v4/libmlxc.dylib` fails to open, `dlopen` falls through outside the verified runtime directory.
4. **Unsynchronized stdout protocol writer in the worker (P1):** `writeJSON` in `workers/mlx/cmd/llmtui-mlx-worker/main.go` writes to `protoOut` from both the stdin loop goroutine and the generation goroutine without a mutex.
5. **Integrity trust anchor (P1 for redistribution):** `VerifyRuntime` validates files against a `SHA256SUMS` file stored in the same user-writable directory rather than digests pinned inside `llmtui`.
6. **Memory-pressure oscillation, semantic labeling, and narrow model verification (P2):** Sustained OS critical memory pressure triggers a recycle-and-reload loop on every turn without cooldown; `/doctor` labels MLX's Metal allocator free-list as `"cache"` (easy to confuse with KV cache); `req.Isolated` is not forwarded to the worker; `verifiedToolPairs` is not keyed on architecture/thinking/worker version; and only one model (`Qwen3-4B-Instruct-2507-4bit`, non-thinking) is natively verified.

**Final recommendation:** **B — Retain the architecture with targeted improvements.**

---

## 2. Current implementation state

Verified via `git rev-parse`, `git status`, `git diff --stat 0b94049..HEAD`, and `git log`:

- **Branch:** `feat/mlx-runtime-feasibility` (clean working tree before adding audit docs; up to date with `origin/feat/mlx-runtime-feasibility`, draft PR `#246`).
- **Head commit:** `966512d` (12 commits ahead of `master` at `0b94049`, `v1.0.61`).
- **Scope of diff vs `0b94049`:** 49 files changed, `+6,695 / -45` lines.
- **Unchanged production-critical surfaces (0 bytes diff vs `0b94049`):**
  - `go.mod`, `go.sum`
  - `Makefile`, `.github/workflows/*`
  - `third_party/`
  - `internal/runtime/` (including `pin.json` and llama.cpp download/hash verification)
  - `internal/provider/embedded/llamart/`
  - `internal/provider/openai/`, `internal/provider/ollama/`, `internal/provider/mock/`
  - `internal/agent/`, `internal/agentverify/`, `internal/tools/`, `internal/mcp/`, `internal/isolation/`
- **Existing files modified on the branch:**
  - Config: `internal/config/config.go` (+10/-2), `internal/config/embedded.go` (+11), `internal/config/schema.go` (+2) — adds `engine` enum (`llama.cpp` | `mlx`) and optional `mlx:` block.
  - Factory: `internal/app/factory.go` (+20) — adds `NewEmbeddedMLXRuntime` and branches only when `engine == "mlx"`.
  - Embedded provider: `internal/provider/embedded/embedded.go` (+57/-8), `options.go` (+22/-4), `runtime.go` (+19) — directory health check for MLX, optional `capabilityReporter` / `fingerprintContributor` interfaces, engine-specific `RuntimeFingerprint` suffix (zero bytes added for `llama.cpp`), optional MLX fields on `NativeDiagnostics`.
  - CLI: `internal/cli/root.go` (+1), `internal/cli/doctor.go` (+144/-31) — adds `llmtui mlx` subcommand and engine-aware `doctor` reporting.
  - TUI: `internal/tui/commands_local.go` (+45/-1) — renders sanitized MLX worker/memory lines in `/doctor`.
- **New packages and modules:**
  - `internal/provider/embedded/mlxrt/` (pure Go, builds on all platforms; 47 total packages in the root module, up from 46; `CLAUDE.md` line 8 still states 46).
  - `workers/mlx/` (separate Go module with its own `go.mod` / `go.sum`, invisible to root `go build ./...`, `go vet ./...`, `go test ./...`, and `golangci-lint`).
- **Local machine artifacts inspected (read-only):**
  - `~/.local/bin/llmtui` (26 MB, built from `966512d`).
  - `~/.local/share/llmtui/mlx/runtime/` (`llmtui-mlx-worker` 20 MB, `SHA256SUMS`, and `lib/ollama/mlx_metal_v4/` totaling ~245 MB).
  - `~/.local/share/llmtui/mlx/store/` (2.1 GB imported copy of `Qwen3-4B-Instruct-2507-4bit`, 407 blobs, `manifests-v2/`, `llmtui-imports/`).
  - `~/.cache/huggingface/hub/models--mlx-community--Qwen3-4B-Instruct-2507-4bit/snapshots/50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b` (2.1 GB read-only source).

---

## 3. Native architecture explanation

Answering the 20 core architectural questions directly from primary evidence:

| # | Question | Verified Answer |
|---|---|---|
| 1 | Is the MLX inference engine genuinely implemented in Go? | **Partially — orchestration and model graph definition are in Go; tensor execution and Metal kernels are in C/C++/Metal.** Ollama's `mlxrunner` defines transformer layers, attention, KV cache, tokenizer, sampling, and scheduling in Go, calling into Apple's C++ MLX runtime via CGO and MLX-C. |
| 2 | Which parts are written in Go? | All of `llmtui` (CLI, TUI, `/agent`, tools, `embedded.Provider`, `mlxrt` process supervisor & IPC), `llmtui-mlx-worker` (`main.go`, `shim`, `checkpoint`, `stopscan`), plus Ollama's `mlxrunner/*`, `mlx/*` Go bindings, `create`, `manifest`, `model/renderers`, and `model/parsers`. |
| 3 | Which parts are written in C? | Ollama's `mlx/dynamic.c` / `dynamic.h` / `generated.h` (`dlopen` loader & function-pointer dispatch), `mlxrunner/xgrammar/dynamic.c` / `dynamic.h`, and the C API headers of `mlx-c`. |
| 4 | Which parts are written in C++? | Apple `ml-explore/mlx` (`libmlx.dylib` + `libjaccl.dylib`), Apple `ml-explore/mlx-c` (`libmlxc.dylib`, C ABI implemented in C++), and `libollama_xgrammar.dylib` (Ollama's `xgrammar.cpp` + MLC-AI `xgrammar v0.2.7`). |
| 5 | Which parts use CGO? | Only the separate worker binary `llmtui-mlx-worker` (`CGO_ENABLED=1`), via Ollama's `mlx` and `mlxrunner/xgrammar` packages. `llmtui`'s own `mlxrt` package has zero CGO. (`llmtui` on darwin still sets `CGO_ENABLED=1` in `Makefile` for `llama.cpp`/Metal thread support, unchanged from `0b94049`.) |
| 6 | Which parts use FFI or dynamic library loading? | `llmtui-mlx-worker` uses `dlopen`/`dlsym` via `C.mlx_dynamic_load` (loading `libmlxc.dylib`, which transitively loads `libmlx.dylib` and `libjaccl.dylib` via `@rpath`/`@loader_path`) and `C.ollama_xgrammar_dynamic_load` (loading `libollama_xgrammar.dylib`). `yzma`/`purego`/`ffi` are **not** used on the MLX path. |
| 7 | Which parts execute through Apple's Metal framework? | `libmlx.dylib` dispatches tensor compute kernels from `mlx.metallib` (218 MiB) onto the Apple Silicon GPU via Apple's `Metal.framework`, `IOGPU.framework`, and the hardware GPU driver (`AGXMetalG17G.bundle`). |
| 8 | Which parts originate from Ollama? | 66 Go packages from `github.com/ollama/ollama v0.40.22` (`mlx`, `mlxrunner`, model architectures, `create`, `manifest`, `model/renderers`, `model/parsers`), two `mlx-c` compatibility patches, the `xgrammar.cpp` C wrapper, and the CMake superbuild (`cmake/mlx/`). |
| 9 | Which parts originate directly from Apple's MLX project? | `libmlx.dylib`, `libjaccl.dylib`, `mlx.metallib` (compiled from `ml-explore/mlx` `14e9a565`), and `libmlxc.dylib` (compiled from `ml-explore/mlx-c` `3a683463` plus Ollama's two patches). |
| 10 | Does LLMTUI perform inference itself, or delegate to another application? | LLMTUI delegates inference to **its own managed child executable (`llmtui-mlx-worker`)**, not to an external application or user-operated server. |
| 11 | Does it require an installed Ollama executable? | **No.** Verified with `PATH=/usr/bin:/bin` and an empty `HOME`. |
| 12 | Does it require a running Ollama server? | **No.** Verified with `lsof -i` showing zero sockets. |
| 13 | Does it communicate with Ollama's API? | **No.** `llmtui` speaks a custom JSON-lines v2 protocol over inherited stdin/stdout pipes; `mlxrunner`'s HTTP server (`Execute`) is bypassed by `workers/mlx/shim/mlxrunner_llmtui.go`. |
| 14 | Does it require Ollama-specific native libraries? | **Yes, two:** (1) `libmlxc.dylib` compiled with Ollama's ABI-modifying patch `0002-mlx-c-quantized-matmul-global-scale.patch` (unpatched upstream or Homebrew `mlx-c` is ABI-incompatible), and (2) `libollama_xgrammar.dylib`, which `Runner.loadModel()` loads unconditionally at model load time. |
| 15 | Does it require Python or Swift at runtime? | **No.** Zero Python or Swift runtime dependency. |
| 16 | Can the complete inference runtime be distributed independently of Ollama? | **Technically yes** (all components are MIT / Apache-2.0 / BSD permissive open source, zero hardcoded build-machine paths, self-contained `@loader_path` layout), **once** upstream license/NOTICE files are staged and Apple signing/notarization + `metal_v3` (`minos 14.0`) compatibility are addressed. |
| 17 | Does it actually execute MLX tensor operations on Apple Silicon? | **Yes.** Verified via `dyld`, `lsof` (`mlx.metallib` + `AGXMetalG17G` shader bundle), live MLX allocator counters (`active: 2.30 GB`), and live Metal inference. |
| 18 | Are models loaded as native MLX/SafeTensors weights? | **Yes, after an import repack into per-tensor SafeTensors blobs.** Weights remain MLX quantized tensors (e.g., 4-bit affine group 64 + `.scales`/`.biases`), not GGUF. |
| 19 | Are models internally converted, repacked, or transformed? | **Yes — repacked on import, not requantized.** `llmtui mlx import` runs Ollama's `create.Create`, splitting SafeTensors shards into per-tensor blobs (fusing each weight with `.scales`/`.biases`, header-only U8→U32 repack where needed) under an Ollama-format `manifests-v2` store (~1× disk copy). Original files are read-only. |
| 20 | Is GGUF involved anywhere in the MLX inference path? | **No.** (Ollama's `fs/gguf` Go package is transitively linked by `create`/`manifest`, but no GGUF file is read, written, or converted in the MLX path.) |

---

## 4. Complete inference execution path

Tracing a user prompt from keystroke to Apple Silicon GPU and back:

1. **CLI / TUI entry:** `cmd/llmtui/main.go` → `internal/cli/chat.go` → `internal/app/factory.go:BuildProvider` → `internal/app/factory_mlx.go:buildEmbeddedMLXOptions` constructs `embedded.New(name, opts, NewEmbeddedMLXRuntime)` with `opts.Engine = embedded.EngineMLX`.
2. **TUI / Agent orchestration:** `internal/tui/pipeline.go:startRequest` (or `internal/tui/agent_loop.go` in `/agent` mode) composes the system prompt and history (`internal/prompt/compose.go`), checks capabilities (`embedded.Provider.CapabilitiesFor` → `mlxCapabilities` → `mlxrt.Runtime.ModelCapabilities`), and calls `embedded.Provider.Chat(ctx, req)`.
3. **Provider validation & serialization:** `internal/provider/embedded/embedded.go:Chat` validates MLX constraints (`validateMLXRequest`: refuses GBNF grammars, images, unverified native tools, invalid reasoning modes), acquires `p.genMu`, handles any directory model switch (`switchModelIfRequested`), and lazily calls `rt.Load` on the first turn.
4. **Worker verification & spawn:** `internal/provider/embedded/mlxrt/runtime.go:Load` calls `VerifyRuntime` (`SHA256SUMS` check on every file, rejecting symlinks and unlisted files), validates the import sidecar (`ReadSidecar`, `CheckFresh`, `side.WorkerSums == sums`), and launches `llmtui-mlx-worker serve --model <import-name> --context <N>` via `startWorker` (`worker.go`) with scrubbed env (`HOME`, `PATH=/usr/bin:/bin`, `OLLAMA_MODELS=<store>`), `cmd.Dir = runtimeDir`, and stdin/stdout pipes.
5. **Worker native initialization (`llmtui-mlx-worker`):**
   - `package mlx` `init()` (`mlx/dynamic.go:305`) `dlopen`s `lib/ollama/mlx_metal_v4/libmlxc.dylib` → dynamically loads `libmlx.dylib` → `libjaccl.dylib`, `Metal.framework`, `IOGPU.framework`, `AGXMetalG17G.bundle`, and opens `mlx.metallib`.
   - `main.go` dup's fd 1 to `protoOut` and redirects fd 1 to stderr so native prints never corrupt JSON-lines framing.
   - `serve()` forces `OLLAMA_KV_CACHE_DISK_SIZE=0` and calls `mlxrunner.LLMTUIOpen` (`workers/mlx/shim/mlxrunner_llmtui.go`).
   - `LLMTUIOpen` starts a dedicated OS-locked `mlxthread.Thread`, checks `mlx.CheckInit()`, `mlx.GPUIsAvailable()`, `!mlx.CUDAIsAvailable()`, calls `mlx.SetDefaultDeviceGPU()`, runs `Runner.Load(modelName)` (loads per-tensor blobs from `$OLLAMA_MODELS/blobs/`, materializes MLX arrays on GPU, calls `mlx.EnableCompile()`, allocates `prefixCache` KV caches, loads `libollama_xgrammar.dylib` via `newGrammarEngine`, calls `configureWiredMemory()`), starts `runBatchRequests`, and writes `{"event":"ready",...}`.
6. **Per-turn generation:**
   - `mlxrt.Runtime.Generate` serializes a `wireGenerate` JSON line over stdin.
   - Worker `renderPrompt` calls `parser.Init` then `renderers.RenderWithRenderer` (Ollama's Go renderer, not Jinja), counts tokens via `session.CountTokens`, enforces `context_limit`, and submits a `CompletionRequest` to `session.Complete` → `Runner.Prepare` → `Runner.Requests`.
   - Inside `runBatchRequests` on the owning `mlxthread`: `prefixCache.begin` matches reusable token prefixes in the KV trie; the Go model forward pass (`mlxrunner/model/qwen3`) invokes Go `mlx.*` tensor ops → CGO wrappers (`mlx/generated.h`) → `dlopen`'d C function pointers in `libmlxc.dylib` → C++ `libmlx.dylib` graph compiler & Metal command encoder → `mlx.metallib` kernels on the Apple Silicon GPU; `sample.Sampler` samples each token.
   - Streamed pieces pass through `stopscan.Scanner` → `parsers.Parser.Add` → JSON-line `delta` (`text`/`reasoning`) and `tool_call` events on `protoOut`, terminating with `done` (real token counts, `cached_prompt_tokens`, and `mlx.ActiveMemory/PeakMemory/CacheMemory`) or `error`.
7. **Streaming, memory assessment & tool ownership:**
   - `mlxrt.Runtime.Generate` forwards deltas via `emit`, translates unreadable/malformed calls to `*embedded.MalformedToolCallError` (mapped by `embedded.Provider` to soft `EventDone{MalformedToolCall: true}`), records allocator counters in `handleTurnMemory`, and stops the worker immediately under critical memory pressure.
   - Any tool calls receive session-unique IDs in `internal/tui/app.go` (`tools.EnsureToolCallIDs`) and pass through LLMTUI's approval, confinement, and duplicate-call guards before `internal/tools` executes them in the parent process.
8. **Shutdown:** Closing `embedded.Provider` calls `mlxrt.Runtime.Close` → closes worker stdin → worker cancels active generation, drains `running.Wait()`, closes `Runner` and calls `mlx.ClearStreams()` + `mlx.ClearCache()` on the MLX thread, and exits `0`.

---

## 5. Mermaid architecture diagrams

### Component ownership and process/library boundaries

```mermaid
flowchart TD
    subgraph P1["Parent Process: llmtui (Pure Go for MLX; no Ollama/MLX deps)"]
        UI["CLI / TUI / Agent Loop\n(internal/cli, internal/tui, internal/agent)"]
        TOOLS["Workspace Tools & Approval\n(internal/tools, internal/mcp)"]
        PROV["embedded.Provider\n(internal/provider/embedded)"]
        MLXRT["mlxrt.Runtime\n(internal/provider/embedded/mlxrt)\nSHA256SUMS, sidecar, memory pressure"]
        LLAMA["llamart.Runtime\n(internal/provider/embedded/llamart)\nUntouched default engine"]

        UI --> PROV
        UI <--> TOOLS
        PROV -->|"engine: mlx"| MLXRT
        PROV -->|"default: llama.cpp"| LLAMA
    end

    IPC["Private IPC: Inherited stdin/stdout JSON-lines v2\n(No TCP/UDP sockets; scrubbed env; cmd.Dir = runtimeDir)"]

    subgraph P2["Child Process: llmtui-mlx-worker (Separate Go module, CGO_ENABLED=1)"]
        WMAIN["Worker CLI & Protocol\n(workers/mlx/cmd/llmtui-mlx-worker)\ncheckpoint, stopscan"]
        SHIM["Additive Shim (190 LOC)\n(workers/mlx/shim/mlxrunner_llmtui.go)\nLLMTUIOpen / Complete / Memory / Close"]
        ORUN["Ollama v0.40.22 Go Packages (66 pkgs)\nmlxrunner, models, tokenizer, sample,\nprefixCache, renderers, parsers, create, manifest"]
        OGOBIND["Ollama CGO Bindings\n(mlx/dynamic.go, generated.h, xgrammar)"]

        WMAIN --> SHIM
        WMAIN --> ORUN
        SHIM --> ORUN
        ORUN --> OGOBIND
    end

    subgraph NATIVE["Native Libraries (lib/ollama/mlx_metal_v4/, dlopen + @loader_path)"]
        MLXC["libmlxc.dylib (995 KB)\nApple MLX-C 3a68346 + 2 Ollama ABI patches"]
        MLX["libmlx.dylib (21 MB) + libjaccl.dylib (2.4 MB)\nApple MLX C++ 14e9a56"]
        METALLIB["mlx.metallib (218 MB)\nCompiled Apple MLX Metal Kernels"]
        XGRAM["libollama_xgrammar.dylib (2.4 MB)\nOllama shim + MLC-AI XGrammar v0.2.7\n(loaded at model load; unused by LLMTUI)"]

        MLXC --> MLX
        MLX --> METALLIB
    end

    subgraph OS["macOS & Apple Silicon Hardware"]
        METAL["Metal.framework / IOGPU.framework\nAGXMetalG17G GPU Driver"]
        GPU["Apple Silicon GPU + Unified Memory"]
        METAL --> GPU
    end

    STORE[("Private Model Store\n~/.local/share/llmtui/mlx/store\nblobs/ + manifests-v2/ + llmtui-imports/")]

    MLXRT <-->|"spawn / stdin / stdout / cancel / EOF"| IPC
    IPC <--> WMAIN
    OGOBIND -->|"dlopen libmlxc.dylib"| MLXC
    OGOBIND -->|"dlopen (unused grammar)"| XGRAM
    MLX --> METAL
    ORUN -.->|"read-only blobs at serve"| STORE

    classDef llmtui fill:#e3f2fd,stroke:#1565c0,color:#0d47a1
    classDef ollama fill:#fff3e0,stroke:#ef6c00,color:#e65100
    classDef apple fill:#e8f5e9,stroke:#2e7d32,color:#1b5e20
    classDef os fill:#f3e5f5,stroke:#6a1b9a,color:#4a148c
    classDef ipc fill:#eceff1,stroke:#455a64,color:#263238

    class UI,TOOLS,PROV,MLXRT,LLAMA,WMAIN,SHIM,STORE llmtui
    class ORUN,OGOBIND,XGRAM ollama
    class MLXC,MLX,METALLIB apple
    class METAL,GPU os
    class IPC ipc
```

### Inference request sequence (load, generate, cancel/error, shutdown)

```mermaid
sequenceDiagram
    autonumber
    participant User as User / TUI / Agent
    participant Prov as embedded.Provider
    participant RT as mlxrt.Runtime
    participant Worker as llmtui-mlx-worker
    participant MLX as libmlxc / libmlx / Metal GPU

    User->>Prov: Chat(ctx, req)
    Prov->>Prov: validateMLXRequest + lock genMu
    Prov->>RT: Load(ctx, opts) [first turn]
    RT->>RT: VerifyRuntime(SHA256SUMS) + ReadSidecar + CheckFresh
    RT->>Worker: exec serve --model <name> --context <N> (scrubbed env)
    Worker->>MLX: mlx.init() dlopen libmlxc.dylib -> libmlx + Metal
    Worker->>MLX: LLMTUIOpen -> mlxthread -> Load blobs -> SetWiredLimit
    MLX-->>Worker: weights resident in unified memory
    Worker-->>RT: {"event":"ready","protocol":2,"mlx_version":...}
    RT-->>Prov: ModelMeta

    Prov->>RT: Generate(ctx, genReq, emit)
    RT->>Worker: stdin {"op":"generate","id":"g1",...}
    Worker->>Worker: parser.Init + RenderWithRenderer + CountTokens
    Worker->>MLX: prefixCache.begin + forward pass + Metal kernels
    loop Token streaming
        MLX-->>Worker: decoded token piece
        Worker->>Worker: stopscan + parser.Add
        Worker-->>RT: stdout {"event":"delta","kind":"text","text":"..."}
        RT-->>Prov: emit(GenDelta)
        Prov-->>User: EventDelta
    end
    opt Tool call emitted
        Worker-->>RT: stdout {"event":"tool_call","call":{...}}
        RT->>RT: collect ToolCall (or cancel + MalformedToolCallError)
    end
    opt User cancellation (ctx.Done)
        RT->>Worker: stdin {"op":"cancel","id":"g1"}
        Worker->>MLX: cancel reqCtx + drain scheduler slot
        Worker-->>RT: stdout {"event":"done","done_reason":"cancelled"}
    end
    Worker->>MLX: session.Memory() [active, peak, cache]
    Worker-->>RT: stdout {"event":"done",..., "memory":{...}}
    RT->>RT: assessMemoryPressure(mem, hw.memsize, vm_pressure)
    opt Critical memory pressure
        RT->>Worker: close stdin (immediate recycle)
        Worker->>MLX: Runner.Close + ClearStreams + ClearCache
        Worker-->>RT: exit 0
    end
    RT-->>Prov: GenResult (tokens, cached_prompt_tokens, tool_calls)
    Prov-->>User: EventDone (TUI owns approval & tool execution)

    User->>Prov: Quit / Switch Provider -> Close()
    Prov->>RT: Close()
    RT->>Worker: close stdin (EOF)
    Worker->>MLX: Runner.Close + ClearStreams + ClearCache
    Worker-->>RT: exit 0 (bounded by shutdownTimeout)
```

---

## 6. Go versus native-code ownership

| Layer | Language | Owner | Lives in | Purpose |
|---|---|---|---|---|
| CLI, TUI, `/agent`, tools, approval, cache | Go (pure) | LLMTUI | Root module (`internal/...`) | User interface, safety guardrails, provider contract |
| `mlxrt` supervisor, verification, sidecar, memory policy | Go (pure) | LLMTUI | `internal/provider/embedded/mlxrt` | Process lifecycle, `SHA256SUMS` check, IPC, macOS sysctl memory probes |
| Worker entrypoint, checkpoint checks, stop scanner | Go (pure) | LLMTUI | `workers/mlx/cmd/llmtui-mlx-worker`, `workers/mlx/internal/...` | Stdio protocol v2, mixed-precision refusal, affine-mode staging, stop strings |
| `mlxrunner` stdio bridge | Go (pure) | LLMTUI (additive file in vendored Ollama pkg) | `workers/mlx/shim/mlxrunner_llmtui.go` | Exports `LLMTUIOpen`/`Complete`/`Memory`/`Close` without HTTP server |
| Model graphs, tokenizer, sampler, KV prefix cache, renderers/parsers, import | Go | Ollama (`v0.40.22`) | Vendored during `build.sh` | 30+ transformer architectures in Go calling `mlx.*` ops |
| Dynamic loader & CGO MLX-C bindings | Go + C (CGO) | Ollama (`v0.40.22`) | `ollama/mlx/`, `ollama/mlxrunner/xgrammar/` | `dlopen`/`dlsym` wrapper for `libmlxc.dylib` and `libollama_xgrammar.dylib` |
| MLX C ABI layer (`libmlxc.dylib`) | C / C++ | Apple (`ml-explore/mlx-c`) + 2 Ollama patches | Built by `build-mlx-libs.sh` | Stable C entry points over C++ MLX (`+ global_scale` ABI patch) |
| MLX compute engine (`libmlx.dylib`, `libjaccl.dylib`, `mlx.metallib`) | C++ / Metal Shading Language | Apple (`ml-explore/mlx`) | Built by `build-mlx-libs.sh` | Lazy graph compilation, Metal allocator, Metal 4 kernels, distributed backend |
| XGrammar native shim (`libollama_xgrammar.dylib`) | C++ | Ollama + MLC-AI (`xgrammar`) | Built by `build-mlx-libs.sh` | Constrained decoding engine (loaded at model load; unused by LLMTUI today) |

---

## 7. Ollama dependency analysis

- **Exact revision in use:** `github.com/ollama/ollama v0.40.22` (tag resolves to commit `e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694`, enforced in `workers/mlx/build-mlx-libs.sh:29`). The earlier Phase 0 research revision `d39d880` (`v0.40.23-rc0`) is **not** used.
- **How LLMTUI consumes Ollama:**
  - Root `go.mod`: **does not import or require Ollama at all.**
  - `workers/mlx/go.mod`: declares `require github.com/ollama/ollama v0.40.22` (verified by `workers/mlx/go.sum`), with **zero `replace` directives** and **no vendored Ollama source committed to git**.
  - At build time, `workers/mlx/build.sh` copies the `go.sum`-verified Ollama module from `GOMODCACHE` into a throwaway `/tmp` vendor tree, drops in `workers/mlx/shim/mlxrunner_llmtui.go` as `mlxrunner/zz_llmtui_shim.go`, and compiles with `-mod=vendor -trimpath -tags llmtui_mlx_shim`. Upstream Ollama files are never edited in place.
- **Transitive packages pulled into `llmtui-mlx-worker`:** Verified via `go list -tags llmtui_mlx_shim -deps ./cmd/llmtui-mlx-worker`:
  - **66 Ollama packages** and **13 third-party Go modules** (listed in §9).
  - **Used directly:** `mlx`, `mlx/mlxthread`, `mlx/quant`, `mlxrunner`, `mlxrunner/{batch,cache,model,nn,sample,tokenizer}`, `mlxrunner/model/qwen3` (+ other registered architectures), `model/renderers`, `model/parsers`, `create`, `manifest`, `fs/safetensors`, `types/model`, `envconfig`, `api` (message/tool/options structs).
  - **Unused baggage pulled transitively:** `net/http` (via `mlxrunner/server.go`, `api`, `create`, `manifest`), `auth`, `discover`, `llm`, `decision`, `fs/gguf`, `mlxrunner/xgrammar` (and `libollama_xgrammar.dylib` at runtime), plus ~25 niche/audio/TTS/decision architectures registered by `mlxrunner/model/architectures`.
  - **Not pulled in:** `server`, `cmd`, `app`, `llama`, `openai`, `anthropic`.
- **Storage & manifest coupling:** `create.Create` and `model.Open` use Ollama's `manifests-v2` + `blobs/sha256-*` layout rooted at `$OLLAMA_MODELS`. LLMTUI points `OLLAMA_MODELS` strictly at its own private `0700` store (`~/.local/share/llmtui/mlx/store`), never `~/.ollama`.
- **Maintainability assessment:** This is **not** a partial fork — LLMTUI carries zero modified upstream files and only 190 LOC of additive Go shim. However, because Ollama's `mlxrunner` internals (`queuedRequest`, `request`, `runBatchRequests`, `Prepare`, `Runner.Load`) are unexported non-public APIs and Ollama ships rapidly (~50 commits/week in recent releases), every Ollama pin bump will require re-checking the 190-line shim and rebuilding the patched native `libmlxc.dylib` / `libmlx.dylib` pair.

---

## 8. Apple MLX dependency analysis

Verified directly from `/Users/patriknakladal/go/pkg/mod/github.com/ollama/ollama@v0.40.22/{MLX_VERSION,MLX_C_VERSION}` and `cmake/local.cmake`:

- **`ml-explore/mlx`:** pinned commit `14e9a565077f0bcff9537c942ad8e83914a33eb4` (`v0.32.5-87-g14e9a565`, confirmed live by `mlx.Version()` returning `0.32.5-87-g14e9a56`). Built **unpatched** from upstream. Produces `libmlx.dylib` (21 MB), `libjaccl.dylib` (2.4 MB, MLX's RDMA/Thunderbolt collective backend linked by `libmlx.dylib`), and `mlx.metallib` (218 MB, compiled Metal compute kernels).
- **`ml-explore/mlx-c`:** pinned commit `3a6834635226a4c3d72135ade8a5cbc8fd2cfd76` (`v0.8.0-3-g3a68346`). Built with **two Ollama compatibility patches** in `mlx/compat/mlx-c/`:
  1. `0001-mlx-c-gated-delta-update-state-at.patch` (passes `std::nullopt, false` to MLX's updated `gated_delta_update` C++ signature).
  2. `0002-mlx-c-quantized-matmul-global-scale.patch` (**ABI-breaking**: adds `const mlx_array global_scale` parameter to `mlx_quantized_matmul` in `ops.h`/`ops.cpp`). Because Ollama's `mlx/generated.h` calls this 10-argument signature, unpatched upstream or Homebrew `libmlxc.dylib` causes undefined behavior / crashes.

---

## 9. Source-code provenance

### Dependency provenance matrix

| Component | Origin | Exact revision | Language | Build dep | Runtime dep | License | Modified by LLMTUI |
|---|---|---|---|---|---|---|---|
| `llmtui` + `internal/provider/embedded/mlxrt` | LLMTUI-owned | `966512d` | Go | Root module | Main binary | MIT | Original |
| `llmtui-mlx-worker` (`main.go`, `checkpoint`, `stopscan`) | LLMTUI-owned | `966512d` | Go | Worker module | Worker binary | MIT | Original |
| `workers/mlx/shim/mlxrunner_llmtui.go` | LLMTUI-owned (uses Ollama internals) | `966512d` | Go | Worker build | Worker binary | MIT | Original additive file |
| `github.com/ollama/ollama` (66 pkgs) | Ollama upstream | `v0.40.22` (`e6d2dbc`) | Go + C | Worker build | Worker binary | MIT | No (vendored clean + 1 additive shim) |
| `ml-explore/mlx` (`libmlx.dylib`, `libjaccl.dylib`, `mlx.metallib`) | Apple upstream | `14e9a565` (`v0.32.5-87`) | C++ / Metal | CMake | `dlopen` via `libmlxc` | MIT | No |
| `ml-explore/mlx-c` (`libmlxc.dylib`) | Apple upstream + Ollama patches | `3a683463` + 2 patches | C / C++ | CMake | `dlopen` by worker | MIT | No (Ollama patches applied) |
| `ollama_xgrammar` C wrapper | Ollama upstream | `v0.40.22` | C++ | CMake | `dlopen` at model load | MIT | No |
| `mlc-ai/xgrammar` (inside `libollama_xgrammar.dylib`) | Independent third-party | `v0.2.7` | C++ | CMake FetchContent | Static inside `libollama_xgrammar.dylib` | **Apache-2.0 (+ NOTICE)** | No |
| `dlpack` (submodule of `xgrammar`) | Independent third-party | `xgrammar v0.2.7` pin | C/C++ headers | CMake | Compiled into `libollama_xgrammar.dylib` | **Apache-2.0** | No |
| `picojson` (`3rdparty/picojson` in `xgrammar`) | Independent third-party | `xgrammar v0.2.7` pin | C++ header | CMake | Compiled into `libollama_xgrammar.dylib` | **BSD-2-Clause** | No |
| 13 Go worker modules (`levenshtein`, `generic-list-go`, `jsonparser`, `uuid`, `easyjson`, `go-ordered-map/v2`, `x/{crypto,image,mod,sync,sys,text}`, `yaml.v3`) | Independent third-party | Pinned in `workers/mlx/go.mod` | Go | Worker build | Worker binary | MIT / BSD-3-Clause / Apache-2.0 | No |
| `Metal`, `Foundation`, `Accelerate`, `IOKit`, `QuartzCore`, `CoreGraphics`, `CoreFoundation`, `Security`, `libc++.1`, `libSystem` | OS provided | macOS 26.2+ / 27.2 SDK | Native | Link / runtime | macOS | Apple OS EULA | No |

---

## 10. Licensing review

*Note: This is a technical license-compliance audit based on upstream license files, not formal legal advice.*

- **Compatibility with LLMTUI (MIT):** All identified components use permissive licenses (**MIT**, **Apache-2.0**, **BSD-2-Clause**, **BSD-3-Clause**). None are copyleft (no GPL/LGPL/AGPL). Both source reuse and binary redistribution are permitted provided license texts, copyright notices, and Apache-2.0 `NOTICE` files are preserved.
- **Current compliance state (user-built vs redistribution):**
  - **In-repo source only (current draft PR):** Compliant — no third-party source or binaries are committed into git; `workers/mlx/go.mod` references Ollama by module version.
  - **Redistribution readiness: NOT READY.**
    1. `workers/mlx/build-mlx-libs.sh` copies only `$WORK/build/lib/ollama/mlx_metal_v4/*` and omits all license files that Ollama's `cmake/mlx/CMakeLists.txt:222-287` stages into `lib/ollama/`: `MLX_LICENSE`, `MLX_C_LICENSE`, `XGRAMMAR_LICENSE`, `XGRAMMAR_NOTICE` (mandatory under Apache-2.0 §4(d)!), `DLPACK_LICENSE`, `PICOJSON_LICENSE`, plus any fetched MLX sub-dependency licenses.
    2. `THIRD_PARTY_NOTICES.md` and `licenses/` (ask-first files under `CLAUDE.md`) contain no notices for Ollama, Apple MLX, Apple MLX-C, MLC-AI XGrammar, dlpack, or picojson.
    3. Models themselves carry their own upstream licenses (e.g., Apache-2.0 for Qwen3, Gemma Terms of Use for Gemma 4); LLMTUI does not bundle or auto-download models, keeping model licensing squarely with the user.

---

## 11. Native binary inspection

Independently inspected on 2026-12-15 using `file`, `lipo -archs`, `otool -L`, `otool -l`, `vtool -show-build`, `codesign -dv --verbose=4`, `codesign --verify --strict`, `nm -gU`, `strings`, and `go version -m`:

| Artifact | Size | Arch | `minos` / `sdk` | `LC_ID_DYLIB` / `LC_RPATH` | Signing | Build-path strings |
|---|---|---|---|---|---|---|
| `~/.local/bin/llmtui` (`966512d`) | 26 MB | `arm64` | `13.0` / `26.2` | n/a (exe) | ad-hoc (linker-signed), verify OK | n/a |
| `llmtui-mlx-worker` | 20 MB | `arm64` | **`14.0`** / `27.2` | n/a (exe) | ad-hoc (`Identifier=a.out`), verify OK | **0** |
| `libmlx.dylib` | 21 MB | `arm64` | **`26.2`** / `27.2` | `@rpath/libmlx.dylib` / `@loader_path` | ad-hoc, verify OK | **0** |
| `libmlxc.dylib` | 995 KB | `arm64` | **`26.2`** / `27.2` | `@rpath/libmlxc.dylib` / `@loader_path` | ad-hoc, verify OK | **0** |
| `libjaccl.dylib` | 2.4 MB | `arm64` | **`26.2`** / `27.2` | `@rpath/libjaccl.dylib` / `@loader_path` | ad-hoc, verify OK | **0** |
| `libollama_xgrammar.dylib` | 2.4 MB | `arm64` | **`26.2`** / `27.2` | `@rpath/libollama_xgrammar.dylib` / `@loader_path` | ad-hoc, verify OK | **0** |
| `mlx.metallib` | 218 MB | MetalLib v1.2.9 | macOS | n/a | unsigned data file | n/a |

**Key findings from binary inspection:**
- **Clean portability of RPATHs:** All four dylibs use `@rpath/<name>` with `LC_RPATH = @loader_path`, zero absolute `/Users/...` or `/opt/homebrew/...` paths, and `-trimpath=true` on the worker executable.
- **Confirmed macOS deployment target discrepancy:** While `llmtui-mlx-worker` targets macOS `14.0`, **all four dylibs target macOS `26.2`** because `workers/mlx/build-mlx-libs.sh:42` passes `-DOLLAMA_MLX_BACKENDS=metal_v4` (whose CMake preset in `cmake/mlx/CMakePresets.json:60` sets `CMAKE_OSX_DEPLOYMENT_TARGET=26.2`). Ollama also defines preset `mlx_metal_v3` with `CMAKE_OSX_DEPLOYMENT_TARGET=14.0` for macOS 14–26.1. Therefore, **the effective minimum macOS version of the current MLX runtime is macOS 26.2, not macOS 14.0.**
- **Exported patched symbols verified:** `nm -gU libmlxc.dylib` confirmed `_mlx_quantized_matmul`, `_mlx_fast_gated_delta_update`, `_mlx_metal_is_available`, `_mlx_get_active_memory`, and `_mlx_set_wired_limit`.
- **Codesigning & Gatekeeper:** Ad-hoc signatures pass `codesign --verify --strict` locally, but binaries downloaded from the internet onto another Apple Silicon Mac will be blocked by Gatekeeper unless Developer ID signed and notarized (or built locally by the user).

---

## 12. Metal execution verification

Hardware acceleration was independently verified beyond the mere presence of `libmlx.dylib`:

1. **`dyld` library trace (`DYLD_PRINT_LIBRARIES=1` on isolated `probe`):** Confirmed loading of only the colocated `libmlxc.dylib`, `libmlx.dylib`, `libjaccl.dylib`, plus Apple's hardware GPU stack `/System/Library/Extensions/AGXMetalG17G.bundle/Contents/MacOS/AGXMetalG17G` and `IOGPU.framework`. `probe` returned `{"gpu":true,"metal":true,"mlx_version":"0.32.5-87-g14e9a56","ollama":"v0.40.22","protocol":2}`.
2. **`lsof` on live `serve` process:** Confirmed open file descriptor `4r` on `lib/ollama/mlx_metal_v4/mlx.metallib` (218 MiB) and memory-mapped `/System/Library/Extensions/AGXMetalG17G.bundle/Contents/Resources/ds.binary.metallib.g17g-a0`.
3. **Live inference telemetry:** On Qwen3-4B 4-bit, `active` memory reached `2,302,450,704` B (2.14 GiB) in MLX unified memory, `prompt_ms` was `37.97 ms` (14 tokens), and `first_token_ms` was `72.11 ms`.
4. **Gap in diagnostic differentiation:** In `workers/mlx/shim/mlxrunner_llmtui.go:51-57`, `LLMTUIOpen` refuses to start if `!mlx.GPUIsAvailable()` or `mlx.CUDAIsAvailable()`, and calls `mlx.SetDefaultDeviceGPU()`, preventing silent CPU fallback. However, `LLMTUIOpen` does not explicitly assert `mlx.MetalIsAvailable()`, and `readyEvent` in `serve` omits `metal`/`gpu`/device-name fields, so `mlxrt` and `/doctor` infer Metal from successful startup rather than confirming it directly from the handshake.

---

## 13. Worker process architecture

- **Why a separate worker is the right choice:**
  1. Ollama's `package mlx` has an unconditional `func init()` that `dlopen`s `libmlxc.dylib` (with CWD-relative search) at process start — unacceptable in the main `llmtui` binary.
  2. Isolates CGO, C++, Metal driver aborts, and OOM/jetsam kills so a native failure never crashes the TUI or corrupts durable agent state.
  3. Keeps `llmtui`'s root `go.mod` free of Ollama and its 66 packages.
  4. Stdio JSON-lines transport overhead is negligible (~microseconds per token vs ~20 ms/token decode on 4B 4-bit), and verified zero open sockets (`lsof -i` empty).
- **Lifecycle & isolation strengths:**
  - Worker starts lazily on first `Load`, never during startup, `HealthCheck`, or `llmtui doctor`.
  - FD 1 is dup'd to `protoOut` and redirected to stderr so native logs cannot corrupt the protocol stream.
  - Bounded `readyTimeout` (3 m), `cancelTimeout` (30 s, kills unresponsive worker), `shutdownTimeout` (10 s).
  - Stdin EOF triggers cancellation, `running.Wait()`, `Runner.Close()`, and `mlx.ClearStreams()`/`ClearCache()` on the MLX thread; orphan check confirmed `NO_WORKERS_LEFT`.
  - Tool authority remains 100% in `llmtui`; the worker never executes tools.
- **Concrete defects found:**
  - **Unsynchronized `writeJSON` (`workers/mlx/cmd/llmtui-mlx-worker/main.go:100-107`):** Both the stdin reader goroutine (`bad_request`, `busy`, `render`) and the generation goroutine (`delta`, `tool_call`, `done`/`error`) call `protoOut.Write` with no mutex. Concurrent writes exceeding `PIPE_BUF` (4096 B) can interleave and corrupt framing.
  - **Unpatched `mlx/dynamic.go` library search fallback:** If `exeDir/lib/ollama/mlx_metal_v4/libmlxc.dylib` fails to `dlopen`, `mlx.init()` falls through to `exeDir/../lib/ollama` and `repoBuildDirs()` outside `runtimeDir`.
  - **No `waitErr` / `events` backpressure concern on normal chat**, though `events` channel buffer (`256`) can block the stdout reader if the TUI stops draining while `ctx` is active (handled properly by `Provider` cancel watcher + `requestCancel`).

---

## 14. Memory and cache review

### Allocator metrics verified against `ollama/mlx/memory.go`
- `ActiveMemory()` (`mlx_get_active_memory`): live MLX arrays currently allocated (**includes model weights + live transformer KV cache + active graph tensors**).
- `CacheMemory()` (`mlx_get_cache_memory`): MLX's **Metal buffer allocator free-list cache** (recycled buffers waiting for reuse — **NOT** the transformer KV cache).
- `PeakMemory()` (`mlx_get_peak_memory`): cumulative high-water mark since worker start (never reset between turns).
- **No double-counting:** `Active` and `Cache` are disjoint pools; `Active + Cache` is the true Metal buffer memory currently held by the worker. `Peak` is correctly excluded from warning/recycle triggers so historical spikes cannot cause false recycles.
- **Wired memory (`mlxrunner/runner.go:354-387`):** `configureWiredMemory()` calls process-scoped `mlx.SetWiredLimit(min(active, maxRecommended))` — it does not modify global macOS sysctls.

### Context & KV cache correctness
- **Why `CacheMemoryBytes` reported `0 B` while prefix reuse reported `34/54` tokens:** The transformer KV cache lives inside `Runner.cache` (`prefixCache`) as live `*mlx.Array` tensors, so its memory is accounted under **`ActiveMemoryBytes`**, not `CacheMemoryBytes` (`mlx_get_cache_memory` was `0 B` because Ollama called `mlx.ClearCache()` and MLX had no idle freed Metal buffers). Labeling `CacheMemoryBytes` as `"cache"` in TUI `/doctor` and progress notes is misleading; it should be labeled `"allocator cache"`.
- **Context enforcement:** `serve --context N` sizes caches; per-request `options.context_limit` enforces hard prompt refusal (`context_exceeded`) and caps `num_predict` to `limit - promptTokens`. Verified natively at context 64.
- **`req.Isolated` ignored (`internal/provider/embedded/mlxrt/runtime.go:235`):** `prefixCache` is token-keyed, so an isolated verifier request cannot leak incompatible KV state into its answer, **but** forwarding it through the shared `prefixCache` rewinds/pages out the conversation's active prefix path, reducing prefix-cache hit rates during `/agent` runs.
- **KV disk cache disabled:** `OLLAMA_KV_CACHE_DISK_SIZE=0` confirmed effective (`~/Library/Caches/ollama/kv-v1` absent).

### Memory pressure policy critique (MacBook Air M5 32 GiB, passive cooling)
- **What works well:** `hw.memsize` + `kern.memorystatus_vm_pressure_level` (verified against macOS SDK `DISPATCH_MEMORYPRESSURE_*` = 1/2/4) via `golang.org/x/sys/unix` on darwin and clean no-op on non-darwin; safe `float64` ratio checks with no `int64` overflow; small 4B models (~8% of 32 GiB) stay quiet even under desktop `WARN` (level 2) pressure.
- **Weaknesses found:**
  1. **Restart-loop oscillation under sustained OS critical pressure:** If another macOS app keeps `kern.memorystatus_vm_pressure_level == 4` across several turns, `mlxrt` stops the worker after turn $N$, restarts and reloads 2+ GB of weights on turn $N+1$ (losing all KV prefix cache), and immediately kills it again — causing thermal/IO thrashing on a passively cooled MacBook Air. Adding a cooldown or trying `mlx.ClearCache()` first (when `Cache` is large) before recycling would prevent oscillation.
  2. **Over-attribution of `SIGKILL` (`memory.go:126`):** `looksLikeOOM` classifies any `"signal: killed"` as `"likely out of unified memory"`, even though manual `kill -9` or macOS codesign/Gatekeeper kills produce the same signal string.

---

## 15. Model compatibility

### Checkpoint handling & why uniform quantization is required
- **Source inspected:** `mlx-community/Qwen3-4B-Instruct-2507-4bit` (`50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b`, 2.1 GB `model.safetensors`, `config.json` with `quantization: {bits: 4, group_size: 64}` and no `mode` key, plus `tokenizer.json`, `tokenizer_config.json`, `chat_template.jinja`, `generation_config.json`, `model.safetensors.index.json`).
- **Import transformation:** `llmtui mlx import` reads the source read-only, runs `checkpoint.CheckUniformQuantization` and `checkpoint.NormalizeAffineMode` (staging symlinks + normalized `config.json` when headers prove every `.scales` has `.biases`), then invokes Ollama's `create.Create`. This writes 407 per-tensor SafeTensors blobs (~2.1 GB duplicate) + an OCI-style `manifests-v2` file + LLMTUI's `0600` sidecar JSON. No requantization occurs.
- **Origin of uniform-quantization restriction:** Upstream Ollama `v0.40.22` (`create/prequant.go`) reads only global `bits`/`group_size` and ignores per-module overrides (e.g., 8-bit MLPs in 4-bit `gemma-4-E2B-it-MLX-4bit`), causing an MLX runtime shape mismatch at load. LLMTUI's `checkpoint.CheckUniformQuantization` fails fast at import instead. It cannot be safely removed until upstream Ollama supports per-tensor quantization metadata.
- **Minor gap in `NormalizeAffineMode`:** `CheckUniformQuantization` inspects `quantization`, `quantization_config`, and `text_config.quantization`, whereas `NormalizeAffineMode` (`checkpoint.go:104`) only checks top-level `quantization`. Also, re-importing does not garbage-collect orphaned 2+ GB blobs from `$STORE/blobs`.

### Actual model compatibility matrix (Ollama `v0.40.22` + LLMTUI `966512d`)

| Family | Registered architectures in `v0.40.22` `mlxrunner` | Status in LLMTUI | Notes |
|---|---|---|---|
| **Qwen3 (Instruct, uniform quant)** | `Qwen3ForCausalLM` | **Verified (native)** | Verified on `Qwen3-4B-Instruct-2507-4bit` with `--renderer qwen3-vl-instruct`. Upstream default renderer (`qwen3-coder`) mismatches `qwen3` parser. |
| **Qwen3 (Thinking)** | `Qwen3ForCausalLM` | **Implemented upstream, unverified** | Reasoning events stay `unknown`; no thinking checkpoint tested on hardware. |
| **Qwen3 MoE** | *(none — `Qwen3MoeForCausalLM` not registered)* | **Unsupported** | Not registered in `v0.40.22` `mlxrunner`. |
| **Qwen3.5 / Qwen3Next (Dense & MoE)** | `Qwen3_5*`, `Qwen3_5Moe*`, `Qwen3Next*` | **Implemented upstream, unverified** | Mixed-precision checkpoints refused at import; tools fall back to fenced protocol. |
| **Qwen3.6** | *(none registered)* | **Unsupported** | Not registered in `v0.40.22` (`Qwen4Exp*` / `Qwen4Moe*` exist upstream, unverified). |
| **Gemma 4** | `Gemma4ForCausalLM`, `Gemma4ForConditionalGeneration`, `Gemma4Unified*` | **Implemented upstream, unverified** | Mixed 4/8-bit Gemma 4 E2B refused at import; needs uniform checkpoint. Gemma 2/3 unsupported in `mlxrunner`. |
| **Llama** | `LlamaForCausalLM` | **Implemented upstream, unverified** | No native test run; tools fall back to fenced protocol. |
| **GPT-OSS** | *(none registered in `mlxrunner`)* | **Unsupported** | Harmony protocol explicitly reported `unsupported` on MLX. |
| **Other upstream** (`Cohere2Moe`, `DeepseekV41`, `Glm4MoeLite`, `Lfm3`, `Molmo3`, `NemotronH`, `Flint`, `Laguna`, etc.) | Registered in `architectures.go` | **Implemented upstream, unverified** | Unverified on hardware; native tools disabled (fenced fallback). |

---

## 16. Tool and agent integration

- **Tool execution ownership:** 100% in LLMTUI (`internal/tui` + `internal/tools`). The worker only parses model output via Ollama's `parsers.Parser` and emits structured `tool_call` JSON or `malformed_tool_call` error events.
- **Verified behaviors:**
  - Empty worker-supplied tool-call IDs (observed natively from Ollama's `qwen3` parser) pass through empty so `tools.EnsureToolCallIDs` generates session-unique IDs in `internal/tui/app.go`.
  - Unreadable tool calls cancel the worker and wait boundedly for the terminal event before returning `*embedded.MalformedToolCallError`, preventing a wedged/busy worker slot.
  - `internal/tui/mlx_agent_test.go` verifies `/agent` over a real `embedded.Provider` (`engine: mlx`): explicit approval gate before file write, `MalformedToolCallError` recovery into fenced fallback, duplicate-call blocking (`repeat_block` → `no_progress`), and automatic fenced protocol when `NativeTools == false`.
- **Gaps:**
  - **`verifiedToolPairs` (`internal/provider/embedded/mlxrt/runtime.go:26`)** is keyed only on `[2]string{Renderer, Parser}` (`{"qwen3-vl-instruct", "qwen3"}`), not on architecture, `Thinking` capability, or Ollama/worker version. Importing an unverified Qwen3 Thinking model with `--renderer qwen3-vl-instruct` would inherit `NativeTools: true`.
  - **Reasoning separation:** Unit-tested via fake worker (`delta.kind == "reasoning"` → `embedded.DeltaReasoning` → `provider.EventReasoning`), and truthfully advertised as `CapabilityUnknown` until a uniformly quantized thinking checkpoint is verified on hardware.
  - **Interactive `/agent` on real hardware:** Covered by unit/TUI tests and the provider native lane, not yet hand-tested interactively inside `/agent` with real Qwen3-4B.

---

## 17. Runtime integrity and response caching

### Runtime fingerprinting
- `embedded.Provider.RuntimeFingerprint()` hashes `ModelPath`, stat metadata, `ContextSize`, sampling options, and (only when `opts.IsMLX()`) `engine:mlx` + `mlxrt.FingerprintFields`: `["mlx", side.ManifestDigest, side.Renderer, side.Parser, side.WorkerSums]`.
- Because `side.WorkerSums` hashes `SHA256SUMS` (covering `llmtui-mlx-worker`, `libmlx.dylib`, `libmlxc.dylib`, `mlx.metallib`, `libjaccl.dylib`, `libollama_xgrammar.dylib`) and `side.ManifestDigest` content-addresses every weight, config, and tokenizer blob, MLX cache keys cannot collide with GGUF models or stale builds/imports.
- `TestLlamaFingerprintUnchangedByEngineSelection` proves `llama.cpp` fingerprints remain byte-identical to `0b94049`.

### Supply-chain integrity
- **What `VerifyRuntime` protects:** Detects file corruption, partial builds, missing files, symlinks, path traversal in `SHA256SUMS`, and unlisted files inside `runtimeDir` before every worker launch.
- **What it does NOT protect:** Because `SHA256SUMS` sits inside the same user-writable `runtimeDir` as the binaries, an attacker with write access to `~/.local/share/llmtui/mlx/runtime` can replace both a dylib and `SHA256SUMS` (and re-import or edit the sidecar). Unlike `llama.cpp`'s `internal/runtime/pin.json` (embedded in `llmtui`), there is no compiled-in trust anchor yet. This is acceptable for experimental user-built runtimes, but **must** be upgraded to a compiled-in pin file before any managed download (`llmtui runtime install --engine mlx`) ships.
- **Unverified build script:** `workers/mlx/build-mlx-libs.sh` pins Ollama `v0.40.22` → `e6d2dbc2...` and refuses tag drift, which is good design, **but the script itself has not yet been run end-to-end** (the existing libs were built by running the CMake steps manually).

---

## 18. Cross-platform compatibility

Supported LLMTUI release targets (`.github/workflows/release.yml`): `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`, `windows/arm64`, `android/arm64`.

- **Independently verified:**
  - `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...` — **PASS**
  - `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...` — **PASS**
  - `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...` — **PASS**
  - `GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go build ./...` — **PASS**
  - `GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build ./...` — **PASS**
  - `android/arm64` — **Not run** (requires Android NDK with `CGO_ENABLED=1`; `mlxrt` has zero CGO and uses `memory_other.go` on `!darwin`, so no regression mechanism exists).
- **Platform gating:** `mlxrt.Supported()` checks `runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"`. Explicit `engine: mlx` elsewhere returns `ErrUnsupportedPlatform` with no fallback to `llama.cpp`. Default (omitted `engine`) stays `llama.cpp` everywhere.
- **CI impact:** Zero MLX dependencies or build steps in `.github/workflows/ci.yml`; native MLX integration tests skip silently without `LLMTUI_TEST_MLX_*`.

---

## 19. Performance considerations

- **Measured on Apple M5 (32 GiB, `Qwen3-4B-Instruct-2507-4bit`, `v0.40.22` source build):**
  - Warm model load (`serve` ready): `885 ms` (isolated audit run); earlier PoC reported `2.37 s` cold / `0.32 s` warm.
  - Short prompt prefill (14 tokens): `37.97 ms`; TTFT: `72.11 ms`.
  - Multi-turn prefix cache reuse: `34/54` prompt tokens reused (`0.23 s` total turn); tool follow-up: `179/205` tokens reused (`0.93 s`).
  - Cancel latency: `165 ms` (5 deltas to `context.Canceled`).
  - Memory footprint: `2.14 GiB` active, `2.21 GiB` peak, `0 B` allocator cache.
- **Architectural overhead analysis:**
  - Stdio JSON-lines IPC adds sub-millisecond serialization per token; removing the process boundary would **not** meaningfully increase decode tok/s (which is memory-bandwidth bound in Apple Silicon unified memory).
  - **Real performance risks on a passively cooled MacBook Air M5:**
    1. **Import disk cost:** ~1× weight duplication (`2.1 GB` for 4B; ~15–20 GB for a 30B 4-bit model) with no blob garbage collection.
    2. **Memory-pressure recycle churn:** Killing and reloading the worker loses the KV prefix cache and incurs full weight reload + re-prefill.
    3. **Ignored `req.Isolated`:** Verifier prompts in `/agent` can churn the conversation's prefix trie.
    4. **Sustained thermal throttling:** Long-context (32K–64K) and multi-cycle `/agent` runs have not been benchmarked yet.
- **Recommended MLX vs `llama.cpp` benchmark methodology (not executed; requires owner approval):**
  - Use identical architecture and matched 4-bit quantization (e.g., Qwen3-4B-Instruct MLX 4-bit vs Qwen3-4B-Instruct GGUF `Q4_K_M`, temperature 0, fixed seed).
  - Measure cold load, warm load, TTFT, prefill tok/s, decode tok/s, peak RSS + Metal active memory, cancel latency, and prefix-cache hit rate at 1K, 8K, 32K, and 64K contexts across 3 repetitions with thermal cooldown between runs.

---

## 20. Test results

| Verification | Classification | Result | Notes |
|---|---|---|---|
| `gofmt -l .` | **Independently reproduced** | PASS | Zero output |
| `go vet ./...` | **Independently reproduced** | PASS | All 47 packages |
| `golangci-lint run ./...` | **Independently reproduced** | PASS | `0 issues` |
| `go test -count=1 ./...` | **Independently reproduced** | PASS | All 47 packages (12 s) |
| CI `-race` subset (`agent`, `agentverify`, `mcp`, `provider/...`, `tools`, `tui/...`) | **Independently reproduced** | PASS | Zero data races (36 s) |
| `workers/mlx` pure-Go unit tests (`checkpoint`, `stopscan`) | **Independently reproduced** | PASS | 100% pass |
| `TestLlamaFingerprintUnchangedByEngineSelection` | **Independently reproduced** | PASS | Byte-identical to `0b94049` |
| Cross-builds (`linux/{amd64,arm64}`, `windows/{amd64,arm64}`, `darwin/amd64`) | **Independently reproduced** | PASS | `CGO_ENABLED=0` |
| `llmtui doctor` against real `local-mlx` config | **Hardware-verified** | PASS | Verified engine, worker, import, reachability; no worker started |
| Isolated Ollama-free `probe` + `serve` (`env -i HOME=<tmp> PATH=/usr/bin:/bin`) | **Hardware-verified** | PASS | Zero sockets, zero `$HOME` writes, `mlx.metallib` + `AGXMetalG17G` mapped |
| `TestEmbeddedMLXProviderIntegration` (8 subtests, Qwen3-4B) | **Hardware-verified** | PASS | 8/8 pass (4.67 s), `NO_WORKERS_LEFT` |
| `mlx_agent_test.go` (`/agent` approval, recovery, duplicate block, fenced fallback) | **Mock-verified** (real `embedded.Provider`, scripted `Runtime`) | PASS | Passes under `-race` |
| `mlxrt` memory pressure & OOM hints (`memory_test.go`, `runtime_unix_test.go`) | **Mock-verified** (fake worker subprocess + stubbed sysctl) | PASS | Passes under `-race` |
| `workers/mlx/build-mlx-libs.sh` end-to-end run | **Not verified** | Blocked (needs approval for ~20 min compile) | Libraries built by hand with same commands |
| Reasoning separation on a thinking model | **Not verified** | Blocked (no thinking MLX checkpoint installed) | Reported as `unknown` |
| `llama.cpp` native GGUF integration test (`LLMTUI_TEST_GGUF`) | **Not verified** | Skipped (configured GGUF path absent on disk) | Unit/golden tests pass |
| MLX vs GGUF performance benchmark | **Not verified** | Blocked (needs approval) | No speed claim made |

---

## 21. Architectural scorecard

**Scoring methodology:** 0–3 = fundamentally flawed/broken; 4–5 = works in prototype but has major unresolved gaps; 6–7 = solid core design with specific gaps to fix before production; 8–9 = strong production-grade engineering with minor polish items; 10 = fully proven at scale. Unverified areas are capped honestly rather than extrapolated.

| Category | Score | Evidence | Main concerns |
|---|---:|---|---|
| Go architecture | 8.5 | Clean `embedded.Runtime` seam, one-way deps, zero upward imports, race-free | Minor: `req.Isolated` dropped; `writeJSON` unmutexed in worker |
| Genuine native MLX execution | 9.0 | `libmlx.dylib` + `libmlxc.dylib` + `mlx.metallib` mapped and executing | Import requires 1× repacked blob copy |
| Metal acceleration | 8.5 | `dyld`/`lsof` prove `AGXMetalG17G` + `mlx.metallib`; refuses non-GPU | `ready` event omits explicit `metal`/device confirmation |
| Independence from installed Ollama | 9.0 | Verified with empty `HOME`, `PATH=/usr/bin:/bin`, zero sockets | Still depends on Ollama's manifest format & patched `mlx-c` ABI |
| Dependency isolation | 9.5 | Root `go.mod`/binary have 0 Ollama/MLX deps; `llamart` untouched | Worker pulls 66 Ollama pkgs including unused `net/http` & `xgrammar` |
| Source-code provenance | 8.0 | Exact pinned tags/commits (`v0.40.22`, `14e9a56`, `3a68346`, `xgrammar v0.2.7`) | `build-mlx-libs.sh` not yet run end-to-end |
| Licensing compliance | 5.5 | All deps permissive (MIT/Apache-2.0/BSD); in-repo source clean | Missing `XGRAMMAR_NOTICE`/license staging & `THIRD_PARTY_NOTICES.md` for redistribution |
| Worker lifecycle | 8.0 | Bounded timeouts, stdin-EOF shutdown, crash restart, zero orphans | Unsynchronized `writeJSON`; unpatched `mlx/dynamic.go` fallback roots |
| Memory management | 7.0 | Disjoint active+cache accounting, process-scoped wired limit, pressure recycle | Sustained critical OS pressure can oscillate; `"cache"` label ambiguity; `SIGKILL` over-attributed |
| Context and KV-cache correctness | 7.5 | Hard `context_limit`, real `cached_prompt_tokens` reuse, disk cache disabled | `req.Isolated` not forwarded (can churn prefix trie in `/agent`) |
| Tool calling | 7.5 | Native Qwen3 verified, TUI ID assignment, malformed recovery, fenced fallback | Only 1 model verified; `verifiedToolPairs` not scoped by arch/thinking/version |
| Agent integration | 8.0 | Full `/agent` approval, recovery, duplicate block tested over `embedded.Provider` | Interactive `/agent` on real MLX hardware not yet hand-tested |
| Security architecture | 7.5 | Scrubbed env, no network listener, read-only source, worker executes no tools | Unpatched `mlx/dynamic.go` search fallback; `SHA256SUMS` in writable dir |
| Runtime integrity | 6.5 | Per-launch SHA-256 + symlink/unlisted-file check | No compiled-in trust anchor (unlike `internal/runtime/pin.json`) |
| Build reproducibility | 5.5 | Pins verified by commit; zero build-path strings | `build-mlx-libs.sh` unrun end-to-end; hardcoded `metal_v4` (`minos 26.2`) |
| Cross-platform compatibility | 9.0 | 5 cross-builds verified `CGO_ENABLED=0`; explicit error, no fallback | `android/arm64` not run (needs NDK; no MLX code touched) |
| Regression prevention | 9.5 | Zero diff in `llamart`/`runtime`/`go.mod`; golden fingerprint + 47 pkgs pass | Native `llama.cpp` lane skipped (no local GGUF at configured path) |
| Performance | N/A | Sanity metrics look strong (885 ms warm load, 38 ms prefill, cache reuse) | No controlled MLX vs GGUF benchmark run yet |
| Maintainability | 7.5 | Only 190 LOC shim; clean package separation | Tracks unexported Ollama internals; ~50 upstream commits/week |
| Distribution readiness | 4.0 | Clean `@loader_path` dylibs | `minos 26.2` (`metal_v4`), ad-hoc signing (not notarized), missing license bundle, ~245 MB payload |
| Production readiness | 5.0 | Solid experimental milestone on Qwen3-4B | Single verified model, no reasoning verification, P1 items open |

**Overall assessment:** **Architectural quality is strong (8.5/10)** — the process isolation, pure-Go main binary, genuine Metal/MLX execution, and regression protection are well engineered. **Implementation completeness & distribution readiness are experimental (5.0/10)** and accurately labeled as such.

---

## 22. Prioritized findings

*(No P0 findings were discovered: existing `llama.cpp`, GGUF, remote providers, tools, approval gates, and data integrity are unaffected.)*

### F-01 (P1) — Missing upstream license & Apache-2.0 NOTICE staging for native MLX libraries
- **Affected:** `workers/mlx/build-mlx-libs.sh`, `workers/mlx/build.sh`, `THIRD_PARTY_NOTICES.md`
- **Description & Evidence:** `lsof` confirmed `libollama_xgrammar.dylib` is loaded on every model load (`mlxrunner/runner.go:253`), statically linking Apache-2.0 MLC-AI `xgrammar v0.2.7` (with a `NOTICE` file), Apache-2.0 `dlpack`, and BSD-2-Clause `picojson`. `build-mlx-libs.sh:46` copies only `mlx_metal_v4/*` and omits all license/NOTICE files that `cmake/mlx/CMakeLists.txt:222-287` generates.
- **Root cause:** `build-mlx-libs.sh` copies from the build subdirectory rather than running `cmake --install` (which installs `MLX_LICENSE`, `MLX_C_LICENSE`, `XGRAMMAR_LICENSE`, `XGRAMMAR_NOTICE`, `DLPACK_LICENSE`, `PICOJSON_LICENSE`).
- **Impact:** Blocks lawful binary redistribution of the worker runtime.
- **Remediation:** Stage all upstream license/NOTICE files into the runtime bundle (and update `THIRD_PARTY_NOTICES.md` before any release).
- **Complexity / Risk:** Low / Very low. **Validation:** Inspect built runtime dir for all 6+ license/NOTICE files. **Approval:** Required before editing `THIRD_PARTY_NOTICES.md`/`licenses/` (`CLAUDE.md`).

### F-02 (P1) — `metal_v4` hardcoding restricts MLX runtime to macOS 26.2+ and `build-mlx-libs.sh` is unverified end-to-end
- **Affected:** `workers/mlx/build-mlx-libs.sh:42`, `workers/mlx/build.sh:28,57-64`
- **Description & Evidence:** `vtool -show-build` proved all four dylibs have `minos 26.2` while `llmtui-mlx-worker` has `minos 14.0`. `cmake/mlx/CMakePresets.json` shows `metal_v4` requires macOS 26.2+ while `metal_v3` targets macOS `14.0`. Additionally, `build-mlx-libs.sh` has never been executed end-to-end.
- **Root cause:** `build-mlx-libs.sh` hardcodes `-DOLLAMA_MLX_BACKENDS=metal_v4` and `build.sh` hardcodes `mlx_metal_v4`.
- **Impact:** Fails to load on macOS 14–26.1 Apple Silicon Macs; build script could harbor subtle shell/CMake regressions.
- **Remediation:** Support selecting `metal_v3` (`minos 14.0`) vs `metal_v4` (`minos 26.2`) — or auto-selecting via `sw_vers` like Ollama's `ollama_default_mlx_backends` — and run `build-mlx-libs.sh` end-to-end once.
- **Complexity / Risk:** Low / Low. **Validation:** End-to-end script run + `vtool -show-build` + native test. **Approval:** Required for ~20-minute native build.

### F-03 (P1) — Unpatched `mlx/dynamic.go` library fallback search outside verified `runtimeDir`
- **Affected:** `workers/mlx/build.sh`, vendored `github.com/ollama/ollama/mlx/dynamic.go:98-179`
- **Description & Evidence:** `mlx.init()` tries `exeDir/lib/ollama` first, but on any `dlopen` failure falls through to `exeDir/../lib/ollama` and `repoBuildDirs()` (CWD and ancestor `go.mod` `build/` / `dist/`).
- **Root cause:** `workers/mlx/build.sh` adds the `mlxrunner` shim but does not constrain `mlx/dynamic.go`.
- **Impact:** If the verified dylib fails to load (e.g. macOS version mismatch), the worker can silently load an unverified dylib from a parent directory or repo checkout.
- **Remediation:** Verify `probe`/startup `LoadedLibraryPath()` sits strictly under `runtimeDir` inside `llmtui-mlx-worker` (and abort before `ready` if not), or patch `libOllamaRoots()` in `build.sh` to return only `filepath.Join(exeDir, "lib", "ollama")`.
- **Complexity / Risk:** Low / Low. **Validation:** Unit/integration check that loading outside `runtimeDir` fails hard. **Approval:** Standard code change (requires worker rebuild + re-import).

### F-04 (P1) — Unsynchronized concurrent `writeJSON` to worker stdout pipe
- **Affected:** `workers/mlx/cmd/llmtui-mlx-worker/main.go:100-107, 321, 335, 349, 359, 446-466`
- **Description & Evidence:** Both the stdin loop goroutine (`serve`) and the spawned `generate` goroutine invoke `writeJSON` → `protoOut.Write` with no synchronization.
- **Root cause:** Missing `sync.Mutex` around `protoOut.Write`.
- **Impact:** Under concurrent requests (e.g., `render` or `busy` error while streaming a large `tool_call` > 4096 B), stdout JSON lines can interleave and break framing.
- **Remediation:** Guard `protoOut.Write` with a package-level `protoMu sync.Mutex`.
- **Complexity / Risk:** Trivial / None. **Validation:** `go test -race` + concurrent request test. **Approval:** Standard code change (triggers worker rebuild).

### F-05 (P1 for redistribution) — `SHA256SUMS` stored in writable `runtimeDir` is not a supply-chain trust anchor
- **Affected:** `internal/provider/embedded/mlxrt/verify.go`
- **Description & Evidence:** `VerifyRuntime` trusts `filepath.Join(runtimeDir, "SHA256SUMS")` on disk rather than digests compiled into `llmtui` (contrast `internal/runtime/pin.json`).
- **Root cause:** Appropriate for local user-built binaries (non-reproducible across machines), insufficient for distributed binaries.
- **Impact:** Catches corruption and drift, not malicious replacement of both binary and checksum file.
- **Remediation:** Keep `SHA256SUMS` for user-built overrides (reported as unverified override in `doctor`, matching `llamart` tiers 1–2), and introduce a compiled-in `pin_mlx.json` when/if prebuilt MLX archives are distributed.
- **Complexity / Risk:** Medium / Low. **Approval:** Ask-first (distribution/pinning).

### F-06 (P2) — Memory pressure recycle lacks cooldown/hysteresis under sustained OS critical pressure
- **Affected:** `internal/provider/embedded/mlxrt/memory.go:46-95`, `runtime.go:346-352, 468-490`
- **Description & Evidence:** When `kern.memorystatus_vm_pressure_level >= 4` persists due to other apps, every turn reloads the worker (0.3–2.4 s, zero prefix reuse) and immediately kills it afterward. Also `looksLikeOOM` labels any `"signal: killed"` as `"likely out of unified memory"`.
- **Root cause:** Stateless per-turn threshold evaluation without hysteresis or distinction between `SIGKILL` causes.
- **Impact:** Latency spikes, lost KV cache, and extra thermal load on passively cooled MacBook Air M5 during system-wide pressure.
- **Remediation:** Add a recycle cooldown or a worker `clear_cache` op before full recycle when only `Cache` is large; soften `signal: killed` wording to `"possible out of unified memory or external SIGKILL"`.
- **Complexity / Risk:** Low / Low. **Validation:** Unit tests in `memory_test.go` and `runtime_unix_test.go`.

### F-07 (P2) — `req.Isolated` ignored on MLX path
- **Affected:** `internal/provider/embedded/mlxrt/runtime.go:235-296`
- **Description & Evidence:** `embedded.GenRequest.Isolated` is not sent in `wireGenerate`, so `/agent` contract/verifier calls traverse the shared `prefixCache` trie.
- **Root cause:** Omitted from protocol v2.
- **Impact:** No data leak (trie is token-keyed), but evicts/rewinds the active conversation prefix path during `/agent` verification.
- **Remediation:** Forward `isolated: bool` in a future protocol update or evaluate isolated prompts with a non-persisting cache session if Ollama exposes one.
- **Complexity / Risk:** Medium / Low.

### F-08 (P2) — `verifiedToolPairs` is too coarsely keyed and reasoning/additional families are unverified
- **Affected:** `internal/provider/embedded/mlxrt/runtime.go:26-28`, `importer.go:134-136`
- **Description & Evidence:** Keyed only on `{Renderer, Parser}`, ignoring architecture, `Thinking`, and Ollama version.
- **Root cause:** Initial single-model Phase 2 shortcut.
- **Impact:** Importing an unverified Qwen3 Thinking checkpoint with `--renderer qwen3-vl-instruct` would advertise `NativeTools: supported` without hardware verification.
- **Remediation:** Key verification on `{Architecture, Renderer, Parser, Thinking}` (or record verified Ollama version), and validate a thinking model + additional families before widening.
- **Complexity / Risk:** Low / Low.

### F-09 (P2) — Misleading `"cache"` label in `/doctor` and `ready` event omits explicit Metal confirmation
- **Affected:** `internal/tui/commands_local.go:725`, `workers/mlx/cmd/llmtui-mlx-worker/main.go:260-272`
- **Description & Evidence:** `CacheMemoryBytes` (`mlx_get_cache_memory`, allocator free-list) is displayed as `"cache 0 B"`, easily confused with transformer KV cache (which lives inside `ActiveMemoryBytes`). `readyEvent` omits `metal: bool`.
- **Remediation:** Rename display label to `allocator cache` (or `buffer cache`) and include `metal: mlx.MetalIsAvailable()` in `readyEvent`.
- **Complexity / Risk:** Trivial / None.

### F-10 (P3) — Store blob accumulation & `NormalizeAffineMode` nesting gap & `CLAUDE.md` package count
- **Affected:** `internal/cli/mlx.go`, `workers/mlx/internal/checkpoint/checkpoint.go:104`, `CLAUDE.md:8`
- **Description:** Re-importing leaves unreferenced multi-GB blobs in `store/blobs` (no `llmtui mlx prune`); `NormalizeAffineMode` checks only top-level `quantization` (not `text_config.quantization`); `CLAUDE.md` still says 46 packages instead of 47.
- **Remediation:** Add `llmtui mlx prune` (or clean stale blobs on re-import), mirror `CheckUniformQuantization`'s 3-block check in `NormalizeAffineMode`, and update `CLAUDE.md` with owner approval.

---

## 23. Distribution recommendation

| Option | Complexity | Ollama-free UX | Licensing | Reproducibility / Security | macOS Compat | Maintenance | Verdict |
|---|---|---|---|---|---|---|---|
| **A. User-built worker (current)** | Low for maintainers, high for users (Xcode + Metal Toolchain + CMake + 20 min compile) | Yes | Clean (no binary shipped) | Local ad-hoc signed; no pin needed | Matches host (`metal_v3`/`v4`) | Low | **Best for experimental stage (now)** |
| **B. Bundled in LLMTUI release archive** | High | Best | Must bundle all 6+ licenses/NOTICE | Compiled-in pins; needs Apple Dev ID + notarization | Must ship `metal_v3` (~245 MB) or both (~490 MB!) | Medium | **Rejected** — bloats every macOS download by 245+ MB even for non-MLX users |
| **C. Opt-in `llmtui runtime install --engine mlx`** (GitHub Release archive built from pinned sources) | Medium | Excellent (no Ollama/Xcode/Python) | Clean once licenses + `XGRAMMAR_NOTICE` bundled | Compiled-in `pin_mlx.json` SHA-256 (matches `llama.cpp` pattern); needs Dev ID + notarization for seamless Gatekeeper UX | Ship `metal_v3` (`minos 14.0`) + optional `metal_v4` (`minos 26.2`) | Medium (rebuild on Ollama bump) | **Recommended long-term architecture** |
| **D. Download & extract from official Ollama releases** | Medium | Fragile (coupled to Ollama packaging layout) | Complex (bundled whole app) | Breaks on upstream packaging shifts | Matches Ollama | Brittle | **Not recommended** |
| **E. Direct upstream MLX/MLX-C without Ollama Go runner** | Very high (must rewrite 30+ model graphs, tokenizers, KV caches) | Yes | Cleanest | High | Full control | Unacceptable | **Rejected** |
| **F. Extracted standalone Go MLX module** | High (forking 60+ fast-moving packages) | Yes | Clean | High | Full control | Very high churn | **Only if Ollama breaks compatibility repeatedly** |

**Preferred path:** Keep **Option A** while `engine: mlx` is experimental (after fixing `build-mlx-libs.sh` to support `metal_v3` and stage licenses). When moving to general availability, adopt **Option C** (`llmtui runtime install --engine mlx` downloading a dedicated, opt-in, `pin_mlx.json`-verified archive built from pinned sources via Option E's source-build pipeline — never bloating the main `llmtui` release archive). Note that without an Apple Developer account for Developer ID signing + notarization, macOS Gatekeeper will quarantine downloaded dylibs unless users clear quarantine or build locally (Option A).

---

## 24. Recommended improvements (prioritized, do not execute without approval)

1. **Before merging PR #246 (as experimental):**
   - Fix `writeJSON` mutex in `workers/mlx/cmd/llmtui-mlx-worker/main.go` (F-04).
   - Enforce `LoadedLibraryPath()` inside `runtimeDir` in the worker or restrict `mlx/dynamic.go` search roots (F-03).
   - Support `metal_v3` / auto-detect in `build-mlx-libs.sh` & `build.sh`, copy all upstream license/NOTICE files, and run `build-mlx-libs.sh` end-to-end once (F-01, F-02).
   - Rename `/doctor` `"cache"` label to `"allocator cache"`, soften `"signal: killed"` OOM wording, and tighten `verifiedToolPairs` key to include `Architecture` + `Thinking` (F-06, F-08, F-09).
   - Update `CLAUDE.md` package count 46 → 47 (ask-first).
2. **Before removing the "experimental" label:**
   - Verify reasoning separation on a uniformly quantized thinking model (Phase 4).
   - Hand-test interactive TUI multi-turn, tools, `/agent`, model switch, and clean exit (Phase 3/4).
   - Add cooldown/hysteresis to memory pressure recycling (F-06).
   - Run controlled MLX vs `llama.cpp` GGUF benchmark on matched quantization (Phase 6).
   - Add `llmtui mlx prune` for orphaned blobs (F-10) and `isolated` request handling (F-07).
3. **Before any prebuilt worker distribution (ask-first release surface):**
   - Update `THIRD_PARTY_NOTICES.md` and `licenses/` (F-01).
   - Introduce compiled-in `pin_mlx.json` (F-05) and opt-in `llmtui runtime install --engine mlx`.
   - Establish Developer ID signing & Apple notarization (or document local build / quarantine steps).

---

## 25. Remaining verification requirements

- Run `workers/mlx/build-mlx-libs.sh` end-to-end once (with approval for ~20 min `JOBS=4` niced build).
- Verify a uniformly quantized thinking checkpoint natively (reasoning deltas, thinking toggle, tool calls with thinking on/off).
- Verify at least one non-Qwen3 family (e.g., uniform Llama or Gemma 4) natively.
- Interactive TUI hand-test: multi-turn prefix reuse, tool approval, `/agent` run, model switch, exit with `pgrep -fl llmtui-mlx-worker` empty.
- Controlled MLX vs `llama.cpp` GGUF benchmark (matched architecture and 4-bit quant, 1K/8K/32K/64K context).

---

## 26. Production readiness assessment

- **Experimental release (opt-in, user-built, macOS 26.2+ on Apple Silicon, Qwen3-4B Instruct):** **Nearly ready** — ready to merge as experimental once F-02 (`build-mlx-libs.sh` end-to-end verification + `metal_v3` clarity), F-03 (library load boundary check), and F-04 (`writeJSON` mutex) are closed.
- **Stable production release / prebuilt distribution:** **Not ready** — blocked on licensing notice staging (F-01), macOS 14–26.1 (`metal_v3`) support (F-02), compiled-in trust anchor & Apple notarization (F-05), reasoning & multi-family native validation (Phase 4), and MLX vs GGUF benchmarking (Phase 6).

---

## 27. Final decision matrix

| Question | Answer | Evidence |
|---|---|---|
| Is LLMTUI still primarily a Go application? | **Yes** | 47 Go packages; `llmtui` binary links only 4 OS libraries, zero Ollama/MLX deps (`go version -m`). |
| Is the MLX worker implemented primarily in Go? | **Yes (orchestration & model graphs), with native C/C++/Metal compute** | Worker + 66 Ollama Go packages drive Apple MLX C++/Metal via CGO + `dlopen`. |
| Is the implementation pure Go? | **No** | Worker builds with `CGO_ENABLED=1` and `dlopen`s C/C++ MLX, MLX-C, JACCL, and XGrammar dylibs (`otool -L`, `dyld`). |
| Does inference use Apple's native MLX framework? | **Yes** | `libmlx.dylib` (`0.32.5-87-g14e9a56`) + `libmlxc.dylib` (`3a68346`) verified loaded and executing (`probe`, `lsof`). |
| Does inference use Metal GPU acceleration? | **Yes** | `dyld` + `lsof` confirm `AGXMetalG17G.bundle` GPU driver, `IOGPU.framework`, and open `mlx.metallib` (218 MiB); `LLMTUIOpen` refuses non-GPU. |
| Is inference performed locally? | **Yes** | Verified with zero network sockets (`lsof -i` empty) and offline local store. |
| Is inference performed inside the main LLMTUI process? | **No** | Runs in a child process (`llmtui-mlx-worker`) spawned by `mlxrt.Runtime.Load`. |
| Is inference performed inside an LLMTUI-managed worker? | **Yes** | Supervised by `internal/provider/embedded/mlxrt` over private stdin/stdout pipes with bounded shutdown. |
| Is an installed Ollama executable required? | **No** | Verified in `env -i HOME=<empty-tmp> PATH=/usr/bin:/bin`. |
| Is a running Ollama server required? | **No** | Verified with `lsof -i` showing zero sockets. |
| Is the Ollama API required? | **No** | Custom JSON-lines v2 stdio protocol; `mlxrunner` HTTP server bypassed by shim. |
| Are Ollama-derived source components required? | **Yes** | `workers/mlx/go.mod` requires `github.com/ollama/ollama v0.40.22` (66 Go packages compiled into the worker). |
| Are Ollama-specific native libraries required? | **Yes** | `libmlxc.dylib` requires Ollama's ABI-changing `global_scale` patch; `libollama_xgrammar.dylib` is loaded at model load (`lsof`). |
| Can the runtime be distributed independently? | **Yes, with prerequisites** | All deps are permissively licensed and `@loader_path`-portable, but license/NOTICE staging, `metal_v3` (`minos 14.0`), compiled-in pins, and Apple signing/notarization are still needed. |
| Is Python required at runtime? | **No** | Verified in isolated run; zero Python invocations or libraries. |
| Is Swift required at runtime? | **No** | Verified via `otool -L` and `dyld`. |
| Is CGO required to build the worker? | **Yes** | `workers/mlx/build.sh` requires `CGO_ENABLED=1` and Xcode CLT. |
| Is CGO required for the main LLMTUI binary because of MLX? | **No** | `internal/provider/embedded/mlxrt` is pure Go; `llmtui` cross-builds cleanly with `CGO_ENABLED=0` on Linux/Windows/darwin-amd64 (`Makefile` uses `CGO_ENABLED=1` on darwin/android for `llama.cpp`/purego, unchanged from `0b94049`). |
| Are native MLX checkpoints loaded directly? | **No** | Require explicit `llmtui mlx import` into LLMTUI's private store first. |
| Is model repacking or conversion required? | **Yes (repacking, not requantization)** | Splits SafeTensors shards into per-tensor blobs + `manifests-v2` (~1× disk copy); weights stay MLX quantized tensors; source dir stays read-only. |
| Is GGUF required for MLX inference? | **No** | Pure SafeTensors/MLX tensor blobs; no GGUF involved. |
| Can native dependencies be reproduced from source? | **Designed to, not yet verified end-to-end** | Local libs were built from pinned sources manually; `workers/mlx/build-mlx-libs.sh` has not yet been run end-to-end. |
| Is source-code reuse correctly licensed? | **In-repo: Yes; Binary redistribution: Incomplete** | All licenses are permissive (MIT/Apache-2.0/BSD), but `XGRAMMAR_NOTICE` and upstream license files are not yet staged or listed in `THIRD_PARTY_NOTICES.md`. |
| Does existing llama.cpp functionality remain intact? | **Yes** | Zero diff in `llamart`, `internal/runtime`, `go.mod`; golden fingerprint byte-identical to `0b94049`. |
| Do existing remote providers remain intact? | **Yes** | Zero diff in `openai`, `ollama`, `mock`; all 47 packages + race suite pass. |
| Is the implementation suitable for long-term maintenance? | **Yes, with budgeted pin maintenance** | Only 190 LOC shim (no fork), though Ollama bumps require checking unexported `mlxrunner` internals and rebuilding patched `mlx-c`. |
| Is it ready for an experimental release? | **Almost (after F-02, F-03, F-04)** | Strong foundation; fix worker stdout mutex, library-path guard, and verify `build-mlx-libs.sh` first. |
| Is it ready for a stable production release? | **No** | Needs licensing staging, `metal_v3` macOS 14+ support, thinking/multi-family native verification, benchmark, and distribution signing/pinning. |
| Is a major architectural redesign necessary? | **No** | The managed-worker + Go `mlxrunner` + Apple MLX/Metal architecture is sound. |

---

## 28. Final recommendation

### Selected recommendation: **B — Retain the architecture with targeted improvements**

**Why B is the right decision:**
The core architectural choices — keeping `llmtui` pure Go for MLX, isolating CGO/C++/Metal inside an LLMTUI-managed stdio worker, reusing Ollama `v0.40.22`'s Go MLX model implementations through a 190-line additive shim instead of maintaining a fork or rewriting 30+ transformer architectures, and keeping `llama.cpp` byte-for-byte untouched — are independently verified as sound, native, and well-isolated. Replacing the worker with in-process MLX (Option D) would reintroduce startup `dlopen`, crash risk, and `go.mod` pollution for zero decode speedup. Forking or trimming Ollama's 66 packages right now (Option C) would create immediate maintenance drag far larger than the 190-line shim; only revisit trimming if upstream Ollama churn becomes prohibitive.

**Keep unchanged:**
- `internal/provider/embedded/llamart/`, `internal/runtime/`, `go.mod`, `go.sum`, `third_party/`, and the default `llama.cpp` path.
- The separate-module managed worker boundary (`workers/mlx/`) and private stdin/stdout JSON-lines protocol (no HTTP server).
- Tool execution, approval, and recovery ownership inside `llmtui`.
- Explicit opt-in `engine: mlx` selection with zero silent fallback.

**Improve (targeted, low regression risk):**
1. *Pre-merge of draft PR #246 (experimental):* Add `protoMu` around `writeJSON` (F-04); verify `LoadedLibraryPath()` is inside `runtimeDir` (F-03); add `metal_v3` support + license copying to `build-mlx-libs.sh` and run it end-to-end once (F-01, F-02); relabel `/doctor` `"allocator cache"`, soften `SIGKILL` hint, and include `Architecture`+`Thinking` in `verifiedToolPairs` (F-08, F-09).
2. *Post-merge / pre-stable:* Verify a thinking model and a second model family natively (Phase 4); add memory-pressure recycle cooldown (F-06); forward `req.Isolated` (F-07); add `llmtui mlx prune` (F-10); run MLX vs GGUF benchmark (Phase 6).
3. *Pre-distribution (ask-first):* Stage `THIRD_PARTY_NOTICES.md` + `licenses/`, design `pin_mlx.json` + `llmtui runtime install --engine mlx`, and decide on Apple Developer ID signing/notarization vs user-built distribution.

**Items requiring explicit owner approval before acting:**
- Running `workers/mlx/build-mlx-libs.sh` end-to-end (~20 min compile, `JOBS=4`, niced).
- Downloading/running a uniformly quantized thinking MLX model and a matched GGUF benchmark model.
- Editing `CLAUDE.md` (package count 46 → 47), `THIRD_PARTY_NOTICES.md`, `licenses/`, `Makefile` `dist-*` targets, or `.github/workflows/`.
- Committing or pushing any follow-up changes to PR #246.

---

## Remediation Addendum (2026-12-15)

*The audit findings in §§1–27 above are preserved verbatim as the historical baseline at commit `966512d2cd653631dc9a2eb9503c2311751d1acc`. This addendum records subsequent remediation work on `feat/mlx-runtime-feasibility` (full details in [mlx-audit-remediation.md](mlx-audit-remediation.md) and [ADR 0020](decisions/0020-mlx-runtime-distribution.md)).*

### Remediated and verified

- **F-04 (P1 — Protocol concurrency) — Closed:** Introduced `workers/mlx/internal/proto/writer.go` (`proto.Writer` with `sync.Mutex` and short-write `writeAll` loop) and wired it into `workers/mlx/cmd/llmtui-mlx-worker/main.go`. Verified with `go test -race ./internal/proto/...` (concurrent 16 KiB frames on `os.Pipe`, short writes, write failures, backpressure shutdown) and native protocol v3 runs.
- **F-03 (P1 — Pre-`dlopen` native library boundary) — Closed:** Added `workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch` (restricts `mlx/dynamic.go`'s `libOllamaRoots()` strictly to `<exeDir>/lib/ollama`, removes parent/CWD/repo fallbacks and `OLLAMA_LLM_LIBRARY` override) applied cleanly with `patch -p1 --fuzz=0` in `workers/mlx/build.sh`, plus post-`dlopen` defense-in-depth validation in `workers/mlx/internal/libguard/`. Verified with race unit tests and a hardware negative test confirming parent-directory fallback is refused pre-`dlopen`.
- **F-06 (P2 — Memory pressure & `SIGKILL`) — Closed:** Added `ClearCache` shim + protocol v3 `clear_cache` op (reclaims unused allocator buffers before recycling when cache ≥ 64 MiB), 60 s cooldown preventing OS-pressure recycle oscillation while never suppressing self-critical (≥ 80% host RAM) recycles, and separated explicit OOM errors from qualified `SIGKILL` termination diagnostics. Verified with unit/race tests and native `clear_cache` run.
- **F-07 (P2 — `GenRequest.Isolated`) — Closed:** Implemented `CompleteIsolated` via an ephemeral `mlxrunner.Runner` sharing read-only `Model`/`Tokenizer`/`mlxThread` with a fresh slot KV cache, forwarded via protocol v3 `isolated: true` (protocol v2 loudly refuses `Isolated: true`). Verified on hardware with Qwen3-4B: after an isolated verifier turn (`cached=0`), Conversation A's subsequent turn reused `58/74` prompt tokens.
- **F-08 (P2 — Native tool verification) — Closed for non-thinking Qwen3-4B (thinking model remains Phase F):** Replaced `verifiedToolPairs` with `verifiedToolProfiles` keyed on `{Architecture, Renderer, Parser, Thinking, OllamaVersion}`; sidecars now record `ollama_version` and `protocol_version`.
- **F-09 (P2 — Diagnostics & Metal confirmation) — Closed:** Renamed `"cache"` to `"allocator cache"`, added `LLMTUIOpen` assertion on `mlx.MetalIsAvailable()`, added `gpu`/`metal`/`device`/`variant`/`patch_sha256` to `ready` and `NativeDiagnostics`, and confirmed `llmtui doctor` stays lightweight without starting a worker. Verified on hardware (`metal: true`, `device: "metal"`, `lsof -i` = 0 sockets).
- **F-10 (P3 — Quantization normalization & safe store pruning) — Code closed; `CLAUDE.md` edit pending approval:** `NormalizeAffineMode` now handles `quantization`, `quantization_config`, and `text_config.quantization` consistently while rejecting conflicts. Added `flock`-locked fail-closed `llmtui mlx prune` (dry-run default, `--apply` opt-in, safely resolves Ollama `manifests-v2` relative blob symlinks while preserving manifest blobs and refusing any escaping/dangling/unexpected symlinks).

### Partially remediated / remaining blockers

- **F-02 (P1 — Build variants & macOS compatibility):** `build-mlx-libs.sh` and `build.sh` now support `MLX_BACKEND=auto|metal_v3|metal_v4` with numeric version checks and `vtool`-measured `effective_min_macos` in `RUNTIME_META.json`. End-to-end `build-mlx-libs.sh` compilation (~20 min) awaits owner approval; macOS 14–26.1 execution of `metal_v3` remains unverified without older macOS hardware.
- **F-01 (P1 — Licensing & NOTICE):** `build-mlx-libs.sh` and `build.sh` now stage and validate all 7 mandatory upstream license/NOTICE files (`OLLAMA_LICENSE`, `MLX_LICENSE`, `MLX_C_LICENSE`, `XGRAMMAR_LICENSE`, `XGRAMMAR_NOTICE`, `DLPACK_LICENSE`, `PICOJSON_LICENSE`) and track `licenses_complete` in `RUNTIME_META.json`. Running `build-mlx-libs.sh` and updating repository-level `THIRD_PARTY_NOTICES.md` / `licenses/` await owner approval.
- **F-05 (P1 distribution — Trust anchor):** Local runtime trust is now explicitly reported as `local user-built runtime (local checksums verified; publisher provenance not independently established)`, and future `pin_mlx.json` + `llmtui runtime install --engine mlx` + Developer ID signing/notarization are designed in [ADR 0020](decisions/0020-mlx-runtime-distribution.md). Prebuilt distribution remains open and approval-gated.
- **Root-module & production baseline invariants:** Root `go.mod`, `go.sum`, `internal/provider/embedded/llamart/`, `internal/runtime/`, `internal/provider/{openai,ollama,mock}/`, `internal/agent/`, `internal/agentverify/`, `internal/tools/`, `internal/mcp/`, `internal/isolation/`, `third_party/`, `Makefile`, and `.github/workflows/` remain completely unchanged relative to `0b94049`. All 47 root packages, CI `-race` subset, `golangci-lint`, `govulncheck`, 5 `CGO_ENABLED=0` cross-builds, worker `-race` tests, and 8/8 native Qwen3-4B integration subtests pass.
