# MLX runtime feasibility (Phase 0)

Status: **research complete, architecture proposed, nothing implemented.**
The decision record is [ADR 0019](decisions/0019-mlx-embedded-engine.md).
This document records the evidence behind it. No production code, configuration,
dependency, pin or CI lane has changed.

Date: 2026-12-15. Author environment: macOS 27.2.1, Apple M5, 32 GiB unified
memory, Go 1.27.5 darwin/arm64, Xcode with Metal toolchain, CMake (Homebrew).

## 1. Question

Can llmtui run MLX/SafeTensors checkpoints natively on Apple Silicon as an
additional, explicitly selected embedded engine, preferably by reusing Ollama's
MLX implementation, without changing anything for existing users?

Short answer: **yes, as an llmtui-managed worker process. In-process
integration is not acceptable.** Ollama's MLX code is the best available engine.
It is not a library, though. Using it needs a separate worker binary, a small
carried patch or exported shim, an explicit model import step, and a separately
pinned and verified native runtime. Native generation has **not** been run in
this phase. Everything about real inference below is static analysis until the
Phase 1 proof of concept runs.

## 2. Baseline (llmtui `0b9404933a720773b43e9c407cf020844e1037eb`)

Branch `feat/mlx-runtime-feasibility`, cut from a clean `master`.

| Gate | Result |
| --- | --- |
| `go build ./...` | pass |
| `go vet ./...` | pass |
| `gofmt -l .` | no output |
| `golangci-lint run ./...` | 0 issues (linter present at `/opt/homebrew/bin`, so it really ran) |
| `go test -count=1 ./...` | pass (44 packages with tests) |
| CI race subset (`agent agentverify mcp provider tools tui`) | pass |
| Cross-build `linux/amd64`, `windows/amd64`, `darwin/amd64` (`CGO_ENABLED=0`) | pass |
| `android/arm64` | **not run.** The Makefile builds Android with `CGO_ENABLED=1` and the NDK. A `CGO_ENABLED=0` attempt fails inside purego by design, so that is not a pre-existing defect. |

Not exercised, as before: llama.cpp native integration tests (need
`LLMTUI_TEST_GGUF`/`YZMA_LIB`), Linux isolation tests, Laya MLX tests, and
`make dist-archive`.

## 3. Upstream revisions inspected

| Project | Revision | `git describe` | License |
| --- | --- | --- | --- |
| ollama/ollama, **pin candidate** | `e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694` | `v0.40.22` (2026-12-10, latest stable) | MIT |
| ollama/ollama, main | `d39d880cf1b3223993fb83033cff4f31885e9bb9` | `v0.40.23-rc0`. The previously inspected revision is still HEAD. | MIT |
| ml-explore/mlx (Ollama v0.40.22 `MLX_VERSION`) | `14e9a565077f0bcff9537c942ad8e83914a33eb4` | `v0.32.5-87-g14e9a565`, an untagged main commit | MIT |
| ml-explore/mlx (main, Ollama HEAD) | `30cf178bb981dfe50d6a24ac9def412f16c1bce2` | `v0.32.5-108-g30cf178b` | MIT |
| ml-explore/mlx-c (`MLX_C_VERSION`, same at v0.40.22 and HEAD) | `3a6834635226a4c3d72135ade8a5cbc8fd2cfd76` | `v0.8.0-3-g3a68346`, an untagged main commit | MIT |
| ml-explore/mlx-lm | `c99e51b51c2914022b053df4c9dab71de7cfe123` | `v0.32.2` | MIT |
| ml-explore/mlx-swift-lm | `dd8fa1f7219a26a2e04d18ea543ef1313d0ac41f` | `3.33.0` | MIT |
| tamnd/gomlx | `2d0a510c2ba8d4866164177200bb46335a304898` | untagged (2026-06-04) | Apache-2.0 |

Between v0.40.22 and HEAD, `mlx/compat/`, `mlx/generated.h`,
`mlxrunner/server.go` and `mlxrunner/client.go` are unchanged. Ollama shipped 53
commits between v0.40.20 (2026-12-03) and v0.40.22 (2026-12-10). That pace
matters for maintenance cost (§8).

Ollama 0.40.22 is installed on the reference machine (Homebrew and
`Ollama.app`), with MLX runtimes under
`/opt/homebrew/Cellar/ollama/0.40.22/libexec/lib/ollama/mlx_metal_v4/`. It can
serve as the reference implementation (§20 of the brief) once the user allows
writes to `~/.ollama`.

## 4. Findings: the thirteen research questions

**Q1. Can Ollama's MLX packages be imported as Go dependencies?**
Technically, yes. A scratch module with `require github.com/ollama/ollama
v0.40.22` that imports `mlxrunner` and `mlxrunner/model` builds with
`CGO_ENABLED=1` on darwin/arm64. Ollama's `go.mod` has no `replace` directives.
Importing `mlxrunner` pulls in 61 Ollama packages, `ollama/internal/orderedmap`
among them. Go allows that transitively, because the importer of an internal
package is `mlxrunner` itself. The resulting binary links `libc++`, `Metal`,
`Foundation`, `Accelerate`, `CoreGraphics` and `Security`. The scratch
`go.sum` has 166 lines.

**Q2. Are the APIs stable and usable?**
No. They are internal application code with no compatibility promise.
`mlxrunner` exports `Execute(args)`, `Runner.Load(modelName)` and `Runner.Run`,
which serves HTTP. Its programmatic surface is unusable from outside the
package: `Runner.Requests` is `chan queuedRequest` and `Runner.Prepare` takes
`*request`, and both element types are unexported. The only way to generate
without changing Ollama is `Execute`. That starts an **unauthenticated HTTP
server on `127.0.0.1:<port>`** (`mlxrunner/server.go:292`). Ollama's own client
then talks to it (`mlxrunner/client.go:263,497`).

**Q3. Vendor, fork or depend?**
Neither a whole fork nor plain dependency works well. The smallest maintainable
option is to depend on the pinned module **inside a separate worker module**
and carry a small additive shim. That shim is one new file in package
`mlxrunner` that exports a stdio-friendly load/submit/cancel API around the
existing unexported types. It can be applied either as a patch or with
`go build -overlay`, which the Phase 1 PoC must verify. llmtui's main `go.mod`
does not change.

**Q4. Can the runner be an isolated, llmtui-managed worker?**
Yes. That is how Ollama itself runs it: a child process with `--parent-pipe`
for parent-death detection and a 5 s shutdown timeout (`runnerShutdownTimeout`).
llmtui already has the same lifecycle shape for Laya: `internal/decision/mlx.go`
runs JSON lines over stdin/stdout, scrubs the environment, keeps a bounded
stderr tail and uses `WaitDelay`. llmtui's worker would replace the HTTP server
with that stdio protocol.

**Q5. Can it load local Hugging Face MLX checkpoints directly?**
**No.** `model.Open(name)` resolves an Ollama model *name* through
`manifest.ParseNamedManifest` to blobs under `envconfig.Models()`
(`$OLLAMA_MODELS` or `~/.ollama/models`). `manifest.BlobsPath` also calls
`os.MkdirAll` as a side effect.

**Q6/Q7. Is a manifest or weight transformation required? Does import repack?**
**Yes to both.** Import goes through `create.Create(ctx, name, dir, opts,
BlobStore, ManifestWriter, progress)`, which is reusable with an injectable
store. For prequantized sources it fuses each weight with its `.scales` and
`.biases` companions into per-tensor blobs (`create/prequant.go`). Some
producers also get a header-only U8→U32 repack (`repackWeight`). At load time
the runner remaps `.bias` to `_qbias` (`mlxrunner/runner.go`,
`loadTensorsFromManifest`). Import therefore writes a transformed copy roughly
the size of the checkpoint (about 4.3 GB for the local Gemma 4 E2B). The
original files are only read.

**Q8. Do architectures and quantization match mlx-community checkpoints?**
Partly. That has to be checked per checkpoint. At v0.40.22 the runner
registers, among others, `Qwen3ForCausalLM`, `Qwen3_5MoeForCausalLM`/`…ForConditionalGeneration`,
`Qwen3NextMoe…`, `Gemma4ForCausalLM`/`Gemma4ForConditionalGeneration`,
`Glm4MoeLiteForCausalLM`, `NemotronHForCausalLM`, `Lfm3…`, `DeepseekV41…` and a
`llama` package. `mlxrunner.SupportsArchitecture("Gemma4ForConditionalGeneration")`
returned `true` in the scratch probe. The local checkpoint
`lmstudio-community/gemma-4-E2B-it-MLX-4bit` has `architectures:
[Gemma4ForConditionalGeneration]` and `__metadata__.format = mlx`. Its
quantization is MLX affine, 4-bit group 64, with per-layer 8-bit overrides on
every MLP projection. Tensors are 2331 BF16 and 320 U32 with `.scales`/`.biases`
in a single shard. Ollama's classifier sorts any source with `.scales` as
`SourcePrequantized`. Mixed per-layer bits yield no single manifest file type
(`detectPrequantizedQuantization` returns `""`). That is accepted, but **whether
the per-layer overrides run correctly is unverified** until the PoC.

**Q9. Can tool calling, reasoning, structured output, vision and KV cache be reused?**
- **Templates:** the runner takes a pre-rendered `Prompt`. Rendering and parsing
  are done by hand-written per-family Go code in `model/renderers` and
  `model/parsers` (for example `gemma4.go`, `qwen35.go`, `qwen3coder.go`,
  `glm47.go`). They do not execute the checkpoint's `chat_template.jinja`, so
  output can diverge from the Jinja template and must be compared in tests.
  Reuse is possible: the worker would own rendering and parsing and emit typed
  `text` / `reasoning` / `tool_call` events.
- **Structured output:** the runner uses xgrammar
  (`mlxrunner/xgrammar`, a dlopen'd C++ shim) with JSON-schema `Format`.
  llmtui's embedded contract carries **GBNF** grammars
  (`GenRequest.Grammar`), which the MLX path cannot honor. Structured output must
  be reported `unsupported` for MLX until a separate JSON-schema path is built
  and verified.
- **KV cache:** prefix cache, trie, checkpoints and hybrid/recurrent state
  (`mlxrunner/cache`, `prefix_cache.go`, `checkpoint.go`) exist and report
  `PromptEvalCachedCount *int`. That maps directly onto llmtui's
  `CachedPromptKnown`.
- **Vision, MTP and speculative decoding** exist upstream but are out of scope
  until verified.

**Q10. Are the required MLX-C symbols in official builds?**
**No.** Ollama applies `mlx/compat/mlx-c/0001-mlx-c-gated-delta-update-state-at.patch`
and `0002-mlx-c-quantized-matmul-global-scale.patch` (`cmake/local.cmake`). The
second patch **changes the C signature** of `mlx_quantized_matmul`: it adds
`global_scale`. Ollama's `generated.h` calls the patched signature. Calling an
official mlx-c v0.8.0 build through it would be ABI-mismatched undefined
behavior. The native runtime must be built from the exact pinned MLX and mlx-c
commits **with Ollama's patches**, and verified by digest.

**Q11. Does initialization add cgo or dynamic libraries to normal startup?**
**In-process: yes, unconditionally.** `package mlx` has a `func init()` that
searches for and `dlopen`s `libmlxc` at process start, whether or not MLX is
selected (`mlx/dynamic.go:305`). The search also includes **CWD-relative
development paths**: `./build/lib/ollama`, `build/*/lib/ollama`, and the
nearest `go.mod` root's `build/` and `dist/<platform>/lib/ollama`
(`repoBuildDirs`). That alone rules out linking it into the llmtui binary.
In a worker it is contained, but the worker must start with `cmd.Dir` set to its
verified runtime root, and the shim or patch should remove development roots.
**With a worker, the main binary's startup is unchanged.**

**Q12. Can native failures be isolated?**
Yes, with the worker: a Metal abort, OOM kill or panic ends the child, and the
parent reports it as an actionable error. In-process they would kill the TUI.

**Q13. Is future CUDA possible without a redesign?**
Ollama's `mlx` package already handles `mlx_cuda_v*` variants (`mlx/cuda.go`).
A worker boundary is engine- and accelerator-neutral, so CUDA would be a new
worker build and runtime archive, not an llmtui redesign. **Unverified.**

## 5. llmtui assumptions that restrict embedded inference to llama.cpp/GGUF

Each of these must be handled for `engine: mlx` and **left byte-for-byte
unchanged** for the default engine.

| Location | Assumption |
| --- | --- |
| `internal/app/factory.go:54` | `NewEmbeddedRuntime = func() embedded.Runtime { return llamart.New() }`, a single runtime factory |
| `internal/app/factory.go:133-330` | `buildEmbeddedOptions` validates llama.cpp-only fields: KV types, flash attention, rope/YaRN, `gpu_layers`, MoE cache, speculative |
| `internal/provider/embedded/embedded.go:116` | `HealthCheck` rejects directories ("a single .gguf model file is required") |
| `embedded.go:170` | `ListModels` enumerates sibling `*.gguf` files and filters `mmproj-*` |
| `embedded.go:562` | model switch requires a regular file ("not a .gguf model file") |
| `embedded.go:235`, `options.go` `ResolveToolFormat` | tool grammar detected from the **file path** via yzma `message.DetectFormatFromPath` |
| `embedded.go:252` | `StructuredOutput: Supported`, backed by GBNF grammars |
| `embedded.go:620+` `RuntimeFingerprint` | identity is path plus **file** size and mtime; a directory's mtime is not a weight identity |
| `embedded.go` `ProbeContextCapacity` | documented as the llama.cpp context |
| `runtime.go` `NativeDiagnostics` | `LlamaVersion`, ggml `BackendLoadErrors` |
| `internal/runtime/*` | resolver and installer pin llama.cpp archives only (`pin.json` is ask-first) |
| `internal/config/config.go:38-90` | `model_path` documented as `.gguf`; many llama.cpp-only fields |
| `internal/cli/root.go:57` | `--model` help: "a local .gguf file path for --provider embedded" |
| `internal/tui/pipeline.go:1791` | comment: the embedded provider renders the GGUF chat template |

`Runtime` and `GenRequest`/`GenResult` are otherwise engine-neutral. A second
`Runtime` implementation fits behind them without changes to the TUI, agent loop
or tools, as `embedded-local-inference.md` already says under "Future MLX
extension path".

## 6. Alternatives (ADR summary; full record in ADR 0019)

| Option | Verdict | Deciding evidence |
| --- | --- | --- |
| A. Import Ollama `mlx`/`mlxrunner` into the llmtui binary | **Rejected** | `init()` dlopens `libmlxc`, with a CWD-relative search, on every startup (Q11). Brings cgo, C++ and Metal frameworks into the main darwin binary. Pulls 61 packages of a second application into `go.mod`. A native crash kills the TUI. No usable exported API (Q2). |
| B. Selective vendoring or a full fork of `mlx` + `mlxrunner` | Rejected as primary | About 60 packages from a project shipping about 50 commits a week. llmtui would own the patched mlx-c ABI. Kept only in its smallest form: one carried additive file (option C). |
| **C. llmtui-managed worker built from pinned Ollama v0.40.22 plus a small carried shim** | **Proposed** | Reuses Ollama's architectures, quantization, tokenizer, renderers/parsers, sampler and cache. Isolates cgo and native crashes. Uses stdio pipes, not an open port. Main module and startup unchanged. |
| D. Direct MLX-C from llmtui | Rejected | MLX-C is tensor-level only: every architecture's forward pass, cache and sampler would have to be written, which is what Ollama's 30+ model packages are. gomlx shows the cost: its README says the cgo compute backend "lands after" the serving layer, and its last commit is from 2026-06-04. |
| E. Swift worker on mlx-swift-lm | **Runner-up / fallback** | Loads mlx-community directories directly with no import copy, has broad architecture coverage (Gemma 4, Qwen 3.5/MoE, GPT-OSS, GLM-4 MoE…) and reasoning protocols, MIT. Costs: an Xcode-built Swift executable plus metallib, a separately supplied tokenizer loader, a second inference language toolchain, and template fidelity not yet verified. Choose it if C's import copy or carried shim proves too costly in Phase 1. |
| F. Python mlx-lm | **Reference oracle only** | Mandatory Python contradicts the production requirements. Useful for output-parity tests, as the Laya precedent shows. `mlx-lm` is **not** installed in the existing laya venv (only `mlx` 0.32.2), so using it needs a user-approved install. |
| G. tamnd/gomlx | Rejected | Early development; compute backend not implemented. |

## 7. Proposed design (to be confirmed by the Phase 1 PoC)

```
llmtui (unchanged main module, no cgo added, no new go.mod requirement)
└── internal/provider/embedded           engine-neutral Provider (existing)
    ├── llamart                           llama.cpp runtime (existing, untouched)
    └── mlxrt                             NEW pure-Go Runtime: os/exec + JSON-lines client
          │  stdin/stdout pipes (no port), parent-pipe death detection
          ▼
llmtui-mlx-worker  (separate Go module, e.g. workers/mlx/, CGO_ENABLED=1, darwin/arm64 only)
    ├── github.com/ollama/ollama v0.40.22 (go.sum-verified)
    ├── carried shim: exported Load/Submit/Cancel over mlxrunner internals,
    │   no development library roots
    ├── Ollama renderers/parsers → typed text / reasoning / tool_call / usage events
    └── lib/: libmlx.dylib, libmlxc.dylib, mlx.metallib, built from pinned
        MLX 14e9a56 + mlx-c 3a68346 + Ollama compat patches, SHA-256 verified
```

- **Selection:** an `engine:` key on `type: embedded` providers. Omitted or
  `llama.cpp` means current behavior. `mlx` is explicit, and never inferred
  from file extension or directory contents. llama.cpp-only keys set together
  with `engine: mlx` produce an error naming each key. Asking for `mlx` on a
  platform other than darwin/arm64 is an error and never falls back to llama.cpp.
- **Models:** an explicit command (name to be decided, for example
  `llmtui mlx import <dir>`) runs `create.Create` in the worker against an
  **llmtui-private** `OLLAMA_MODELS` (`0o700`). That command is the documented
  multi-GB copy step. The source directory is read-only to it. `model_path`
  names the source directory. The provider maps it to the imported entry and
  refuses with an actionable error when the entry is missing or stale. There
  is no automatic import, conversion, download or `trust_remote_code`.
- **Identity and cache keys:** the import produces content digests for every
  blob, config and tokenizer, giving a real weight identity without rehashing
  at request time. The MLX fingerprint adds engine, worker version and pins,
  manifest digest and sampling. **A llama.cpp provider writes no new fields, so
  existing GGUF fingerprints stay byte-identical.**
- **Capabilities, reported truthfully:** streaming, token usage and system
  prompt are claimed only after the PoC verifies them. Native tools and
  reasoning are claimed per architecture only after the Phase 4 tests pass.
  `StructuredOutput` is `unsupported`, because GBNF is not portable (Q9).
  `CachedPromptKnown` comes from the runner's `*int`.
- **Tools:** the worker never executes anything. Parsed calls become
  `provider.ToolCall`. A recognizable but unparseable attempt becomes
  `MalformedToolCallError`, keeping the existing retry and fenced-fallback
  recovery. Approval, duplicate prevention and recovery stay in llmtui.
- **Runtime packaging:** a separate pin file and install directory next to,
  not inside, `internal/runtime/pin.json`. The worker and dylibs are installed
  only by an explicit command and verified by SHA-256 before every launch.
  Archive extraction reuses the existing traversal-safe installer. End users
  need no Xcode; the build machine does.

## 8. Risks and maintenance implications

- **Upstream churn:** Ollama moves fast, and none of the reused packages are
  public API. Each Ollama bump needs the shim re-applied, MLX and mlx-c
  rebuilt with its patches, and the opt-in native suite re-run. Budget for it
  like a llama.cpp pin bump, but more often.
- **Disk:** the import duplicates weights (about 1× checkpoint size).
- **Template fidelity:** Ollama's Go renderers are not the checkpoint's Jinja
  template. Golden tests must compare the two per supported family.
- **Library search:** the upstream loader searches CWD-relative development
  paths. It needs a patch, or at least a trusted `cmd.Dir`, plus pre-launch
  digest verification.
- **Wired memory:** the runner calls `configureWiredMemory()` after load.
  Check the global effect before shipping, per brief §14.
- **License:** every component is MIT, Apache-2.0 for gomlx. xgrammar's license and provenance inside Ollama's build were not checked in this phase.
  `THIRD_PARTY_NOTICES.md` and `licenses/` would need entries for Ollama, MLX,
  mlx-c and xgrammar; those files are ask-first.

## 9. What is verified, and what is not

| Claim | Status |
| --- | --- |
| Baseline gates (§2) | **verified** on this machine |
| Ollama v0.40.22 `mlxrunner` builds as a dependency of an external module | **verified** (scratch build) |
| `SupportsArchitecture("Gemma4ForConditionalGeneration") == true` | **verified** (scratch run) |
| Library search order, including CWD-relative roots | **verified** from source and the scratch run's error output |
| mlx-c ABI patch, manifest-only loading, import repacking | verified **from source only** |
| Gemma 4 E2B MLX checkpoint layout and quantization | **verified** (config and safetensors header only, no weights loaded) |
| Native MLX generation from llmtui or any worker | **not run** |
| Correctness of mixed 4/8-bit layers, tool and reasoning parsing, cancellation, memory | **not run** |
| `go build -overlay` as the carried-shim mechanism | **not tried** |
| Performance comparisons | **none**; MLX makes no speed claims |

## 10. Phase gates and what needs the user's approval

Phase 1 (native PoC) is **blocked on explicit approval** of:

1. This architecture (option C, with E as fallback).
2. Running a real model locally. Stage A would be the already-present
   `gemma-4-E2B-it-MLX-4bit` (4.3 GB) at a small context. This is a heavy
   local run: a previous heavy run froze the machine.
3. Writing an imported copy of about 4.3 GB to an llmtui-private store, and, for
   the reference run, whether `~/.ollama` may be touched at all.
4. For the PoC only: reusing the Homebrew Ollama 0.40.22 MLX dylibs instead
   of building MLX from source. The provenance match is assumed, not verified.
5. Adding a worker module and an Ollama requirement anywhere in the repo, which
   CLAUDE.md lists as ask-first.

Later phases need their own approvals: new runtime pins and installer surface,
`THIRD_PARTY_NOTICES.md`/`licenses/`, `.github/workflows/` lanes, and any
release packaging.

## 11. Phase 1 proof of concept: results (2026-12-15)

The user approved this phase. The code lives in a separate Go module,
`workers/mlx/`, with its own `go.mod`. The root module's `go build ./...`,
`go vet ./...` and `golangci-lint run ./...` do not see it, and llmtui's own
`go.mod` is unchanged.

| Piece | What it is |
| --- | --- |
| `workers/mlx/cmd/llmtui-mlx-worker` | Worker with `probe`, `import` and `serve` subcommands. `serve` speaks protocol v1 as JSON lines over stdin/stdout. At startup fd 1 is redirected to stderr, so only protocol messages reach the private stdout copy. The worker exits when stdin closes. It renders prompts with Ollama's `RenderWithRenderer` and parses output with `ParserForName`, the same order Ollama's chat handler uses (`parser.Init`, then render, then completion, then `parser.Add`). It never executes tools. |
| `workers/mlx/shim/mlxrunner_llmtui.go` | The one added file: `LLMTUIOpen`, `Complete`, `Memory` and `Close` around `mlxrunner`'s unexported request types, mirroring `Execute` without its HTTP server. |
| `workers/mlx/build.sh` | Vendors the go.sum-verified Ollama module into a throwaway copy, adds the shim and builds. `go build -overlay` cannot replace files under GOMODCACHE, so it was dropped. The script copies the native payload next to the worker and writes `SHA256SUMS`. |
| `workers/mlx/internal/{checkpoint,stopscan}` | Pure-Go helpers covered by plain `go test`: mixed-precision refusal, affine-mode normalization, stop-string scanning. |
| `workers/mlx/cmd/mlx-poc` | Pure-Go driver. It runs the worker exactly as llmtui would: scrubbed environment, `cmd.Dir` set to the runtime root, stdio only. |

### Native runtime provenance (corrects §3 and §10 item 4)

- **The Homebrew libraries must not be used.** Homebrew's `ollama 0.40.22`
  links Homebrew's `mlx-c 0.8.0_2`. That is the official v0.8.0 tarball plus
  upstream commit `c7fb744`, *without* Ollama's
  `0002-mlx-c-quantized-matmul-global-scale.patch`, which changes the C
  signature. The Go side calls the patched signature, so the Homebrew pairing
  is an ABI mismatch.
- **The PoC uses the libraries signed into `Ollama.app` 0.40.19** (Team ID
  `3MU9H2V9Y9`), with the worker pinned to **ollama v0.40.19**
  (`8ae8acb81afba9c3c67adf08190964eb7d1207ef`; MLX `fc344c9`, mlx-c
  `a26f2d5`). `probe` reported `mlx_version 0.32.4-82-gfc344c9`, which matches
  that tag's `MLX_VERSION`. Between v0.40.19 and v0.40.22, `mlx/generated.h`
  and the mlx-c patch set change, so those libraries are ABI-correct only for
  v0.40.19. The production pin remains v0.40.22, with libraries built from
  source (Phase 5).

### Native results

Hardware: Mac17,3 (Apple M5, 10-core GPU, 32 GiB), macOS 27.2.1. The runtime
was Ollama v0.40.19's mlxrunner with the Ollama.app 0.40.19 MLX libraries.
Model: `mlx-community/Qwen3-4B-Instruct-2507-4bit`, snapshot
`50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b`. Its quantization is affine 4-bit
with group 64 and no `mode` key. Import used `--renderer qwen3-vl-instruct`
(see the upstream defects below). Every row comes from `mlx-poc` driving the
worker over stdio. Temperature was 0 unless noted.

| Scenario | Result |
| --- | --- |
| Native load on Metal | **verified**. Cold load 2.37 s; warm (file cache hot) 0.32 s; context reported 262144 |
| Streaming text, UTF-8 (Czech and an emoji, split across pieces) | **verified** |
| Real token accounting | **verified**. For example, a basic haiku: 16 prompt and 23 completion tokens, from the runner's own counts |
| Prefix-cache reuse reported | **verified**. The tool follow-up reused 188 of 216 prompt tokens; reported as `cached_prompt_tokens` |
| Cancellation mid-stream | **verified**. 35 ms from the cancel message to the terminal `done(cancelled)` |
| Second generation after cancel | **verified**. Correct output, so the engine stays reusable |
| Determinism | the repeat of the basic prompt was byte-identical |
| Multi-turn with a system prompt | **verified** |
| `num_predict` limit, reported as `length` | **verified** |
| Stop strings | **verified after a worker fix.** The pinned runner applies no stops, so the worker scans raw text first, the way llamart does, and stops generating. When stopped early, completion tokens are reported as unknown (`usage_known: false`) and the prompt count comes from the tokenizer. |
| Native tool call, mapped to name plus JSON arguments | **verified**: `get_weather({"city":"Prague"})` |
| Tool result, then the final assistant answer | **verified** |
| Tools offered but not needed: plain answer, no false tool call | **verified** |
| Malformed tool call becomes a terminal `malformed_tool_call` | **verified, with the mismatched renderer.** The worker now stops generating and sends the terminal event only after the slot is free (an earlier build kept generating and then answered "busy"). |
| Reasoning separation | **not verified.** Qwen3-Instruct-2507 is a non-thinking model and correctly produced no reasoning stream. A thinking-capable, uniformly quantized checkpoint is still needed. |
| Clean shutdown (stdin closed) | **verified**. 65 ms, exit 0 |
| Worker killed mid-generation | **verified**. Detected 13 ms after SIGKILL. No orphaned worker processes in any run |
| MLX memory | active about 2.30 GB, peak 2.68 GB (167-token tool prompt), cache 0-0.3 MB. The whole PoC run's maximum RSS was 2.4 GB |
| Gemma 4 E2B MLX 4-bit (mixed 4/8-bit) | **unsupported**: refused at import (upstream defect 1) |

These figures are sanity numbers, not a benchmark. Decode ran at about
48-50 tokens/s and prefill at about 1.4k tokens/s on short prompts. No
GGUF comparison has been made.

### Upstream defects found (present in v0.40.19, v0.40.22 and main `d39d880`)

1. **Per-module quantization overrides are ignored.** mlx-lm mixed precision,
   such as 8-bit MLPs in a 4-bit model, imports cleanly and then fails inside
   MLX at load. llmtui refuses these checkpoints at import
   (`checkpoint.CheckUniformQuantization`).
2. **A missing `quantization.mode` is treated as unquantized.** mlx-lm's
   default is affine, and older mlx-community checkpoints omit the key.
   MLX then fails with "Invalid quantization mode ''". llmtui normalizes this
   only when the headers prove the affine layout: every `.scales` has a
   `.biases`. It uses a staging directory of symlinks plus a corrected
   `config.json`. The source is never written, and staging is removed after
   import (`checkpoint.NormalizeAffineMode`).
3. **`Qwen3ForCausalLM` gets an inconsistent renderer/parser pair.** Import
   chooses renderer `qwen3-coder` (XML `<function=…>` calls) but parser
   `qwen3` (Hermes JSON). The model follows the XML prompt and every tool call
   is rejected as malformed. With `--renderer qwen3-vl-instruct`, the rendered
   tool conversation matches the checkpoint's own `chat_template.jinja`
   (rendered in a sandboxed Jinja environment) byte for byte. The only
   difference is the key order inside the tool `parameters` schema, which is
   semantically identical. Production must select renderers from a verified
   per-family table, not from the upstream guess.

Also: **Homebrew's `mlx-c` lacks Ollama's ABI patch** (see above), so the
Homebrew Ollama 0.40.22 pairing deserves an upstream report.

### Phase 1 conclusion

The managed-worker architecture works natively: a small model loads and
generates text and tool calls through llmtui-style stdio. Cancellation,
cleanup and crash detection all behave correctly, and the main llmtui module
is untouched. Before Phase 2, these are open:

- reasoning verification on a thinking model;
- building MLX and mlx-c from pinned sources for the production pin v0.40.22,
  instead of borrowing Ollama.app's libraries;
- a verified renderer table per supported family;
- a decision on where the import command and store live in llmtui.

## 12. Phase 2: engine selection and runtime integration (2026-12-15)

Phase 2 connects the worker to llmtui. llama.cpp stays the default and is
unchanged.

### What was added

- **Config:** `providers.<name>.engine` (`llama.cpp` default, or `mlx`) and an
  optional `mlx:` block (`runtime_dir`, `store_dir`).
  - `llmtui config check` validates `engine` as an enum.
  - An `mlx:` block without `engine: mlx` is refused.
  - For `engine: mlx`, llama.cpp-only settings are refused by name. They are
    not translated (`internal/app/factory_mlx.go`).
- **`internal/provider/embedded/mlxrt`:** pure Go with no cgo, building on
  every platform. It implements `embedded.Runtime` by driving
  `llmtui-mlx-worker` over stdio. Its main guarantees:
  - It checks the runtime folder against `SHA256SUMS` before each launch.
  - It gives the worker a scrubbed environment.
  - It waits for "ready", for a cancel and for shutdown only for a bounded
    time.
  - It kills a worker that ignores a cancel.
  - It restarts the worker on the next request after a crash.
  - It refuses an import that is stale or came from a different worker build.
- **Optional engine interfaces in `internal/provider/embedded`:**
  - Health checks accept a directory only for MLX.
  - MLX reports its own capabilities: native tools only for a verified
    renderer/parser pair, reasoning events unknown, structured output and
    images unsupported.
  - MLX adds its own response-cache identity.
  - The llama.cpp fingerprint is byte-identical to `0b94049`, which a golden
    test proves.
- **`llmtui mlx import` and `llmtui mlx status`.** The import writes a
  private record (`<store>/llmtui-imports/*.json`, 0600) holding the source
  file list with sizes and mtimes, the content-addressed manifest digest, the
  renderer and parser, and the worker build's `SHA256SUMS` digest. Staleness
  checks use stat calls only, so weights are never rehashed per request.
- **Worker protocol v2:**
  - `options.context_limit`: the runner treats its context size only as a
    sizing hint, so the worker enforces the limit. It refuses an oversized
    prompt and caps generation to the room left.
  - `completion_estimated` after a stop string.
  - Capability fields on the import event.

### Native results through llmtui

`TestEmbeddedMLXProviderIntegration` drives the real factory, provider and
worker. Same hardware, model and revision as §11, with the worker built
against v0.40.19 and the Ollama.app libraries. All subtests passed, and no
worker processes were left afterwards.

| Subtest | Result |
| --- | --- |
| Stream with real usage | "Prague", 19 prompt and 2 completion tokens, cache count known |
| Cancel, then generate again | Cancelled after 5 deltas (163 ms); next generation OK |
| Native tool round trip | `get_weather({"city":"Prague"})`, then "The weather in Prague is currently 3°C with overcast skies."; 179 of 205 prompt tokens reused |
| Plain answer with tools offered | "4", no tool call |
| `max_tokens` 10 | Truncated, exactly 10 completion tokens |
| Stop string "5" | Stopped before "5", usage marked estimated |
| Context 64, 200-word prompt | Refused with a context error |

`llmtui mlx import` produced manifest digest
`c91c1a4c7079ba23a4a0521da1bf85c2930dafbb6c9c26f5497181844541e1df`, the same
as the PoC import. Imports are reproducible.

### Review fixes after the first Phase 2 commit

- **Tool-call IDs.** The native run showed that Ollama's `qwen3` parser sends
  no call ID. `mlxrt` used to invent `mlx_call_<n>_<i>`, which restarts after
  a model switch. It now passes through only a worker-supplied ID and leaves
  the rest empty, so the TUI assigns session-unique IDs
  (`tools.EnsureToolCallIDs`) exactly as it does for Ollama.
- **Unreadable tool calls.** A worker tool call that llmtui cannot read now
  sends a cancel and waits, for a bounded time, for the terminal event before
  it reports `MalformedToolCallError`. Before, the worker kept generating and
  the next request found it busy.
- **Import-record caching.** The TUI computes the context window while
  rendering. MLX capability and fingerprint lookups now reuse the import
  record for up to 2 s under a mutex instead of reading the store on every
  frame.
- **Platform scope of the tests.** The `mlxrt` fake-worker tests build only on
  non-Windows platforms (`runtime_unix_test.go`), because they assume Unix
  paths, modes and symlinks. CI runs the full suite on Ubuntu.
- **PoC suite.** The 12-scenario PoC suite passes 12 of 12 against the
  protocol v2 worker.

### Not done in Phase 2

- **MLX built from pinned sources for v0.40.22.** Blocked: the build needs
  Xcode's Metal Toolchain component, which is not installed on the test
  machine (`xcodebuild -downloadComponent MetalToolchain`, a download from
  Apple). The worker still uses v0.40.19 with Ollama.app's libraries.
- **The interactive TUI:** first hand check passed on 2026-12-15 (see §13).
- **Reasoning** on a thinking model is still unverified.
- **Model switching** works only between imported directories given as
  paths. There is no sibling discovery.
- **`llmtui doctor`** does not report MLX yet.
- **Release packaging:** none. The worker is built by the user and is not
  part of any release archive.

## 13. Phase 5 (part): MLX built from pinned sources (2026-12-15)

The worker now targets the production pin, **ollama v0.40.22**
(`e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694`; tag checked with
`git ls-remote`). Its MLX libraries are compiled from source and no longer
borrowed from Ollama.app.

- **Sources:**
  - MLX from `github.com/ml-explore/mlx` at `14e9a565077f0bcff9537c942ad8e83914a33eb4`, unpatched.
  - mlx-c from `github.com/ml-explore/mlx-c` at `3a6834635226a4c3d72135ade8a5cbc8fd2cfd76`, plus Ollama's
    `0001-mlx-c-gated-delta-update-state-at.patch` and
    `0002-mlx-c-quantized-matmul-global-scale.patch`.
  - Both are fetched by Ollama's own CMake (`cmake/local.cmake`).
- **Build:**
  - `cmake -DCMAKE_BUILD_TYPE=Release -DOLLAMA_MLX_BACKENDS=metal_v4 -DOLLAMA_LLAMA_BACKENDS=`, then the target
    `ollama-mlx-backends` at `-j4`, niced.
  - Toolchain: Xcode 27.3 Build version 27C47, Metal Toolchain component, cmake version 4.5.1.
  - `workers/mlx/build-mlx-libs.sh` scripts these steps and refuses a tag that does not resolve to the pinned commit.
  - The libraries in this record were built with the same commands run by hand. The script's own end-to-end
    run is not yet verified.
- **Result:** `libmlx` reports `0.32.5-87-g14e9a56`. SHA-256 of the build on the test machine:

    24f34a35c0c998a8c9acb92f5d3148ffad9ae0a539f9b98e628695871c27e808  libmlx.dylib
    39c8583b9840b32c40ec0635d2351c9ac540a81eb85ce11e9ea74c8b459dc089  libmlxc.dylib
    83454b271ae78cc54ee7007ee20245b80aae01f3736e6f2da2cf22d3e917397c  libollama_xgrammar.dylib
    803714746e96d88cc504623da3756c27374de2be11a8a462980e24c7f7eb920d  libjaccl.dylib
    f5521d9dd6e22c246479f0051773a3680da0e73cf00927e611d653bed2e8bed4  mlx.metallib

  These builds are not byte-reproducible across machines. `SHA256SUMS`, written by `build.sh`, pins what each
  runtime loads.
- **Worker changes for v0.40.22:**
  - Teardown: the scheduler now stops at a round boundary through a stop channel, the model is released on the
    MLX thread, and streams are cleared before that thread exits.
  - **The new persistent KV disk cache is forced off** (`OLLAMA_KV_CACHE_DISK_SIZE=0`). By default it writes
    prompt-derived KV state to `~/Library/Caches/ollama/kv-v1`, up to 10% of the disk with a 24 h TTL. llmtui
    keeps no hidden conversation state on disk. After the native runs, that folder was confirmed absent.
- **Native verification (same model and hardware as §11–12):**
  - `TestEmbeddedMLXProviderIntegration`: all 7 subtests passed.
  - `mlx-poc` suite: 12 of 12 scenarios passed.
  - No orphaned worker processes afterwards.
- **Still open in Phase 5:**
  - Codesigning and notarization of the self-built libraries: `codesign -dv` confirms all self-built binaries are ad-hoc linker-signed (`TeamIdentifier=not set`, not notarized); they load locally, while redistribution to other Macs would require Developer ID signing and notarization.
  - Minimum macOS version (`vtool -show-build`): `llmtui-mlx-worker` targets `minos 14.0`, while Ollama's `metal_v4` libraries (`libmlx.dylib`, `libmlxc.dylib`, `libollama_xgrammar.dylib`, `libjaccl.dylib`) target `minos 26.2` (`sdk 27.2`).
  - Running `workers/mlx/build-mlx-libs.sh` end to end once (libraries were built with the same commands by hand).
  - Distributing a prebuilt, verified worker (`llmtui runtime --engine mlx`?) is undecided, and the release
    surface is ask-first.

### Interactive TUI check (2026-12-15)

The user ran `llmtui chat --provider local-mlx 'Name three Czech castles.'`
on the source-built v0.40.22 worker, with workspace tools on. The answer
streamed into the TUI correctly (Prague, Český Krumlov, Karlštejn), with real
usage: 6662 prompt and 23 reply tokens. The large prompt is llmtui's system
prompt plus native tool schemas.

## 14. Phase 3 progress: memory pressure, doctor reporting, and `/agent` tests (2026-12-15)

- **Memory pressure handling (`internal/provider/embedded/mlxrt`):**
  - Parses the worker's per-turn `memory` counters (`active`, `peak`, `cache`)
    from `done` events and evaluates them against host RAM (`hw.memsize`) and
    macOS VM pressure (`kern.memorystatus_vm_pressure_level` via
    `golang.org/x/sys/unix` on darwin; no-op on other platforms).
  - Surfaces warnings via `EventProgress` when MLX holds a large share of RAM,
    and immediately stops the worker after the turn under critical MLX or
    system VM pressure so wired Metal memory is released while idle. The next
    `Generate` transparently restarts the worker.
  - Worker exits or errors indicating OOM / `SIGKILL` / Metal allocation
    failure include an actionable hint to lower `context_size` or use a
    smaller quantization.
- **Diagnostics and `doctor`:**
  - `llmtui doctor` now branches on `embedded.ParseEngine`: for `engine: mlx`
    it reports platform/engine, `SHA256SUMS` worker verification, and import
    freshness/tool-pair status without starting the worker or running the
    llama.cpp runtime resolver.
  - `mlxrt.Runtime.NativeDiagnostics()` populates `embedded.NativeDiagnostics`
    with MLX/Ollama versions, latest allocator counters and any active
    memory-pressure note, rendered and sanitized in TUI `/doctor`.
- **`/agent` loop tests (`internal/tui/mlx_agent_test.go`):**
  - Verified `/agent` over a real `embedded.Provider` (`engine: mlx`) for
    explicit tool approval (including empty worker-supplied tool-call IDs),
    malformed-tool-call recovery, duplicate-call blocking (`no_progress`), and
    automatic fenced-protocol fallback for unverified renderer/parser pairs.
- **Native verification (Qwen3-4B-Instruct-2507-4bit, v0.40.22 source build):**
  - `llmtui doctor` verified `local-mlx` end to end without launching a worker.
  - `TestEmbeddedMLXProviderIntegration`: 8 of 8 subtests passed (added
    multi-turn cached-prefix reuse — 34 of 54 prompt tokens reused — plus live
    `NativeDiagnostics` verification: 2.1 GiB active, 2.2 GiB peak, 0 B cache),
    with zero leftover worker processes afterward.

## 15. Audit remediation and runtime hardening (2026-12-15)

Following the independent architecture audit
([mlx-native-implementation-audit.md](mlx-native-implementation-audit.md),
Recommendation B — retain architecture with targeted improvements), findings
`F-01` through `F-10` were addressed (full closure tracker in
[mlx-audit-remediation.md](mlx-audit-remediation.md)):

- **Protocol concurrency (F-04):** Added `workers/mlx/internal/proto/writer.go`
  (`sync.Mutex` + short-write loop) for atomic JSON-lines output; race-tested.
- **Pre-`dlopen` library boundary (F-03):** Added
  `workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch` restricting
  Ollama's `mlx/dynamic.go` search roots strictly to `<exe_dir>/lib/ollama`
  (applied with `patch -p1 --fuzz=0` in `build.sh`), plus post-`dlopen`
  defense-in-depth checks in `workers/mlx/internal/libguard/`. Verified by
  hardware negative test (parent-directory fallback refused before `dlopen`).
- **Build variants, effective min macOS, and license staging (F-02, F-01):**
  `build-mlx-libs.sh` and `build.sh` now support `MLX_BACKEND=auto|metal_v3|metal_v4`
  with numeric OS version comparison, stage all 7 required upstream license and
  Apache-2.0 NOTICE files, measure `effective_min_macos` across worker + all
  dylibs via `vtool -show-build`, and emit `RUNTIME_META.json`. Full native
  `build-mlx-libs.sh` execution and repo-level `THIRD_PARTY_NOTICES.md` updates
  remain approval-gated.
- **Worker protocol v3, explicit Metal confirmation, and request isolation (F-07, F-09):**
  - `LLMTUIOpen` asserts `mlx.MetalIsAvailable()` and refuses silent CPU
    fallback; `ready` now carries `gpu`, `metal`, `device`, `variant`, and
    `patch_sha256`.
  - `GenRequest.Isolated` is forwarded over protocol v3 to `CompleteIsolated`
    (ephemeral `Runner` sharing read-only model/tokenizer/MLX thread with a
    fresh slot KV cache; protocol v2 loudly refuses `Isolated: true`).
  - Renamed `"cache"` diagnostics to `"allocator cache"` across CLI/TUI to
    distinguish MLX's free-list buffer cache from transformer KV cache.
- **Memory-pressure hysteresis and `SIGKILL` qualification (F-06):** Added
  `clear_cache` op (reclaims allocator buffers before recycling when cache ≥
  64 MiB), 60 s cooldown against sustained OS-pressure recycle loops (never
  suppressing self-critical ≥ 80% host RAM recycles), and separated explicit
  OOM diagnostics from qualified `SIGKILL` termination errors.
- **Model-specific native tool verification (F-08):** Replaced
  `verifiedToolPairs` with `verifiedToolProfiles` keyed on
  `{Architecture, Renderer, Parser, Thinking, OllamaVersion}` so thinking
  models or unrelated architectures cannot inherit native tool capability.
- **Trust classification & distribution ADR (F-05):** `VerifyRuntimeDetail`
  explicitly labels local builds as `local user-built runtime (local checksums
  verified; publisher provenance not independently established)`. Long-term
  `pin_mlx.json`, `llmtui runtime install --engine mlx`, and macOS Developer ID
  signing/notarization are documented in
  [ADR 0020](decisions/0020-mlx-runtime-distribution.md).
- **Quantization normalization & safe store maintenance (F-10):** Aligned
  `NormalizeAffineMode` across `quantization`, `quantization_config`, and
  `text_config.quantization` (refusing conflicting blocks), and added
  `flock`-locked fail-closed `llmtui mlx prune` (dry-run default, `--apply`
  opt-in, safe handling of Ollama `manifests-v2` relative blob symlinks).
- **Native verification (isolated `/tmp` runtime & store, Qwen3-4B-Instruct-2507-4bit, protocol v3):**
  - Isolated `probe` (`env -i HOME=<tmp> PATH=/usr/bin:/bin`): `metal: true`,
    `gpu: true`, `protocol: 3`, 0 files written to `HOME`.
  - Direct `serve`: `lsof -a -i` = 0 sockets, `clear_cache` returns
    `cache_cleared`, 0 files written to `HOME`, exit 0.
  - `llmtui mlx import`, `mlx status`, `mlx prune` (`407` referenced blobs, `0`
    unreferenced), and `llmtui doctor` (no worker launched) all passed.
  - `TestEmbeddedMLXProviderIntegration`: 8/8 subtests passed (4.63 s),
    including 4-step F-07 isolation (`isolated "{\"ok\":true}" (cached=0)`
    followed by Conversation A reusing `58/74` prompt tokens) and
    `NO_WORKERS_LEFT`.
