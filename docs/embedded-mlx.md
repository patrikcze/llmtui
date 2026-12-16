# Embedded MLX engine (experimental)

An embedded provider can run an MLX checkpoint (SafeTensors) on Apple Silicon
instead of a GGUF file in llama.cpp. You choose this with `engine: mlx`. Leave
`engine` out and nothing changes: llama.cpp stays the default, and existing
configurations, GGUF discovery and response-cache keys behave exactly as
before.

**Status: experimental.** It is verified on one model (see "What is verified").
It is not part of any release. It needs a worker you build yourself, and the
upstream runtime it uses carries known import defects (listed in
[mlx-runtime-feasibility.md](architecture/mlx-runtime-feasibility.md) §11).
Design: [ADR 0019](architecture/decisions/0019-mlx-embedded-engine.md) and
[ADR 0020](architecture/decisions/0020-mlx-runtime-distribution.md).

## How it works

This is **managed local inference, not in-process inference.**

- `llmtui` itself stays pure Go. Selecting MLX loads no native library into
  the llmtui process.
- When a chat with an `engine: mlx` provider first needs the model, llmtui
  starts `llmtui-mlx-worker` (protocol v3). llmtui never starts it during
  startup or a health check.
- The worker is a separate Go program in `workers/mlx`. It is built on
  Ollama's MLX runner (`v0.40.22`), which wraps Apple's MLX library, with a
  narrow LLMTUI patch (`workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch`)
  that confines dynamic library loading strictly to `<runtime_dir>/lib/ollama/`.
- It talks to llmtui over synchronized JSON lines on its stdin and stdout. It
  opens no network port.
- The worker confirms Metal GPU initialization before reporting `ready` and
  refuses silent CPU fallback.
- The worker only generates text. Tool calls go back to llmtui as ordinary
  tool calls, and llmtui's approval, validation and recovery handle them as
  for any other provider.
- Closing the worker's stdin stops it. That happens when you switch provider,
  quit, or llmtui dies, so a worker never outlives llmtui.
- Ollama does not need to be installed, and no server needs to be running.

## Requirements

- macOS on Apple Silicon (`darwin/arm64`). Effective minimum macOS depends on
  the built Metal backend variant and is measured across the worker and every
  bundled `.dylib` via `vtool -show-build` and recorded in `RUNTIME_META.json`:
  - `metal_v4`: targets macOS 26.2+ (`minos 26.2`; verified on macOS 27.2).
  - `metal_v3`: targets macOS 14.0+ (build support added; macOS 14–26.1
    hardware execution is not yet verified).
  - Local builds are ad-hoc linker-signed (`local user-built runtime`). On
    other platforms `engine: mlx` is refused with a clear error, and llmtui
    does **not** fall back to llama.cpp. Everything else still builds and
    starts normally there.
- A worker build: Go, Xcode with the Metal Toolchain, and CMake. The MLX
  libraries are compiled from the sources pinned by the worker's Ollama
  version (see "Build the worker").
- Free disk space about the size of the model, because the import copies its
  weights.

## Build the worker

```bash
cd workers/mlx
MLX_BACKEND=auto ./build-mlx-libs.sh "$HOME/.local/share/llmtui/mlx/libs"
./build.sh "$HOME/.local/share/llmtui/mlx/runtime" "$HOME/.local/share/llmtui/mlx/libs"
```

- `MLX_BACKEND` accepts `auto` (selects `metal_v4` on macOS ≥ 26.2, else
  `metal_v3`), `metal_v3`, or `metal_v4`.
- `build-mlx-libs.sh` clones Ollama at the pinned tag, verifies its commit,
  compiles the selected Metal backend from pinned `ml-explore/mlx` and
  `ml-explore/mlx-c` sources with Ollama's patches, stages all mandatory
  upstream license and Apache-2.0 NOTICE files into `<libs>/licenses/`, and
  writes `LIBS_META.json`. It uses `JOBS` (default `4`) parallel jobs.
- `build.sh` vendors Ollama into a temporary build directory, applies
  `workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch`, copies the
  native libraries and staged licenses into `<runtime>`, computes
  `effective_min_macos`, writes `RUNTIME_META.json`, and hashes every file into
  `SHA256SUMS`.

Integrity & trust notes:

- Before every launch and import, llmtui verifies every file in the runtime
  folder against `SHA256SUMS` and rejects missing files, unlisted files, or
  symlinks.
- Locally built runtimes are reported as **`local user-built runtime (local
  checksums verified; publisher provenance not independently established)`**.
  `SHA256SUMS` detects corruption and drift, not supply-chain tampering by a
  process that can write to the runtime directory.
- If you rebuild the worker, import your models again.

## Import, inspect, and prune models

MLX models must be imported before use:

```bash
llmtui mlx import ~/models/mlx/Qwen3-4B-Instruct-2507-4bit --renderer qwen3-vl-instruct
```

What the import does:

- Copies the weights into a private store, `~/.local/share/llmtui/mlx/store`
  by default (protected with a shared cross-process lock).
- Only reads the source folder, so the original files are never changed.
- Validates uniform quantization across `quantization`, `quantization_config`,
  and `text_config.quantization` (refusing conflicting metadata or mixed
  per-layer precision).
- Downloads nothing and runs no Python or model-supplied code.

Import again whenever the checkpoint's files or the worker change. llmtui
notices both and refuses to load a stale import, telling you the command to
run.

Point the import at the same folder as the provider's `model_path`. A Hugging
Face cache snapshot folder works.

`--renderer` and `--parser` override the prompt format and the tool parser
that the worker infers from the checkpoint. For Qwen3 Instruct, use
`--renderer qwen3-vl-instruct`. The inferred format asks the model for XML
tool calls, but the parser expects JSON, so every tool call would fail.

To verify the worker and an import without loading anything:

```bash
llmtui mlx status ~/models/mlx/Qwen3-4B-Instruct-2507-4bit
```

To inspect or reclaim unreferenced blobs left behind by re-imports:

```bash
llmtui mlx prune          # dry-run (default, non-destructive)
llmtui mlx prune --apply  # deletes only unreferenced blobs under exclusive store lock
```

`llmtui mlx prune` fails closed if any worker or import holds the store lock,
if a staging directory (`.import-*`) exists, if any manifest or sidecar is
unreadable, or if any unexpected symlink is present. It never touches original
Hugging Face checkpoints or `~/.ollama`.

## Configure

```yaml
providers:
  local-mlx:
    type: embedded
    engine: mlx
    model_path: ~/models/mlx/Qwen3-4B-Instruct-2507-4bit
    context_size: 8192
    # Optional; these are the defaults:
    # mlx:
    #   runtime_dir: ~/.local/share/llmtui/mlx/runtime
    #   store_dir:   ~/.local/share/llmtui/mlx/store
    # Supported sampling keys: top_k, min_p, seed, stop.
```

Settings llmtui uses with `engine: mlx`:

| Key | Behaviour |
| --- | --- |
| `context_size`, `--context-size` | Prompt plus output limit in tokens, enforced by the worker. A prompt that does not fit is refused, and output stops when the context is full. `0` means the smaller of 8192 and the model's maximum. |
| `chat.temperature`, `chat.top_p`, `--max-tokens` | Per request, as for every provider. |
| `sampling.top_k`, `sampling.min_p`, `sampling.seed`, `sampling.stop` | Passed to the MLX sampler. Unlike llama.cpp, MLX gets no llmtui sampling defaults. |
| `mlx.runtime_dir`, `mlx.store_dir` | Absolute paths (a leading `~` is allowed). |

Settings that only configure llama.cpp are **refused by name** rather than
ignored or translated. They are `gpu_layers` and `--gpu-layers`, `threads`,
`batch_size`, `kv_cache*`, `flash_attention`, `chat_template`, `tool_format`,
`mmproj_path`, `library_path`, `speculative`, `reasoning`, the rope/YaRN keys,
and the repeat, presence and DRY penalties. An `mlx:` block on a provider
without `engine: mlx` is refused as well.

## Memory diagnostics and pressure handling

- TUI `/doctor` reports live MLX allocator counters as **active**, **peak**,
  and **allocator cache** (MLX's free-list buffer cache — distinct from the
  transformer KV cache, which is accounted inside active memory).
- Under elevated memory pressure, `mlxrt` first attempts `clear_cache`
  (`mlx.ClearCache()`) to reclaim unused allocator buffers before recycling the
  worker.
- Under sustained OS-wide critical memory pressure, a 60-second cooldown
  prevents recycle-and-reload thrashing while self-critical MLX allocations
  (≥ 80% of host RAM) always recycle immediately.
- Unexpected `SIGKILL` terminations are reported with qualified causes (memory
  pressure, external termination, or OS enforcement) rather than assuming OOM
  without supporting evidence.

## What is verified

Native runs used Apple M5 (32 GiB, macOS 27.2.1) with
`mlx-community/Qwen3-4B-Instruct-2507-4bit` at revision
`50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b`, imported with
`--renderer qwen3-vl-instruct`, running protocol v3 against Ollama `v0.40.22`
and source-built MLX `0.32.5-87-g14e9a56` (`metal_v4`).

| Capability | Status |
| --- | --- |
| Text generation, streaming, system prompts, multi-turn, UTF-8 | Verified (native) |
| Explicit Metal GPU confirmation (`metal: true`, `device: "metal"`) | Verified (native) |
| Real prompt and completion token counts, prefix-cache reuse counts | Verified (native) |
| Isolated requests (`GenRequest.Isolated`) preserving main conversation prefix cache | Verified (native: 58/74 prompt tokens reused after an isolated verifier turn) |
| Cancellation and a new generation right after | Verified (native) |
| `max-tokens` truncation, stop strings | Verified (native). After a stop string the completion count is marked as an estimate. |
| Context limit (oversized prompt refused) | Verified (native) |
| Native tool calls and tool-result follow-ups (`Qwen3ForCausalLM` + `qwen3-vl-instruct`/`qwen3`, non-thinking, `v0.40.22`) | Verified (native) |
| Worker crash detection, restart on the next request, no orphaned workers | Verified with test workers, and crash detection on hardware in the PoC |
| Memory pressure warnings, `clear_cache` reclamation, recycle hysteresis, qualified `SIGKILL` | `clear_cache` and live counters verified on hardware; pressure thresholds & cooldown verified with deterministic unit/fake-worker tests |
| Strict pre-`dlopen` library boundary (refuses parent/CWD fallback) | Verified (unit tests + hardware negative test) |
| `llmtui doctor`, TUI `/doctor`, `llmtui mlx status`, `llmtui mlx prune` | Verified (unit tests + live CLI runs) |
| `/agent` tool loop with MLX (approval, malformed-call recovery, duplicate-call blocking, fenced fallback) | Verified with TUI tests over `embedded.Provider` |
| Native tools for any other model profile (different architecture, thinking checkpoint, or renderer/parser) | Not offered. llmtui uses its prompt-based tool protocol. |
| Reasoning streams | Unverified (no thinking model tested); reported as unknown |
| Structured output / GBNF grammars | Unsupported (refused) |
| Vision / image input | Unsupported (refused) |
| Speculative decoding, quantized KV cache settings | Not offered |
| Model switching in the TUI picker | Only between imported MLX folders typed as paths. No sibling discovery. |
| The interactive TUI with MLX | Verified by hand once (2026-12-15): `llmtui chat --provider local-mlx` with workspace tools on answered correctly with real usage (6662 prompt tokens). |

Performance has not been compared with llama.cpp. No speed claim is made.

## Troubleshooting

- **"is not imported" / "import is stale" / "different worker build"**: run
  the `llmtui mlx import` command printed in the error.
- **"does not match SHA256SUMS" / "unlisted file" / "symlink"**: the runtime
  folder changed after it was built. Rebuild it with `build.sh`.
- **"requires worker protocol 3"**: an older protocol v2 worker received an
  isolated request; rebuild the worker with `workers/mlx/build.sh` and
  re-import.
- **"requires macOS on Apple Silicon"**: use a llama.cpp provider on this
  machine.
- **Native tool calls refused for a model**: its model profile (architecture,
  renderer, parser, thinking mode, Ollama version) is not verified, so llmtui
  switches to its prompt-based tool protocol automatically.
- **"prompt exceeds the configured MLX context"**: raise `context_size` or
  shorten the conversation.
- **The worker exited unexpectedly**: the error includes the last lines of
  its output. The next request starts a fresh worker.

## Integration test (opt-in)

```bash
LLMTUI_TEST_MLX_MODEL=<model-dir> LLMTUI_TEST_MLX_RUNTIME=<runtime-dir> \
LLMTUI_TEST_MLX_STORE=<store-dir> go test -count=1 -run TestEmbeddedMLXProviderIntegration -v ./internal/app/
```

The test skips silently without those variables. A green `go test ./...`
does not mean MLX was exercised.

## Removing MLX

Delete the `engine: mlx` providers from your config and remove
`~/.local/share/llmtui/mlx`. No other part of llmtui depends on it.
