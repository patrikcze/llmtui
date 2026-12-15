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
Design: [ADR 0019](architecture/decisions/0019-mlx-embedded-engine.md).

## How it works

This is **managed local inference, not in-process inference.**

- `llmtui` itself stays pure Go. Selecting MLX loads no native library into
  the llmtui process.
- When a chat with an `engine: mlx` provider first needs the model, llmtui
  starts `llmtui-mlx-worker`. llmtui never starts it during startup or a
  health check.
- The worker is a separate Go program in `workers/mlx`. It is built on
  Ollama's MLX runner, which wraps Apple's MLX library.
- It talks to llmtui over JSON lines on its stdin and stdout. It opens no
  network port.
- The worker only generates text. Tool calls go back to llmtui as ordinary
  tool calls, and llmtui's approval, validation and recovery handle them as
  for any other provider.
- Closing the worker's stdin stops it. That happens when you switch provider,
  quit, or llmtui dies, so a worker never outlives llmtui.
- Ollama does not need to be installed, and no server needs to be running.

## Requirements

- macOS on Apple Silicon (`darwin/arm64`). The `metal_v4` MLX libraries
  built by Ollama v0.40.22 target macOS 26.2+ (`minos 26.2`; the worker
  executable itself targets macOS 14.0) and are ad-hoc signed locally. On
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
cd workers/mlx && ./build-mlx-libs.sh "$HOME/.local/share/llmtui/mlx/libs" && ./build.sh "$HOME/.local/share/llmtui/mlx/runtime" "$HOME/.local/share/llmtui/mlx/libs"
```

`build-mlx-libs.sh` clones ollama at the pinned tag, checks its commit, and
builds only the Metal backend. That build fetches MLX and mlx-c from
`github.com/ml-explore` at the pinned commits and applies Ollama's mlx-c
patches. It takes a while and uses `JOBS` (default 4) parallel jobs.
The script writes `llmtui-mlx-worker`, its MLX libraries and a `SHA256SUMS`
file.

- Before every launch, llmtui checks every file in that folder against
  `SHA256SUMS`.
- An extra file, a symlink or a changed file blocks the launch.
- If you rebuild the worker, import your models again.

## Import a model

MLX models must be imported before use:

```bash
llmtui mlx import ~/models/mlx/Qwen3-4B-Instruct-2507-4bit --renderer qwen3-vl-instruct
```

What the import does:

- Copies the weights into a private store, `~/.local/share/llmtui/mlx/store`
  by default.
- Only reads the source folder, so the original files are never changed.
- Downloads nothing and runs no Python or model-supplied code.

Import again whenever the checkpoint's files or the worker change. llmtui
notices both and refuses to load a stale import, telling you the command to
run.

Point the import at the same folder as the provider's `model_path`. A Hugging
Face cache snapshot folder works. A checkpoint that mixes quantization widths
across layers is refused at import, because the pinned runtime cannot load
it.

`--renderer` and `--parser` override the prompt format and the tool parser
that the worker infers from the checkpoint. For Qwen3 Instruct, use
`--renderer qwen3-vl-instruct`. The inferred format asks the model for XML
tool calls, but the parser expects JSON, so every tool call would fail.

To verify the worker and an import without loading anything:

```bash
llmtui mlx status ~/models/mlx/Qwen3-4B-Instruct-2507-4bit
```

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

## What is verified

Native runs used Apple M5 (32 GiB, macOS 27.2) with
`mlx-community/Qwen3-4B-Instruct-2507-4bit` at revision
`50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b`, imported with
`--renderer qwen3-vl-instruct`. Verified with two worker builds: ollama v0.40.19 with the Ollama.app 0.40.19
MLX libraries, and ollama v0.40.22 with MLX built from source (MLX
`0.32.5-87-g14e9a56`).

| Capability | Status |
| --- | --- |
| Text generation, streaming, system prompts, multi-turn, UTF-8 | Verified (native) |
| Real prompt and completion token counts, prefix-cache reuse counts | Verified (native) |
| Cancellation and a new generation right after | Verified (native) |
| `max-tokens` truncation, stop strings | Verified (native). After a stop string the completion count is marked as an estimate. |
| Context limit (oversized prompt refused) | Verified (native) |
| Native tool calls and tool-result follow-ups (Qwen3 + `qwen3-vl-instruct`/`qwen3`) | Verified (native) |
| Worker crash detection, restart on the next request, no orphaned workers | Verified with test workers, and crash detection on hardware in the PoC |
| Memory pressure warnings, automatic worker recycle under critical pressure, and OOM hints | Verified with unit/fake-worker tests; live allocator counters verified on hardware |
| `llmtui doctor` and TUI `/doctor` MLX reporting (engine, worker verification, import status, worker memory) | Verified (unit tests and live `llmtui doctor`) |
| `/agent` tool loop with MLX (approval, malformed-call recovery, duplicate-call blocking, fenced fallback) | Verified with TUI tests over `embedded.Provider` |
| Tools for any other renderer/parser pair | Not offered. llmtui uses its prompt-based tool protocol. |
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
- **"requires macOS on Apple Silicon"**: use a llama.cpp provider on this
  machine.
- **Native tool calls refused for a model**: its prompt format and tool
  parser are not a verified pair, so llmtui switches to its prompt-based tool
  protocol automatically.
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
