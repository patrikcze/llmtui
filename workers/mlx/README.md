# llmtui-mlx-worker

The managed MLX inference worker behind the experimental `engine: mlx`
([ADR 0019](../../docs/architecture/decisions/0019-mlx-embedded-engine.md)).
llmtui starts it through `internal/provider/embedded/mlxrt`. To use it with
llmtui, build it into `~/.local/share/llmtui/mlx/runtime`, run
`llmtui mlx import`, and set `engine: mlx`. See
[docs/embedded-mlx.md](../../docs/embedded-mlx.md). The steps below drive the
worker directly, without llmtui, through the `mlx-poc` driver.

This is a separate Go module. The root `go build ./...`, `go vet ./...` and
`go test ./...` do not include it.

## Requirements

- macOS on Apple Silicon (darwin/arm64), Go 1.27+, and the Xcode command-line
  tools for cgo.
- Xcode with the Metal Toolchain
  (`xcodebuild -downloadComponent MetalToolchain`) and CMake, to build the
  MLX libraries from the sources pinned by `go.mod` (ollama v0.40.22: MLX
  `14e9a56`, mlx-c `3a68346` plus Ollama's two mlx-c patches):
  `./build-mlx-libs.sh <lib-dir>`. Do **not** use Homebrew's MLX libraries
  or those of another Ollama release: their ABI differs.
- A **uniformly quantized** MLX checkpoint. mlx-lm mixed-precision
  checkpoints (per-module bit overrides) are refused at import. Verified:
  `mlx-community/Qwen3-4B-Instruct-2507-4bit`.

## Try it

Everything goes under one directory you choose (`$HOME/.local/share/llmtui/mlx-poc`
below). The import writes a transformed copy of the weights there, about
2.1 GB for Qwen3-4B. The source directory is only read.

```bash
cd workers/mlx && ./build-mlx-libs.sh "$HOME/.local/share/llmtui/mlx-poc/mlx-libs" && ./build.sh "$HOME/.local/share/llmtui/mlx-poc/runtime" "$HOME/.local/share/llmtui/mlx-poc/mlx-libs" && go build -o "$HOME/.local/share/llmtui/mlx-poc/mlx-poc" ./cmd/mlx-poc
```

```bash
mkdir -p -m 700 "$HOME/.local/share/llmtui/mlx-poc/store"
```

```bash
env -i HOME="$HOME" PATH=/usr/bin:/bin OLLAMA_MODELS="$HOME/.local/share/llmtui/mlx-poc/store" "$HOME/.local/share/llmtui/mlx-poc/runtime/llmtui-mlx-worker" import --source "$HOME/.cache/huggingface/hub/models--mlx-community--Qwen3-4B-Instruct-2507-4bit/snapshots/50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b" --name qwen3-4b --renderer qwen3-vl-instruct
```

Chat once. The answer goes to stdout; statistics go to stderr.

```bash
"$HOME/.local/share/llmtui/mlx-poc/mlx-poc" -runtime "$HOME/.local/share/llmtui/mlx-poc/runtime" -store "$HOME/.local/share/llmtui/mlx-poc/store" -model qwen3-4b -prompt "Name three Czech castles." -max 200
```

Run the 12-scenario suite (streaming, cancel, stops, tools, shutdown, kill
detection). It prints a JSON report.

```bash
"$HOME/.local/share/llmtui/mlx-poc/mlx-poc" -runtime "$HOME/.local/share/llmtui/mlx-poc/runtime" -store "$HOME/.local/share/llmtui/mlx-poc/store" -model qwen3-4b > /tmp/mlx-poc-report.json
```

Check the native payload against the digests written at build time:

```bash
cd "$HOME/.local/share/llmtui/mlx-poc/runtime" && shasum -a 256 -c SHA256SUMS
```

`mlx-poc` flags: `-prompt` (chat mode), `-system`, `-max` (tokens, default
512), `-temp` (default 0.7). Without `-prompt` it runs the suite.

## Notes

- `--renderer qwen3-vl-instruct` works around an upstream pairing bug. For
  `Qwen3ForCausalLM`, Ollama infers the `qwen3-coder` renderer (XML tool
  calls) together with the `qwen3` parser (JSON). Leave the flag out and
  every tool call is reported as malformed.
- Checkpoints whose `quantization` block has no `mode` are imported as
  `affine`, but only when the safetensors headers prove the affine layout.
  The import event lists every such normalization.
- The worker exits when its stdin closes and cancels any running
  generation. That is why a plain `echo '{…}' | llmtui-mlx-worker serve`
  reports `cancelled`. Use `mlx-poc -prompt` instead.
- To remove everything: `rm -rf "$HOME/.local/share/llmtui/mlx-poc"`.

## Protocol v2 (stdin/stdout JSON lines)

Requests: `{"op":"generate","id":…,"messages":[…],"tools":[…],"think":bool,"options":{"temperature","top_p","top_k","min_p","num_predict","stop","seed","context_limit"}}`,
`{"op":"cancel","id":…}`, `{"op":"render",…}` (returns the exact prompt).

Events: `ready`, then per request `delta` (`kind`: `text` or `reasoning`),
`tool_call`, and exactly one terminal event: `done` (`done_reason`:
`stop`, `length` or `cancelled`; `usage_known`; `completion_estimated` after
a stop string) or `error` (`code`, for example `malformed_tool_call` or
`context_exceeded`). `serve --context N` sizes the MLX caches, and
`context_limit` is enforced per request. `import` ends with an `imported`
event carrying `protocol`, `manifest_digest`, `renderer`, `parser`,
`tool_support` and `thinking_support`.
