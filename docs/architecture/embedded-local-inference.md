# ADR: Embedded Local-Model Inference

Status: **Accepted** (2026-07-18)

## 2026-12-16 addendum: runtime pin → llama.cpp v1.2.0 / yzma v1.36.0 (Qwen4)

Status: **Accepted and implemented**. This supersedes the earlier pin values
below. Motivation: Qwen4 GGUFs fail on `b12774` with `error loading model
vocabulary: unknown pre-tokenizer type: 'qwen4'`. Upstream added Qwen4 in
`74e7f44` ("model: qwen4", 2026-12-03). That commit adds the `qwen4`
pre-tokenizer (QWEN35 regex with `ignore_merges`), the 40-layer `35B_A3B`
type and the dense-FFN path of `qwen4exp`, and Qwen4's compact
`<think></think>` handling in `common/`, which llmtui does not ship.

- **Pair.** The upstream compatibility table pairs yzma `v1.36.0` with
  llama.cpp `v1.2.0`. Its binary build is `b13368` at commit
  `7b923e60af99239b876f33c192b736623ab573cf` (the tags `b13368` and `v1.2.0`
  both resolve to it). yzma's default pins the `v1.2.0` builder manifest at
  `sha256:68f0e69f78ec324fd8a16c42a758ccc72bdf122eb5c7a1e78b62d9e8963cb581`;
  the downloaded manifest has that digest and names upstream build `b13368`.
  `v1.1.1` (`b12977`, yzma `v1.35.0`) also contains `74e7f44`. It was
  rejected: it is below `b13026`, and it lacks the later `qwen4exp` fixes
  (fused QKV, QSA K/V row lists, PLE conv, hyper-connection norm placement,
  the `ple_n_heads` sanity check). These were the only tagged pairs at or
  after Qwen4.
- **Archives.** All seven official archive SHA-256s match both GitHub's
  published asset digests and the authenticated builder manifest. Sizes and
  every allowlisted per-file hash were computed from the downloads, and the
  macOS per-file hashes also match the manifest's own file list. The
  allowlisted file set is unchanged on every platform. Library versions move
  to llama/mtmd `.1.2.0` and ggml `.1.3.0`, and the `.1` aliases stay. Each
  Vulkan pack's shared files and aliases match its CPU archive byte for
  byte. The upstream `LICENSE` is unchanged. The macOS `libllama` and
  `libmtmd` load commands reference only allowlisted `@rpath` libraries
  plus a weak `/usr/lib/librdma.dylib` system dependency.
- **ABI.** `include/llama.h` has no struct changes between `b12774` and
  `b13368`. The only additions are `llama_model_n_layer_swa` (yzma binds it
  as optional) and the `PTQ1_0` ftype. `mtmd-helper.h` grows
  `mtmd_helper_video_init_params` (`no_pixel_aspect`) and
  `mtmd_helper_init_opt` (`audio_resample_sinc`), and yzma `v1.36.0` mirrors
  both. llmtui passes `mtmd.InitOpt` by value for vision. All 361
  `llama_*`/`mtmd_*`/`ggml_*` symbols that yzma `v1.36.0` prepares through
  `pkg/llama`, `pkg/mtmd`, `pkg/loader` and `exp/speculative` are exported
  in the macOS arm64, Linux arm64, Linux x64 and Windows x64 archives. Against
  `b12774` only the optional `llama_model_n_layer_swa` is missing. The grown
  by-value `mtmd_helper_init_opt` still makes a v1.36 binding unsafe against
  older libraries, so yzma, `go.mod` and `pin.json` move together.
- **darwin-amd64 is no longer pinned.** llama.cpp publishes no macOS x86_64
  archive after `b13171` (builds `b13172`–`b13262` were never released, and
  `b13263` onward have none). `pin.json` drops the platform rather than keep
  an older build that the new binding cannot safely load. Consequences:
  - `PlatformPin` returns `ErrPlatformNotPinned` with the reason and the
    remedy.
  - The managed tiers (bundled, user, legacy) refuse to resolve there. A
    stale runtime from an older pin is never accepted.
  - The person's own `library_path`/`YZMA_LIB` (tiers 1–2, never
    hash-verified) now resolve even on an unpinned platform. That keeps a
    self-built llama.cpp `b13368` usable on Intel Macs; their trust model is
    unchanged.
  - darwin-amd64 is no longer built, tested or released: its runners are
    removed from `ci.yml` and `release.yml`, the release asset contract no
    longer lists it, and `selfupdate` no longer treats it as a supported
    platform ("build from source"). Intel installs keep their current
    release; older binaries' `self update` finds no darwin-amd64 asset in
    new releases and stops there.
- **Qwen4 in llmtui.**
  - A new `ModelFamilyQwen4`, detected from `tokenizer.ggml.pre == "qwen4"`
    or a `qwen4` model ID. The `qwen4exp` architecture is shared with Qwen
    3.8-Flash-Next, so it is not used.
  - The family sets `JinjaTemplateRequired`. llama.cpp's restricted
    renderer would see only `<|im_start|>` and render ChatML, dropping the
    template's system effort turn and its `<think>` opener.
  - Efforts map low/medium/high to the template's `low`/`high`/`xhigh`.
  - A configured effort is not sent with `/think off`, which the template
    rejects as conflicting.
  - `ardanlabs/jinja` moves `v1.1.0` → `v1.14.0`. v1.1.0 cannot scan the
    stock Qwen4 template ("unclosed comment tag", an apostrophe inside a
    `{#- … -#}` comment), so every Qwen4 tool request failed. The upgrade
    changes every Jinja-rendered prompt, so both versions rendered the same
    llmtui-shaped data (plain, multi-turn, thinking on/off, tools, a
    tool-call plus tool-result turn) through all 86 templates in llama.cpp's
    `models/templates` at `b13368`, plus the Gemma 4 26B and Qwen4 GGUFs'
    embedded templates.
    - Eleven templates v1.1.0 could not compile now compile, among them
      Qwen4, Llama 3.1 and 3.3, MiniMax-M2 and Nemotron-3-Nano. None
      regressed.
    - 237 renders are byte-identical, including Gemma 4's plain-chat
      prompts.
    - 172 differ only in whitespace: v1.14.0 trims `{%- -%}` blocks as
      jinja2 does instead of leaving blank lines.
    - The other 130 are all tool-history turns. v1.1.0 rendered numeric
      tool-call arguments (Go `json.Number`) as `null` or as nothing
      (`"days":null`, Gemma 4 `days:`), and `tojson` now uses Python's
      `", "`/`": "` separators. The first was a pre-existing bug: earlier
      numeric tool arguments were blanked out of every embedded model's
      history.
    - The license (Apache-2.0) is unchanged.
  - Qwen4's vocabulary marks `<think>`, `</think>`, `<tool_call>` and
    `</tool_call>` as control tokens; Qwen3's are user-defined. With
    `special=false` detokenization, `</think>` became empty text, and
    answers and tool calls stayed in the reasoning stream.
    `visibleControlTokens` renders exactly those four delimiters when a
    vocabulary marks them control, and no other control token.
- **Diagnostics.** `unknown pre-tokenizer type` and `unknown model
  architecture` in the native load log now add a sentence naming the GGUF's
  value, the loaded and pinned llama.cpp, and whether to update llmtui or fix
  a `library_path`/`YZMA_LIB` override. The GGUF-supplied name is made
  printable before it reaches the terminal.
- **PLE.** `qwen4exp` marks its per-layer n-gram embedding table
  (`per_layer_token_embd.weight`) `TENSOR_READ_LAZY`. llama.cpp's default
  `lazy_mode` is `AUTO`: tensors marked lazy and larger than 4 GiB are read
  on demand when mmap is in use, and AUTO falls back to OFF on devices
  without mmap support. llmtui keeps `llama_model_default_params` (load and
  lazy modes AUTO). yzma `v1.36.0`'s `ModelParams` matches the C layout,
  including `LazyMode`. Exposing `lazy_mode` or `load_mode` would be a
  separate configuration decision.
- **Not changed.** yzma `v1.36.0`'s `exp/speculative` still has only NextN
  bindings and no MTP decoder, so `draft-mtp` stays an explicit error. The
  error no longer hard-codes the yzma version. `reasoning.preserve` does not
  reach Qwen4: its template reads `reasoning_content`/`preserve_thinking`,
  and changing the shared `thinking` mapping would also change other Qwen
  templates.

Validation (macOS arm64, 32 GB):
- **Gates.** `make check`, `golangci-lint` (0 issues) and `govulncheck` (no
  vulnerabilities) pass.
- **Install.** `llmtui runtime install` size/SHA-256-verifies, extracts and
  fully verifies `b13368`.
- **SmolLM2-135M (CI model).** On CPU and on Metal, the CI native pair
  (`TestRuntimeIntegration`, `TestLoadInvalidModelQuotesNativeLog`) passes.
  `TestIsolatedRequestPreservesConversationPrefix` and
  `TestRuntimeIntegrationRuntimeContext` fail with this model on both
  `b13368` and master's `b12774`, with identical output. Laya-Q8_0's
  `TestRuntimeIntegration` fails identically on both pins: the decision model
  has no KV memory.
- **Qwen4-35B-A3B.** On Metal, the IQ2_XXS split GGUF (`qwen4exp`,
  `tokenizer.ggml.pre=qwen4`, 2 parts) loads in 9.3 s at an 8K context. That
  is 21.5 GiB with 56.4 B parameters counting the PLE table, at about
  9.2 GiB peak RSS and no swap growth. Reasoning-off text and a native
  `weather` tool call pass. The reasoning-on run exposed the control-token
  bug above. After the fix, a second load (4.8 s, 9.4 GiB peak RSS, no swap
  growth) passes all four subtests: reasoning off; `low` reasoning, with the
  answer `42` outside the reasoning stream; and tool calls with reasoning off
  and `low`. `llmtui doctor` on the built binary loads the same model as an
  embedded provider and verifies its 8192-token context.
- **Gemma 4 26B-A4B Q4_0 with its Q8_0 `mmproj`, on Metal.** These pass:
  text, native tools, vision (single image with exact usage, multiple-image
  order, native tool request and continuation, pathless list-directory, cancel
  of an image prompt with reuse), wrong-projector rejection, large prompt,
  32K `q8_0` context memory options, runtime context and isolated-request
  prefix preservation. The vision paths pass `mtmd.InitOpt`, whose C struct
  grew in this release. Peak RSS was 15.3 GiB, with swap up 112 MiB.
  `TestRuntimeVisionIntegration/reasoning_modes_isolate_thoughts` fails only
  in its `on` mode ("returned no answer"). This is the same model-behaviour
  failure the 2026-11-17 addendum records for this model on `b12359` and
  `b12110`: the 26B uses up the test's 96-token cap while reasoning. The
  `off` and default modes answer correctly.
- **Not run.** Linux, Windows, Vulkan and CUDA were not run natively: CI's
  native lane covers Linux amd64 CPU, and the symbol check covers the rest.

## 2026-12-03 addendum: runtime pin → llama.cpp v1.1.0 / yzma v1.34.0

Status: **Accepted and implemented**. This supersedes the earlier pin values
below. The upstream compatibility table pairs yzma `v1.34.0` with llama.cpp
`v1.1.0`; its binary build is `b12774` at commit
`171527522610996f5f0acf12334e185156ca8f44`. Both dependencies move
together in `go.mod` and `internal/runtime/pin.json`.

- yzma's `v1.34.0` default pins the `v1.1.0` builder manifest at
  `sha256:b9bb880db1b89ea6e9c75e802f75f2110190b516c7fc36b9197fdd519a84b827`.
  The downloaded manifest has that digest and names upstream build `b12774`.
  All eight official archive downloads match both GitHub's published asset
  digests and the authenticated builder manifest. The allowlisted regular-file
  hashes and symlink aliases were rebuilt from those archives; each Vulkan
  archive's shared files and aliases match its CPU counterpart byte for byte.
  The installer also extracted and verified all eight platform/backend
  variants from those downloaded archives in a local cross-platform check.
- The llama/mtmd library filenames move from `.1.0.0` to `.1.1.0`, and ggml
  from `.1.0.0` to `.1.1.1`. The `.1` dynamic-library aliases remain. The
  upstream license bytes are unchanged; Windows still uses the embedded
  fallback copy. The macOS `libllama` and `libmtmd` dependency lists require
  only libraries in the existing installer allowlist.
- yzma `v1.34.0` adds bindings for new llama.cpp features and follows a
  quantization-parameter layout change at `b12669`. llmtui does not call
  quantization. Its used Go APIs still compile, and the llama, mtmd and
  speculative binding loaders all resolve against `b12774`. llama.cpp
  `v1.1.0` deprecates the old `llama_batch` API that llmtui uses for text
  prefill and generation, but it still works in this release. Moving the
  sequence and vision paths to `llama_batch_ext` is a separate behavior change
  and is not required for this pin.
- A hash-pinned SmolLM2-135M GGUF passed the native CPU inference and
  provider end-to-end integration test on macOS arm64. The optional isolated
  sequence equality test fails with that model on both this pair and the
  previous `v1.33.0`/`b12359` pair; its conversation-prefix reuse assertion
  passes. That model-dependent equality failure is not introduced by this pin.

## 2026-11-17 addendum: runtime pin → llama.cpp v1.0.0 / yzma v1.33.0

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-11-06 addendum's.

- yzma `v1.32.0` → **`v1.33.0`** (`go.mod`, one line; `go.sum` gains only the
  new yzma hashes). This is yzma's declared binding for llama.cpp `v1.0.0`
  (README table: `b12347+`; `pkg/download.DefaultVersion`). The `pkg/llama`
  changes are a **struct-layout break** that must move with the runtime:
  - `ContextParams` loses `DefragThold` (llama.cpp removed the deprecated
    `defrag_thold`) from the middle of the struct and gains
    `MoeCacheCpuShare` (`float32`, `moe_cache_cpu_share`) after
    `MoeCacheSize`. A v1.32.0 binding against b12359, or the reverse, would
    misplace every field after `YarnOrigCtx`, so yzma, `go.mod` and
    `pin.json` move in one commit. llmtui never set `DefragThold`; it builds
    context parameters from `llama.ContextDefaultParams()` and sets fields by
    name, so it needs no code change. A load check against the b12359 library
    reads back the expected defaults for every field after the change
    (`f16` K/V types, `offload_kqv`, `op_offload`, `swa_full`, …).
    `MoeCacheCpuShare` stays `0` (all MoE cache misses uploaded). Exposing it
    next to `moe_cache_mib` is a separate config decision.
  - `SetWarmup` is removed (llama.cpp removed `llama_set_warmup`), and
    `Warmup` no longer calls it. llmtui uses neither.
  - `pkg/mtmd`: new gen-audio (`mtmd_gen_audio_*`, preset voices) and
    streaming-resampler (`mtmd_helper_resampler_*`) bindings. As in v1.32,
    the loader **requires** them, so a v1.33 binding cannot load an older
    `libmtmd`. llmtui uses none of them, and `mtmd_context_params` is
    unchanged.
  - `pkg/message`, `pkg/template` and `pkg/download`'s resolver are unchanged
    for llmtui's use; `pkg/llamawasm` and `exp/decide` changes do not affect
    the native build.
- llama.cpp `b12110` / `v0.9.0` → **`b12359` / `v1.0.0`**, commit
  `b1b770d90d94cad9e9ea5b993bdbc383a522fb28`. yzma's manifest `upstream_tag`
  says `b12359`, and the upstream git tag `v1.0.0` is the same commit.
- yzma pins the `v1.0.0` digest manifest (`llama-cpp-builder` release
  `v1.0.0.json`) at
  `sha256:7a0e37e1955c33346ada1885beda2cebe419f7e34ebc37aa5861c789b4e36b6b`;
  the downloaded manifest hashes to exactly that. All eight archive SHA-256s in
  `pin.json` (five platforms and three Vulkan packs) match that authenticated
  manifest. Archive sizes and every allowlisted per-file hash were computed
  from the downloaded archives.
- **SONAME major bump.** With v1.0.0 the shared-library versions become
  llama/mtmd `.1.0.0` and ggml `.1.0.0` (from `.0.9.0` / `.0.29.0`), and the
  major-version aliases change from `.0` to `.1` (`libllama.so.1`,
  `libggml-base.1.dylib`, …). The dylibs' install names and the ELF
  `DT_NEEDED` entries reference the `.1` names, so the alias set in
  `pin.json` moves with them. Nothing in llmtui hard-codes a SONAME: the
  resolver anchors on the unversioned `libllama.{dylib,so}` / `llama.dll`,
  and self-update accepts any bare-name sibling symlink. The allowlist is
  otherwise unchanged, and no archive carries a library outside it other
  than `libllama-common` and the `*-impl` tool libraries, which stay
  excluded. Vulkan packs' shared base files are byte-identical to the CPU
  archives. The upstream `LICENSE` is unchanged, and the Windows archives
  still ship no `LICENSE` (the embedded fallback copy is still byte-identical).
- Every one of the 318 `llama_*`/`mtmd_*`/`ggml_*` symbols yzma v1.33.0
  prepares through `pkg/llama`, `pkg/mtmd` and `pkg/loader` is exported by
  the libraries in all five platform archives.
- Upstream API removals between b12110 and b12359, none used by llmtui or
  bound by yzma v1.33.0: `defrag_thold`, `llama_set_warmup`, the old
  deprecated wrappers (`llama_load_model_from_file`, `llama_free_model`,
  `llama_new_context_with_model`, `llama_n_ctx_train`/`n_embd`/`n_layer`/
  `n_head`/`n_vocab`, `llama_get_state_size`, `llama_copy_state_data`,
  `llama_set_state_data`, `llama_load_session_file`,
  `llama_save_session_file`, the `llama_token_*` vocab aliases,
  `llama_vocab_cls`), and the trigger-words form of
  `llama_sampler_init_grammar_lazy`. llmtui's tool grammars use the
  non-lazy `llama_sampler_init_grammar`. `src/llama-chat.cpp` and
  `src/llama-grammar.cpp` are unchanged, and the 64-entry DRY breaker cap is
  still in place.
- **MTP status.** llama.cpp v1.0.0 moves the NextN functions from the
  `src/llama-ext.h` staging header into the public `llama.h`. It also adds
  device-row variants (`llama_set_embeddings_nextn_dev`,
  `llama_{get,set}_embeddings_nextn_rows`, `llama_set_ctx_state_src`,
  `llama_batch_ext_set_embd_state_row`) and DFlash draft-model queries.
  yzma v1.33.0 binds the NextN and device-row functions (with a fallback to
  the old `llama_set_embd_state_src` name), but only in its experimental
  `exp/speculative` package. It has no MTP or DFlash decoder: the draft loop
  is in llama.cpp's `common/speculative`, inside the unshipped
  `libllama-common`. Both bindings load against b12359 (`Available()` and
  `DeviceRowsAvailable()` report true), but llmtui still implements no
  decoder, so `speculative.type: draft-mtp` stays an explicit error. The
  binding and the C API are now aligned and no longer staging-only, so a
  native MTP decoder is a feasible separate feature. It is not a pin change.
- `github.com/jupiterrider/ffi` stays at **`v0.8.0`** (still the newest
  release and what yzma v1.33.0 requires), and `third_party/ffi` is current.
  `github.com/ebitengine/purego` stays at `v0.10.2`.

Validation: `go test -count=1 ./...`, the CI race subset, `go vet ./...`,
`gofmt`, `golangci-lint` (0 issues) and `govulncheck` (no vulnerabilities)
pass. `llmtui runtime install` downloads, size/SHA-256-verifies, extracts,
and full-verifies the b12359 darwin-arm64 runtime. yzma's `llama`, `mtmd` and
`exp/speculative` loaders all bind against it. The native integration suite
passes on Metal with `gemma-4-26B-A4B-it-Q4_0.gguf` and its Q8_0 `mmproj`
(text, native tools, vision, wrong-projector rejection, large prompt, large
context memory options, runtime context, isolated requests, and the embedded
provider factory) with one exception:
`TestRuntimeVisionIntegration/reasoning_modes_isolate_thoughts/on`. There the
26B model uses up the test's 96-token cap while still reasoning and returns no
answer. That is model behaviour, not a regression: master's pin (yzma
v1.32.0 / b12110) fails that subtest the same way with this model. The suite
was tuned on gemma-4-E4B. A local CPU-only run was not completed. CPU
coverage comes from CI's native lane (darwin and linux, SmolLM2-135M), and
Windows is covered by the symbol check above.

## 2026-11-06 addendum: runtime pin → llama.cpp v0.9.0 / yzma v1.32.0

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-10-16 addendum's.
yzma `v1.31.0` (llama.cpp `v0.8.0`) was skipped; this goes straight to the
newest stable pair.

- yzma `v1.30.0` → **`v1.32.0`** (`go.mod`, one line; `go.sum` gains only the
  new yzma hashes). This is yzma's declared binding for llama.cpp `v0.9.0`
  (its README compatibility table, and `pkg/download.DefaultVersion`).
  Unlike the last two bumps, there is **no struct-layout change** in
  `pkg/llama`: `ModelParams`, `ContextParams` and the sampler structs are
  byte-for-byte the same as v1.30.0, and `include/llama.h` between b11669 and
  b12110 adds only an `LLAMA_FTYPE_MOSTLY_F8_E4M3` enum value and the
  `LLAMA_DRY_MAX_SEQ_BREAKERS` macro. The binding changes are:
  - `pkg/llama`: `GGMLTypeF8_E4M3`/`FtypeMostlyF8_E4M3` (OCP FP8 E4M3
    weights; `GGMLTypeCOUNT` 43 → 44) and an optional `ModelDecisionLabel`.
  - `pkg/mtmd`: new capability and realtime audio-stream bindings, and
    `VideoInitParams` gains `NoSoundtrack`. yzma's `mtmd` loader now
    **requires** `mtmd_support_audio_stream`, `mtmd_audio_stream_*` and
    `mtmd_helper_get_capabilities`, so a v1.32.0 binding cannot load the
    b11669 `libmtmd` (vision would fail to initialise). This is why yzma,
    `go.mod` and `pin.json` again move in one commit. llmtui uses none of the
    new mtmd functions; `mtmd_context_params` is unchanged.
  - `pkg/message`: an LFM2 tool-call format (`<|tool_call_start|>` blocks),
    detected by content in `ParseToolCalls`/`StripMarkup` and by an `lfm`
    path substring in `DetectFormatFromPath`. Additive for llmtui: an `lfm`
    path still resolves to `auto` in `ResolveToolFormat` (it returned
    `FormatAuto` before too), so no model changes grammar. Native LFM2 tool
    grammar support would be a separate change.
  - `exp/speculative`: only MSVC-mangled alternative names for the NextN
    functions. It is still the staging binding, so `draft-mtp` remains an
    explicit error. yzma still has no reasoning-budget sampler binding.
- llama.cpp `b11669` / `v0.7.0` → **`b12110` / `v0.9.0`**, commit
  `cd959bae99ff4bed22bef2604f45241c09bbb8c8`. The release's
  `nightly-tag.txt` and yzma's manifest `upstream_tag` both say `b12110`, and
  the upstream git tag `v0.9.0` is the same commit.
- yzma pins the `v0.9.0` digest manifest (`llama-cpp-builder` release
  `v0.9.0.json`) at
  `sha256:57fcad9c240c6a1789ef6cbd0b77961cb6131b5d7aad0c1dad99b4e871a54ebd`;
  the downloaded manifest hashes to exactly that. All eight archive SHA-256s in
  `pin.json` (five platforms and three Vulkan packs) match that authenticated
  manifest. Archive sizes and every allowlisted per-file hash were computed
  from the downloaded archives.
- `compatible_range` is the exact compatible build, `b12110`–`b12110`.
  Library versions move from llama/mtmd `.0.7.0` to `.0.9.0` and ggml
  `.0.27.0` to `.0.29.0`. The allowlist and alias families are unchanged, and
  no archive carries a library outside them other than `libllama-common` and
  the `*-impl` tool libraries, which remain excluded (`libllama` and
  `libmtmd` still link only to `libggml*` and system libraries; on macOS they
  now also *weakly* link `/usr/lib/librdma.dylib`, which is optional and does
  not stop loading where it is absent). Vulkan packs' shared base files are
  byte-identical to the CPU archives. The upstream `LICENSE` is unchanged.
- Every one of the 282 `llama_*`/`mtmd_*` symbols yzma v1.32.0 prepares is
  exported by `libllama`/`libmtmd` (or `llama.dll`/`mtmd.dll`) in all eight
  archives.
- Behaviour note: b12110 caps DRY sequence breakers at 64 distinct entries
  (`LLAMA_DRY_MAX_SEQ_BREAKERS`); further entries are ignored with a llama.cpp
  log warning. llmtui's default is four, and `docs/embedded.md` documents the
  cap for `sampling.dry_sequence_breakers`.
- `src/llama-chat.cpp` (used only for plain chats with no tools, reasoning
  controls or images) is unchanged between b11669 and b12110; the chat
  auto-parser remains in the unshipped `libllama-common` (see the 2026-10-16
  addendum).
- `github.com/jupiterrider/ffi` stays at **`v0.8.0`**: it is still the newest
  upstream release and exactly what yzma v1.32.0 requires, so
  `third_party/ffi` (pristine v0.8.0 plus the lazy-loading patch) is current.
  `github.com/ebitengine/purego` stays at `v0.10.2` (yzma requires
  `v0.10.0`); purego v0.11.x is a separate change, not part of a runtime pin.

Validation: `go test -count=1 ./...`, `go vet ./...`, `gofmt` and
`golangci-lint` pass. `llmtui runtime install` downloads, size/SHA-256-verifies,
extracts, and full-verifies the b12110 darwin-arm64 runtime. The native
integration suite then passes against it with `gemma-4-E4B-it-Q4_K_M.gguf` on
Metal and CPU-only (`LLMTUI_TEST_CPU=1`): text, native tools, vision with its
`mmproj`, wrong-projector rejection, large prompt, runtime context, and the
embedded provider factory. Upstream `llama-bench` on the same model (M-series
Metal, `-p 512 -n 128 -r 3`, two alternating rounds) shows pp512
812/691 tok/s on b11669 vs 1260/1078 on b12110 (upstream's Gemma 4 E2B/E4B
prefill work), and tg128 25.6/21.5 vs 22.0/22.6, within run-to-run noise on a
loaded machine. Linux and Windows are covered by CI's native lane.

## 2026-10-16 addendum: runtime pin → llama.cpp v0.7.0 / yzma v1.30.0

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-10-15 addendum's.

- yzma `v1.29.1` → **`v1.30.0`** (`go.mod`, one line; `go.sum` gains only the
  new yzma hashes). This is yzma's declared binding for llama.cpp `v0.7.0`.
  Its `pkg/llama` changes are struct layouts that must move with the runtime:
  - `ContextParams` gains `MoeCacheSize` (`uint64`, llama.cpp's
    `moe_cache_size`) **in the middle of the struct**, after `TypeV`. A
    v1.29.1 binding against a b11669 library would misplace every later
    field (abort callback, embeddings, offload flags, samplers,
    `ctx_other`), so yzma, `go.mod` and `pin.json` move in one commit.
    llmtui builds its context parameters from `llama.ContextDefaultParams()`
    and sets fields by name, so it needs no code change and `MoeCacheSize`
    stays `0` (disabled).
  - `PerfContextData` gains two graph-reallocation counters. llmtui does not
    read perf data.
  - `pkg/message`, `pkg/mtmd`, `pkg/template` and `exp/speculative` are
    unchanged from v1.29.1.
  - Not adopted: `MoeCacheSize` (upstream's `--moe-cache-mib`, a GPU LRU
    cache for MoE experts kept in host memory) is experimental and only
    matters when experts are offloaded to the host; exposing it is a separate
    config decision (since exposed as the opt-in, default-`0` embedded
    provider key `moe_cache_mib`; see `docs/embedded.md`). `exp/speculative` is still the staging NextN binding
    (and may be unavailable on MSVC builds), so `draft-mtp` remains an
    explicit error.
- llama.cpp `b11429` / `v0.6.0` → **`b11669` / `v0.7.0`**, commit
  `620d2225cc436ab0b001e3200e590e3b286ef9ab`. yzma's manifest names `b11669`
  as the release's upstream build, and the upstream git tag `v0.7.0` is the
  same commit.
- yzma pins the `v0.7.0` digest manifest (`llama-cpp-builder` release
  `v0.7.0.json`) at
  `sha256:f8fac86089bf92657fd33fa1ea0f2ee147b4c729567a99610c64a150d7ca97d3`;
  the downloaded manifest hashes to exactly that. All eight archive SHA-256s in
  `pin.json` (five platforms and three Vulkan packs) match that authenticated
  manifest. Archive sizes and every allowlisted per-file hash were computed
  from the downloaded archives.
- `compatible_range` is the exact compatible build, `b11669`–`b11669`.
  Library versions move from llama/mtmd `.0.6.0` to `.0.7.0` and ggml
  `.0.26.0` to `.0.27.0`. The allowlist and alias families are unchanged, and
  no archive carries a library outside them other than `libllama-common` and
  the `*-impl` tool libraries, which remain excluded (`libllama` and
  `libmtmd` still link only to `libggml*`). Vulkan packs' shared base files
  are byte-identical to the CPU archives. The upstream `LICENSE` is unchanged.
- llama.cpp's template-derived chat auto-parser (`common/chat`, which derives
  reasoning/content/tool-call parsers from template output) lives in
  `libllama-common`, which llmtui neither ships nor loads. A runtime bump
  therefore cannot change how llmtui parses output. Rendering uses
  `llama_chat_apply_template` only for plain chats with no tools, reasoning
  controls or images (its `src/llama-chat.cpp` is unchanged between b11429
  and b11669); every other request renders through the Go Jinja engine, and
  reasoning, Harmony and tool-call parsing are Go code in `llamart` plus
  yzma's `pkg/message`. The parser surface that can drift is yzma's
  `pkg/message`, so review it on yzma bumps.

Validation: `go test -count=1 ./...`, `go vet ./...`, and `golangci-lint` pass.
`llmtui runtime install` downloads, size/SHA-256-verifies, extracts, and
full-verifies the b11669 darwin-arm64 runtime. The native integration suite
then passes against it with `gemma-4-E4B-it-Q4_K_M.gguf` on Metal and CPU-only
(`LLMTUI_TEST_CPU=1`): text, native tools, vision with its `mmproj` (including
cancel and reuse), wrong-projector rejection, large prompt, runtime context,
and the embedded provider factory. Upstream `llama-bench` on the same model
(M-series Metal, `-p 512 -n 128 -r 3`, two alternating rounds) shows no
meaningful change: tg128 36.9/35.9 tok/s on b11429 vs 36.2/34.4 on b11669,
pp512 within run-to-run noise. Linux and Windows are covered by CI's native
lane.

## 2026-10-15 addendum: runtime pin → llama.cpp v0.6.0 / yzma v1.29.1, ffi v0.8.0

Status: **Accepted and implemented**. Routine pinned-runtime bump plus the
vendored libffi binding. Supersedes every earlier pin value in this document,
including the 2026-09-28 addendum's.

- yzma `v1.28.0` → **`v1.29.1`** (`go.mod`, one line; `go.sum` gains only the
  new yzma hashes). This is yzma's declared binding for llama.cpp `v0.6.0`.
  Changes that touch llmtui:
  - `llama.Init()` now returns an error (backend loading from the runtime
    directory). llmtui called it as a statement, which still compiles and
    drops the error; `initBackend` now returns it and, like a load failure,
    does not latch the backend as initialized.
  - New `llama.Version()` and `llama.GGMLBackendLoadErrors(dir)`. llmtui
    records both once after initialization and shows them with the native
    backends in `/doctor` (`llama.cpp` and `backend not loaded` rows). ggml
    skips a backend library it cannot open, so a Vulkan pack without the
    system `libvulkan` otherwise falls back to the CPU with no message.
  - yzma's own `SetAbortCallback`, `SetProgressCallback` and `LogSilent` now
    share one purego callback each instead of using a new slot per call (slots
    are never freed and stop at 2000). llmtui never used those helpers: it
    registers one process-wide abort callback in the context parameters, so
    nothing changes here.
  - Other fixes llmtui inherits without code changes: `NewSampler` params and
    EOG bias, `Tokenize` with NUL bytes, mtmd `HelperEvalChunks` locking per
    context, and Windows DLL dependencies resolved from the runtime folder.
    API changes llmtui does not call: `mtmd.BitmapInit` takes a byte slice,
    `StateLoadFile`/`StateSeqLoadFile` return the token count, the session and
    state-sequence file versions are bumped, and the common `SamplerParams`
    struct changes fields.
  - Not adopted: `ModelThreads(model)` (a thread count sized from the model's
    active weight bytes, at most `llama.Threads()`) would change what
    `threads: 0` selects, so it is a separate decision; the `BatchExt`/
    `Process` batch API and `GetCausalAttn` have no llmtui use yet. The
    experimental `exp/speculative` NextN bindings remain unused and
    `draft-mtp` remains an explicit error.
- llama.cpp `b11146` / `v0.5.0` → **`b11429` / `v0.6.0`**, commit
  `d81235049384534c167caea52b85a694f6103d14`. yzma's manifest names `b11429`
  as the release's upstream build, and this time the upstream git tag `v0.6.0`
  is the same commit.
- yzma pins the `v0.6.0` digest manifest (`llama-cpp-builder` release
  `v0.6.0.json`) at
  `sha256:eae6acae7a2044bb27981d2bd72481780b5675d92b6adaefe5035364160d8153`;
  the downloaded manifest hashes to exactly that. All eight archive SHA-256s in
  `pin.json` (five platforms and three Vulkan packs) match that authenticated
  manifest. Archive sizes and every allowlisted per-file hash were computed
  from the downloaded archives.
- `compatible_range` is the exact compatible build, `b11429`–`b11429`.
  Library versions move from llama/mtmd `.0.5.0` to `.0.6.0` and ggml
  `.0.25.1` to `.0.26.0`. The allowlist and alias families are unchanged.
  `libllama-common` and the `*-impl` tool libraries remain excluded:
  `libllama` and `libmtmd` link only to `libggml*`, and yzma loads only
  `ggml`, `ggml-base`, `llama` and `mtmd`. Vulkan packs' shared base files are
  byte-identical to the CPU archives. The upstream `LICENSE` is unchanged and
  matches the embedded fallback copy.
- `github.com/jupiterrider/ffi` `v0.7.0` → **`v0.8.0`**. The copy in
  `third_party/ffi` had stayed on upstream v0.6.0 code while `go.mod` named
  v0.7.0; it is now pristine v0.8.0 plus the same lazy-loading patch,
  documented in `third_party/ffi/LLMTUI-PATCH.md`. v0.8.0 keeps the argument
  type slices passed to `ffi_prep_cif` reachable (upstream issue #19: they
  could be garbage-collected while libffi still pointed at them), embeds
  libffi 3.8.0 for macOS and Windows, and adds a Windows arm64 build.
  `purego` stays at `v0.10.2`; yzma requires `v0.10.0`, and v0.11 adds only
  platforms and struct support llmtui does not use.

Validation: `go test -count=1 ./...`, `go vet ./...`, and `golangci-lint` pass.
`llmtui runtime install` downloads, size/SHA-256-verifies, extracts, and
full-verifies the b11429 darwin-arm64 runtime. The native integration suite
then passes against it with `gemma-4-E4B-it-Q4_K_M.gguf` on Metal and CPU-only
(`LLMTUI_TEST_CPU=1`): text, native tools, vision with its `mmproj` (including
cancel and reuse), wrong-projector rejection, large prompt, and the embedded
provider factory. On that runtime `llama.Version()` reports `0.6.0-dev` with
no backend load errors. Linux and Windows are covered by CI's native lane.

## 2026-09-28 addendum: runtime pin → llama.cpp v0.5.0 / yzma v1.28.0

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-09-21 addendum's.

- yzma `v1.27.0` → **`v1.28.0`** (`go.mod`, one line; `go.sum` gains only the
  new yzma hashes). This is yzma's declared binding for llama.cpp `v0.5.0`.
  Its `pkg/llama`/`pkg/mtmd` changes are additive (thread-pool helpers,
  `ModelParams.SetCPUOnly`, two ggml symbols resolved at load:
  `ggml_backend_reg_get_proc_address`, `ggml_threadpool_params_init`), plus
  one **behavior change llmtui inherits**: `ContextDefaultParams()` and mtmd's
  `ContextParamsDefault()` now set the thread count to `llama.Threads()` —
  one thread per performance core — instead of llama.cpp's fixed 4. llmtui's
  `threads: 0` keeps those defaults, so automatic selection now follows
  yzma's performance-core count; an explicit `threads` value still wins. No
  provider code change was required. The new experimental `exp/speculative`
  NextN bindings are not used; `draft-mtp` remains an explicit error.
- llama.cpp `b10964` / `v0.4.1` → **`b11146` / `v0.5.0`**, commit
  `7fe450e19305b828c199d602c23a8337aaa1f03b`. The release's own
  `nightly-tag.txt` names `b11146`, and yzma's manifest agrees. Note the
  upstream *git* tag `v0.5.0` points three commits later, at `b11149`
  (`d2e54583…`; OpenCL kernel, CI workflow, and test changes only). The pin
  follows the build the release's binaries come from, and the CUDA build guide
  now says to check out the `bNNNNN` tag rather than the semver tag.
- yzma pins the `v0.5.0` digest manifest (`llama-cpp-builder` release
  `v0.5.0.json`) at
  `sha256:4c980eec03f12db33a8de414cbd9b2afecfe996c8c1daac63e16b074d2ffc5ab`;
  the downloaded manifest hashes to exactly that. All eight archive SHA-256s in
  `pin.json` (five platforms and three Vulkan packs) match that authenticated
  manifest and GitHub's published asset digests. Archive sizes and every
  allowlisted per-file hash were computed independently from the downloaded
  archives.
- `compatible_range` is the exact compatible build, `b11146`–`b11146`.
  Library versions move from llama/mtmd `.0.4.1` to `.0.5.0` and ggml
  `.0.24.0` to `.0.25.1`. The allowlist and alias families are unchanged.
  `libllama-common` and the `*-impl` tool libraries remain excluded because
  `libllama` and `libmtmd` still link only to `libggml*`. Vulkan packs'
  shared base files are byte-identical to the CPU archives. The upstream
  `LICENSE` is unchanged and matches the embedded fallback copy.

Validation: `go test -count=1 ./...`, `go vet ./...`, and `golangci-lint` pass.
`llmtui runtime install` downloads, size/SHA-256-verifies, extracts, and
full-verifies the b11146 darwin-arm64 runtime. The native integration suite
then passes against it with `gemma-4-E4B-it-Q4_K_M.gguf` on Metal (text, native
tools, vision with its `mmproj`, wrong-projector rejection, large prompt, and
the embedded provider factory), and the text and tool tests also pass CPU-only
(`LLMTUI_TEST_CPU=1`). Linux and Windows are covered by CI's native lane.

## 2026-09-21 addendum: runtime pin → llama.cpp v0.4.1 / yzma v1.27.0

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-09-05 addendum's.

- yzma `v1.26.1` → **`v1.27.0`** (`go.mod`). This is yzma's declared binding
  for llama.cpp `v0.4.1`; its `DefaultVersion` authenticates the same release
  manifest used below. The binding adds llama.cpp's multidimensional mtmd
  decoder-position API. llmtui does not call that new API, so no provider code
  change is required, but the new symbol is resolved when mtmd is loaded.
- llama.cpp `b10809` / `v0.4.0` → **`b10964` / `v0.4.1`**, commit
  `b29c606e28a01b1bc8c1351026a0fa6e616bf6c4`. The stable tag's platform
  binaries remain hosted under its nightly build tag, so `pin.json` records
  `b10964` and uses the official `ggml-org/llama.cpp` archive URLs.
- yzma pins the `v0.4.1` digest manifest at
  `sha256:e5fd75ea7d0f8f882de6f49968fb54fe19c4208882ae63b4d7eba97e9b747577`.
  Every archive SHA-256 in `pin.json` was checked against that authenticated
  manifest; archive sizes and all allowlisted per-file hashes were computed
  independently from the downloaded archives.
- `compatible_range` is the exact compatible build, `b10964`–`b10964`.
  Library soversions move from llama/mtmd `.0.4.0` to `.0.4.1` and ggml
  `.0.23.0` to `.0.24.0`. The allowlist and alias families are unchanged.
  `libllama-common` and the `*-impl` tool libraries remain excluded because
  `libllama` and `libmtmd` do not link to them on macOS, Linux, or Windows.
  CPU and Vulkan archives were also byte-compared for every shared base file;
  only the Vulkan backend library is additive, preserving `PackPin` semantics.

Validation: `go mod verify`, `go test -count=1 ./...`, and `go vet ./...`
pass. `llmtui runtime install` downloads, size/SHA-256-verifies, extracts, and
full-verifies the b10964 darwin-arm64 runtime; yzma v1.27.0 then resolves every
llama and mtmd symbol from that installed runtime. Model generation was not
re-run locally because no GGUF was supplied; the native CI lane remains the
cross-platform inference gate.

## 2026-09-05 addendum: runtime pin → llama.cpp v0.4.0 / yzma v1.26.1

Status: **Accepted and implemented**. Routine pinned-runtime bump. Supersedes
every earlier pin value in this document, including the 2026-09-04 addendum's.

- yzma `v1.24.0` → **`v1.26.1`** (`go.mod`). yzma 1.25 added support for
  llama.cpp's new semver-tagged releases; 1.26 added WebAssembly builds and
  SHA-256 digest-manifest verification. One binding change reached llmtui:
  `mtmd.BitmapInitFromBuf` gained a trailing `InitOpt` (video-decode options)
  argument. `internal/provider/embedded/llamart/vision.go` passes the zero
  value (`mtmd.InitOpt{}`) — every field's zero value is its documented
  default and llmtui only ever passes still images, so this avoids a native
  FFI call on an otherwise mock-friendly path. No behaviour change.
- llama.cpp `b10549` → **`b10809`**, commit
  `5266f24da75dc449bd56cbed7addb9c8e4a6a73e`. Upstream now publishes semver
  release tags (`v0.4.0`, …) whose only asset is a pointer to a nightly
  `bNNNNN` build; the binaries still live under the `bNNNNN` tag. `pin.json`
  records `b10809` (the build behind `v0.4.0`) and keeps the existing
  `ggml-org/llama.cpp` asset URLs. yzma's own `DefaultVersion` pins the same
  `v0.4.0` → `b10809` pair, verified against the yzma digest manifest
  (`sha256:b95e8680…`); every archive SHA-256 in the new `pin.json` was
  checked against that manifest before the per-file hashes were computed.
- `compatible_range` is now `b10809`–`b10809`: with semver-tagged releases the
  compatible target is a single exact build, not a range. The field is
  metadata only; nothing enforces it at runtime.
- New upstream libraries in the b10809 archives (`libllama-common`, the
  `*-impl` tool libraries) are **not** bundled — `libllama`/`libmtmd` do not
  depend on them (verified via `otool -L` / `DT_NEEDED`). The bundled file
  set and alias families are unchanged from b10549; only soversions and
  hashes move (`libggml*.0.20.2` → `.0.23.0`, `libllama*.0.1.2` → `.0.4.0`,
  `libmtmd*.0.1.2` → `.0.4.0`).

Validation: `go test ./...` and `go vet` clean on the bumped module;
`llmtui runtime install` downloads, size/SHA-256-verifies, extracts and
full-verifies the b10809 darwin-arm64 runtime; the opt-in `llamart`
integration suite (`TestRuntimeIntegration`, provider end-to-end, KV reuse,
cancellation) passes against it with a real GGUF on CPU/Metal. The CI native
lane (linux/amd64 + darwin/arm64 CPU) is the gate for the platforms not
exercised locally; vision was not re-run locally (no projector model).

## 2026-09-04 addendum: Linux NVIDIA CUDA and multi-GPU validation

Status: **Accepted (validation record)**. This addendum records a manually
validated deployment and updates stale version/support text. It changes no
design decision.

### Pin (supersedes all earlier version numbers in this ADR)

`internal/runtime/pin.json` is authoritative. As of this addendum:

- yzma `v1.24.0` (`go.mod`).
- llama.cpp tag `b10549`, commit `b2e5e9b28b2484fbf94b543432ece638996a8b97`.
- Compatible build range `b10545`–`b10549`.

Every earlier "`yzma v1.19.0`", "`b10066`", "commit `86a9c79…`" and
"`b9979`+" reference elsewhere in this document is historical and is
superseded by the values above. (The 2026-09-05 addendum supersedes these in
turn.)

### What this addendum supersedes

- **"Non-goals (first increment)"** listed *CUDA validation* as out of scope.
  CUDA inference has now been exercised end to end (details below). It remains
  a **manually validated, non-CI, non-vendor-certified** path — the design
  non-goal is lifted, a support guarantee is not added.
- **"Supported platforms (first release)"** marks Linux amd64/arm64 and
  Windows amd64 as *"Compiles but untested"*. Linux amd64 CPU inference is now
  CI-tested (per the 2026-08-19 addendum) and Linux amd64 CUDA inference has
  been manually validated. The other cells stand.
- **"Native build strategy" / "Upstream pinning"** still reference
  `scripts/fetch-llama-runtime.sh` as the fetch mechanism. That script now
  only prints a deprecation notice and delegates to `llmtui runtime install`;
  the 2026-08-19 addendum is the current description.

### Validated deployment

| Layer | Validated configuration |
| --- | --- |
| Hypervisor | VMware ESXi; GPUs assigned via **VMDirectPath I/O** (raw passthrough). No NVIDIA vGPU profile, no vGPU Manager. |
| Guest | Rocky Linux 10.x x86_64, EFI firmware, full guest-memory reservation, `pciPassthru.use64bitMMIO=TRUE` with a 64-bit MMIO window rounded up to cover the firmware's reported BAR requirement. |
| GPU | NVIDIA A16 — a board of **four independent 16 GB GPU processors**; four processors passed through as four distinct CUDA devices (~60 GiB aggregate, **not** one contiguous device). Compute capability 8.6. |
| NVIDIA stack | Open DKMS kernel module; driver 610.57.04; CUDA toolkit 13.3 (`nvcc` 13.3.73); host GCC 14.3.1. Reference versions, not minimums. |
| Runtime | llama.cpp built from the pinned tag with `-DBUILD_SHARED_LIBS=ON -DGGML_CUDA=ON`, installed to `/opt/llmtui/llama-<tag>-cuda/lib64`, registered via `/etc/ld.so.conf.d` + `ldconfig`, selected with `providers.<name>.library_path`. |
| Model | `gpt-oss-20b` `Q4_K_S` GGUF; layers split across the selected GPUs; ~34 tok/s observed on two A16 processors (uncontrolled). |

The selected design was unchanged by this exercise:

```text
embedded provider → llamart → yzma → dynamically loaded llama.cpp/ggml
  libraries → CUDA backend → multiple passed-through NVIDIA GPU devices
```

No sidecar, hidden HTTP server, application `import "C"`, or build-tag
bifurcation was introduced. The GPU layer split is llama.cpp's own default:
llmtui exposes only `gpu_layers` (`-1` → all layers), not `tensor_split`,
`split_mode`, `main_gpu`, or device selection; device visibility is
constrained with `CUDA_VISIBLE_DEVICES` at launch.

### Packaging unchanged

`llmtui runtime install` still ships **no CUDA runtime**; `--backend cuda`
still errors (no CUDA entry in `pin.json`). CUDA is an administrator-provided
`library_path` runtime and carries the documented trusted-override caveat: it
is probed for the expected `libllama`/`libggml*` files and a version-stamp
mismatch warns, but its files are not hashed against the embedded manifest.

The full operator procedure is `docs/embedded-cuda-linux.md`.

## 2026-08-19 addendum: verified runtime distribution

Status: **Accepted and implemented**. This addendum supersedes the original
native build strategy, supported-platform, resource-lifecycle, packaging,
security-download, known-limitation, and upstream-pinning text where they
conflict.

llmtui still uses yzma v1.19.0, in-process dynamic loading, no application
`import "C"`, and no sidecar. llama.cpp b10066 and commit
`86a9c79f866799eb0e7e89c03578ccfbcc5d808e` are now defined once in
`internal/runtime/pin.json` together with the yzma compatibility range,
official platform asset URLs/sizes/SHA-256 values, regular payload hashes, and
trusted aliases. Self-contained release archives ship the trimmed runtime at
`lib/llmtui/runtime`; no GGUF model is bundled.

Runtime precedence is explicit `library_path`, `YZMA_LIB`, executable-relative
bundle, managed user-data `runtime/<tag>`, then a matching stamped legacy
directory. The first two remain trusted advanced overrides. Bundled/managed
tiers require an owner-controlled directory, matching stamp and embedded file
set, and primary-library hash; `runtime verify` hashes every file. Resolution
performs no network access and no writes.

`llmtui runtime install|list|verify|uninstall` is the management surface.
Install is the only network path: it downloads an exact pinned URL, enforces
exact size and SHA-256 before archive parsing, extracts only regular allowlisted
payloads, recreates aliases from the embedded pin, fully verifies staging, and
publishes by atomic rename. Unknown existing destinations are never deleted.
Uninstall trusts the embedded pin rather than arbitrary manifest filenames.

The actual provider state machine is `unloaded -> ready -> closed`; model
loading is serialized inside the first chat but is not a distinct externally
observable state. Provider/model switch and app quit free projector, context,
and model; there is no `/runtime unload` command. The process-global native
backends remain initialized until exit.

One process-lifetime abort callback uses opaque numeric runtime IDs and a Go
registry, avoiding permanent purego callback allocation on model switches.
Failed llama library loads do not pin the attempted directory and can retry.
Windows registers the absolute verified runtime directory with
`AddDllDirectory`. Linux libffi initialization is lazy: missing
`libffi.so.8` fails only embedded inference with an actionable error, never
process startup or unrelated providers. Linux release notes and setup docs
retain `libffi8` as a system prerequisite.

CI builds and extracts every platform archive and requires doctor to report a
verified bundled tier. CPU native inference runs on macOS arm64 and Linux
amd64 against an immutable, size/SHA-256-pinned SmolLM2 GGUF fixture. macOS
continues to use `CGO_ENABLED=1`; Linux and Windows remain `CGO_ENABLED=0`.

## 2026-07-18 addendum: multimodal, tools, and reasoning

Status: **Accepted for the next increment**. This addendum supersedes only the
first increment's vision/native-tool non-goals, tool-calling section, chat
template restriction, and corresponding known limitations. The selected
in-process yzma/purego architecture, optional provider boundary, lazy health
check, serialized native access, cancellation, release packaging, and security
model remain unchanged.

The next increment extends one embedded provider entry into an explicit model
pair: a main GGUF and, when vision is enabled, its compatible `mmproj` GGUF.
`yzma/pkg/mtmd` loads the projector lazily from the same pinned llama.cpp
library directory and evaluates in-memory PNG/JPEG attachments. A provider with
no projector remains text-only and never loads `libmtmd`. Because projector
compatibility cannot be inferred safely from sibling filenames, a vision
provider exposes only its configured main model; another model/projector pair
requires another provider entry.

The existing shared request/event contract is sufficient for feature parity:
`ChatRequest.Tools`, `ChatRequest.Reasoning`, and `Message.Images` flow through
the embedded runtime, while `EventReasoning`, `EventDelta`, and terminal
`EventDone.ToolCalls` feed the existing TUI reasoning and approved tool loop.
No embedded-specific tool executor is introduced. Model-family tool grammars
come from yzma's `pkg/message`; unrecognized automatic formats keep the current
synchronous unsupported-tool error so the established prompt fallback still
works. LLMTUI adds one schema-aware Gemma compatibility seam for
`call:name{}`: yzma intentionally omits empty argument blocks, but an empty
object is valid for tools such as pathless `list_dir`. The adapter accepts that
shape only when the offered JSON schema has no missing required property, then
uses the same shared approval/execution/continuation loop. A request-local
Gemma hint requires a user-facing answer after tool results without modifying
stored conversation history.

GGUF chat-template metadata is authoritative but not every valid Jinja template
is supported by llama.cpp's `ChatApplyTemplate` convenience renderer. This was
reproduced with Gemma 4 E4B: model loading succeeds, the metadata template is
present, and `ChatApplyTemplate` rejects its macros/namespace/tool branches.
The runtime therefore tries that fast renderer for compatible auto/text
requests, then falls back automatically to the full `ardanlabs/jinja` renderer.
The fallback omits `enable_thinking` for `auto`, sets it only for explicit
`on`/`off`, and supplies tools/rich messages when required. The YAML
`chat_template` field remains an escape hatch for genuinely absent or broken
metadata, not a per-model setup requirement.

Multimodal prompts clear and invalidate the text prefix-KV bookkeeping because
image embeddings cannot be represented by its token slice. Every bitmap,
input-chunk list, projector context, llama context, and model has explicit,
ordered cleanup. Images stay in memory, are bounded and validated before FFI,
are never logged, and retain the existing history policy that does not persist
attachment bytes. Native mtmd sections that cannot be interrupted mid-call
observe cancellation at the next safe boundary; llama decode retains its abort
callback.

The compatibility invariant is unchanged: old YAML, text-only embedded models,
remote providers, default selection, and all five release targets must retain
their v0.9.5 behavior. A release-validation addendum below records why macOS
artifacts now use the real cgo runtime. The implementation and acceptance
checklist is maintained in `.claude/tasks/embedded-local-inference-plan.md`.

## Current architecture summary

llmtui contains no application cgo code or build tags. All LLM
backends implement `provider.Provider` (`internal/provider/provider.go`):
`Chat(ctx, req)` returns a `<-chan ChatEvent` that emits `EventDelta` /
`EventReasoning` events and exactly one terminal `EventDone`/`EventError`,
then closes; implementations must respect context cancellation. Providers are
constructed by a `switch pc.Type` in `internal/app/factory.go` from
`config.ProviderConfig` entries. The TUI owns retries, an inactivity
watchdog, a native-tool fallback (`toolsRejectedError` → prompt-based tool
protocol), a response cache keyed by request-shaping fields
(`internal/cache`), and drains abandoned streams so producer goroutines exit.
Release builds cover the desktop platforms in a native GitHub Actions matrix
(plus a runtime-less Android archive). macOS uses `CGO_ENABLED=1` so Metal's
native threads run with Go's real cgo runtime; Linux and Windows remain
`CGO_ENABLED=0`.

The embedded runtime is pinned once in `internal/runtime/pin.json` (currently
yzma `v1.34.0`, llama.cpp build `b12774` — the build behind upstream's
`v1.1.0` tagged release; see the 2026-12-03 addendum). Packaged
acceleration is Metal (macOS arm64) and the pinned Vulkan pack (Linux/Windows
amd64/arm64); NVIDIA CUDA on Linux is a manually validated
administrator-supplied `library_path` runtime (2026-09-04 addendum,
`docs/embedded-cuda-linux.md`).

## Problem statement

Users must run a separate inference server (Ollama, LM Studio, llama-server)
to chat with a local model. llmtui should be able to load a GGUF model from
disk into its own process and stream tokens directly, with no HTTP server.

## Goals

- In-process GGUF inference on macOS Apple Silicon (Metal, CPU fallback).
- Model loads once per chat session; streaming, cancellation, usage stats,
  chat templates, Unicode-safe output.
- Strictly opt-in; zero impact on existing providers, builds, and releases.

## Non-goals (first increment)

Model downloads/marketplace, model conversion, training, embeddings, vision,
multiple simultaneously loaded models, CUDA validation, native tool calling
for local models, an MLX backend, KV-prefix reuse beyond the conservative
strategy described below.

## Evaluated alternatives

| Option | Verdict | Reason |
| --- | --- | --- |
| A: cgo thin shim over pinned llama.cpp static libs | Rejected | Strongest compile-time safety, but requires compiling/linking llama.cpp into every artifact and forces build-tag bifurcation. Merely enabling Go's cgo runtime in a native macOS build does not adopt this design. |
| B: raw purego dlopen | Rejected | Struct-by-value ABI mirrors of `llama_context_params` (30+ volatile fields) would be hand-maintained per llama.cpp bump — exactly the class of silent-corruption risk we must not own. |
| C: maintained Go binding — **hybridgroup/yzma v1.19.0** | **Selected** | Apache-2.0; actively tracks llama.cpp (supports builds b9979+; CI runs against each upstream release); purego + jupiterrider/ffi handles ABI marshaling; covers the full needed API (verified against source: model/context lifecycle, tokenizer, batch/decode, sampler chain, `ChatApplyTemplate`, `ModelChatTemplate`, metadata, `MemoryClear`, `SetAbortCallback`, log silencing, `*DefaultParams()` backed by C calls); binding package `pkg/llama` adds only purego + jupiterrider/ffi + x/sys; no network access in the binding; cross-compiles for all five release targets with no build tags. |
| D: reuse Ollama internals | Rejected | `ollama/llama` is an internal implementation detail coupled to Ollama's fork and build layout; would embed a second application. Ollama stays an HTTP provider. |
| E: sidecar runner process | Rejected as primary | In-process loading is practical (Option C); a sidecar would be a hidden HTTP/IPC server contradicting the feature's purpose. Remains the documented mitigation path if native crashes ever prove unmanageable. |
| F: MLX | Rejected for now | mlx-c is tensor-op-level only; the LLM runtime (mlx-lm) is Python. No bindable native runtime exists; would mean writing an inference engine. Extension path preserved (see below). |

> Update 2026-12-15: rows D, E and F are re-evaluated for an *additional*
> MLX engine (not for llama.cpp) in
> [ADR 0019](decisions/0019-mlx-embedded-engine.md) (proposed) and
> [mlx-runtime-feasibility.md](mlx-runtime-feasibility.md). Ollama now ships
> a Go MLX runtime, so F's premise no longer holds. D stays rejected for
> in-process use. E becomes the proposed shape for MLX only.

## Selected implementation

New package `internal/provider/embedded`:

- `Provider` implements `provider.Provider`, `provider.CapabilityReporter`,
  and a new optional `provider.Closer` interface.
- A small internal `Runtime` interface (load model, describe, generate with
  a per-token callback, close) isolates yzma behind one seam. Two
  implementations: `llamart` (yzma-backed, real inference) and a mock runtime
  for provider-contract tests, which run everywhere with no native library.
- The TUI gains no llama.cpp-specific logic; it sees an ordinary provider.

### Dependency & license analysis

- `github.com/hybridgroup/yzma/pkg/llama` (Apache-2.0, incl. MIT-licensed
  portions from dianlight/gollama.cpp) → transitively only
  `ebitengine/purego`, `jupiterrider/ffi`, `golang.org/x/sys` (all
  permissive). `pkg/download` (go-getter, cloud SDKs) is **never imported**.
- llama.cpp itself (MIT) is **not vendored or compiled**; users supply its
  dynamic libraries. Attribution for yzma/llama.cpp ships in
  `THIRD_PARTY_NOTICES.md`.

### Native build strategy

There is no llama.cpp native build or link step in this repository. The
embedded runtime dynamically loads `libllama`/`libggml*` at runtime. The
macOS Go artifact enables cgo only to initialize the real cgo thread runtime;
it links exclusively to Apple system libraries and frameworks. Users obtain
the llama.cpp libraries by:

1. Downloading the official llama.cpp release archive for their platform
   (pinned tag, SHA256-verified) — convenience script
   `scripts/fetch-llama-runtime.sh` automates this with a hardcoded pinned
   tag and checksum; it runs only when the user invokes it.
2. Building llama.cpp from source (`cmake -B build -DBUILD_SHARED_LIBS=ON`;
   Metal is on by default on macOS) — documented in `docs/embedded.md`.

The library directory is configured via `providers.embedded.library_path`
(or the `YZMA_LIB` environment variable that yzma honors natively).

### Supported platforms (first release)

- **Supported**: macOS Apple Silicon (arm64), Metal by default, CPU
  fallback via `gpu_layers: 0`.
- **Compiles but untested**: Linux amd64/arm64, Windows amd64 (yzma claims
  support; we do not, until exercised).
- **Not supported**: darwin/amd64 inference (yzma matrix excludes it; the
  Go code still compiles there and fails gracefully at load).

### Backward-compatibility strategy

- New provider `type: "embedded"` in the existing factory switch; no
  existing type, key, flag, env var, command, or default changes.
- The `embedded` provider is **not** in `builtinProviders()` defaults with
  an active role; it is configured explicitly (a commented example is added
  to `DefaultYAML`). Normal startup never touches it.
- `provider.Closer` is optional (mirrors `CapabilityReporter`); existing
  providers are untouched. The TUI calls `Close` on provider swap and quit.
- Cache key gains a `RuntimeID` field — a fingerprint of the model-file
  identity (path, size, mtime) plus native sampling/context settings,
  supplied by providers implementing `provider.RuntimeFingerprinter` and
  empty for remote providers; version bumps v6→v7 (one-time cache
  invalidation, no correctness impact).

### Resource lifecycle

Engine state machine (mutex-guarded): `unloaded → loading → ready → closed`.

- `New` (factory): validates nothing heavy; instant.
- `HealthCheck`: cheap stat-level checks only (model file exists and is a
  regular file; library directory contains the expected library). Never
  loads the model — the TUI's 4s startup health timeout with silent
  demo-mode fallback (`internal/tui/app.go`) makes anything slower unsafe.
- First `Chat` triggers the load inside the producer goroutine (never on
  the TUI event loop): `llama.Load` → `Init` → `ModelLoadFromFile` →
  `InitFromModel`. Load progress is surfaced as `EventProgress` activity
  ("loading model …"), which the TUI already treats as watchdog-resetting
  progress, so a slow load cannot trip the inactivity timeout.
- Subsequent `Chat` calls reuse the loaded model/context (per Definition of
  Done #5).
- `Close` (provider swap, `/runtime unload`, app quit): frees sampler,
  context, model, backend deterministically under the engine mutex; further
  `Chat` calls on a closed provider return an error. No finalizers.
- yzma documents no thread-safety contract, so all native calls for a given
  engine are serialized by the engine mutex; one generation at a time.

### Streaming model

Per request (all inside the producer goroutine, engine lock held):

1. Apply chat template (below) → prompt string → `Tokenize`.
2. Validate context budget: prompt tokens + max new tokens ≤ effective
   `n_ctx` (min of configured `context_size`, model `n_ctx_train`).
3. KV strategy (conservative): the context holds two llama.cpp sequences
   over one unified KV buffer (`n_seq_max = 2`, `kv_unified`), so each can
   use all of `n_ctx`. Sequence 0 is the conversation: keep the longest
   exact common token prefix with the previous conversation request, trim
   the rest (`MemorySeqRm`), and decode only the suffix in `n_batch` chunks;
   a refused trim or an empty prefix clears memory and re-decodes. Sequence
   1 serves requests marked `provider.ChatRequest.Isolated` (task contract,
   verifier): they decode from position 0 and the sequence is emptied after
   every request, so they no longer displace the conversation prefix. If an
   isolated prompt plus its reply does not fit in the cells the conversation
   leaves free, or image embeddings make that usage unknown, memory is
   cleared first (the single-sequence behaviour). Correctness over speed.
   On Gemma 4 E4B at 131072 tokens the second sequence costs ~21 MiB (the
   window-sized SWA cache grows from 1024 to 1536 cells); the full-attention
   KV is unchanged.
4. Generation loop: `Decode` → `SamplerSample` → EOG check →
   `TokenToPiece` into a UTF-8 assembler that emits only complete runes
   (partial multibyte sequences are buffered; the remainder is flushed at
   end); stop-string scanning holds back a window of pending text.
5. Emit `EventDelta` per assembled piece via `provider.Emit`; finish with
   one `EventDone` carrying real (non-estimated) `Usage`.

### Cancellation model

`SetAbortCallback(ctx, func() bool { return goCtx.Err() != nil })` aborts
C-side compute between graph steps, and the Go loop checks `ctx.Err()`
between decode iterations. Cancellation emits the standard error path the
TUI already maps to "canceled" (partial reply kept); the engine stays
`ready` and the next prompt works. Abandoned-stream draining is inherited
from the existing TUI pattern.

### Error model

All native failures return wrapped Go errors mapped to actionable messages:
library missing (with install instructions), model file missing/directory/
invalid GGUF, unsupported architecture, context allocation failure, missing
chat template, canceled vs failed. No panics; the yzma `SetProgressCallback`
panic sites are simply never used.

### Configuration and CLI design

`ProviderConfig` gains optional embedded-only fields (ignored by other
types, `omitempty`): `model_path`, `library_path`, `context_size`,
`gpu_layers` (-1 = all/auto, 0 = CPU), `threads`, `batch_size`, and a
`sampling` block (`top_k`, `min_p`, `repeat_penalty`, `repeat_last_n`,
`seed`, `stop`). Temperature/top-p/max-tokens flow through the existing
`ChatRequest` fields and flags. `--model` may be a `.gguf` path for the
embedded provider (`llmtui chat --provider embedded --model ~/M/x.gguf`).
Two new optional persistent flags, `--context-size` and `--gpu-layers`,
bind only when set (existing precedence rules). `ListModels` returns the
configured model plus sibling `*.gguf` files for the model picker.

The pinned Yzma v1.32.0 context ABI also supports independently configured
`NThreadsBatch`, `NUbatch`, `TypeK`, `TypeV`, and `Offload_kqv`. llmtui maps
these from opt-in embedded settings while retaining the old `kv_cache_type` as
a shared K/V fallback and preserving native defaults for omitted micro-batch
and offload values. The normal autoregressive generation loop remains
unchanged.

Yzma exposes experimental MTP context fields, but its pinned release does not
expose the staging next-token embedding API used by llama.cpp's faithful
`draft-mtp` implementation. Consequently explicit `draft-mtp` is rejected at
load time rather than emulated with a divergent Go acceptance loop or direct
FFI. A future compatible Yzma/runtime pin can add that separate generation
path without altering the standard path.

### Tool calling

Capabilities are honest: no native tool support is advertised. If the TUI
sends native `Tools`, the provider returns an error phrased to match the
existing `toolsRejectedError` detector, so the session falls back to the
established prompt-based tool protocol automatically — the same path every
non-tool-capable remote model already takes. Remote-provider tool calling is
untouched.

### Chat templates

`ModelChatTemplate(model, "")` from GGUF metadata, applied with
`ChatApplyTemplate`. A config `chat_template` override exists for models
with broken metadata. If no usable template exists and no override is set,
the request fails with an actionable error — no silent guessed formats.

### Testing strategy

- Provider-contract, lifecycle, cancellation, UTF-8 assembly, stop-string,
  context-validation, config, factory, cache-key tests run against the mock
  runtime everywhere (CI included), no native library needed.
- Real-inference integration tests are opt-in:
  `LLMTUI_TEST_GGUF=/path/to/model.gguf` (+ `YZMA_LIB` or configured
  library path); they skip with a clear message otherwise.
- `go test -race` covers the Go side of engine serialization.
- Existing provider suites are the regression gate.

### Packaging strategy

Release target coverage is unchanged. GitHub Actions builds each OS/architecture
on a matching native runner and publishes the five artifacts together. macOS
arm64/amd64 use `CGO_ENABLED=1`; Linux amd64/arm64 and Windows amd64 remain
`CGO_ENABLED=0`. `make dist` builds the current native target, while
`make dist-platform` is the CI primitive. Every binary contains the embedded
provider, which activates only when the user supplies native libraries.
Missing libraries produce an actionable error, not a linker failure or panic.

### 2026-07-18 release-validation addendum: macOS cgo runtime

The first packaged Apple Silicon smoke test exposed a deterministic SIGSEGV in
Metal during `llama.Decode`. It reproduced with 14-token and 1354-token prompts,
with both `BatchGetOne` and llama-owned batches, and with current stable
purego/libffi patch releases. `CGO_ENABLED=0` plus `gpu_layers: 0` passed;
Metal plus the ordinary cgo-enabled Go build passed the full Gemma suite and
the real TUI. The fault boundary is therefore purego's fake-cgo/native-thread
environment on macOS, not model templates, prompt batch size, or Go memory.

The narrow packaging fix is native macOS release jobs with `CGO_ENABLED=1`.
This adds no `import "C"` to llmtui, does not compile or link llama.cpp, and
does not change runtime configuration. The verified arm64 artifact depends
only on `/usr/lib/libSystem`, `/usr/lib/libresolv`, CoreFoundation, and
Security; llama.cpp remains an explicitly configured dynamic dependency.

### Security considerations

Model paths are validated (exists, regular file, `~` expansion, no shell
interpolation); GGUF content is untrusted input handled by llama.cpp —
load failures surface as errors. The native library path is user-controlled
by design (documented risk: loading a library is executing code; only point
`library_path` at libraries you trust). No downloads except the explicit,
pinned, checksum-verified fetch script. Tool approval guardrails are
unchanged; model output cannot bypass them. Prompts/outputs are not logged.

### Known limitations

Single loaded model; no native tool calling; no vision; prompt processing
re-decodes on prefix mismatch; ABI mismatch between yzma and an arbitrary
user-supplied llama.cpp build is detected only via symbol-resolution failure
at `Load` (mitigated by documenting the pinned, tested llama.cpp tag);
thread-safety of the native context is enforced by our own serialization.

### Future MLX extension path

MLX (or any other runtime) plugs in as a second `Runtime` implementation
behind `internal/provider/embedded`, or as a sibling provider type — the
TUI, agent loop, config plumbing, and cache-key changes are runtime-neutral.
No TUI rewrite is required.

### Upstream pinning and upgrade procedure

- `hybridgroup/yzma` pinned in `go.mod` (v1.19.0).
- llama.cpp runtime pinned in `scripts/fetch-llama-runtime.sh`
  (tag + SHA256) and documented in `docs/embedded.md`. Upgrade = bump yzma
  per its compatibility table, bump the pinned llama.cpp tag/checksum, run
  the opt-in integration suite against a real model, update docs.
