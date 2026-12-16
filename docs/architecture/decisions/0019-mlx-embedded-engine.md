# ADR 0019: MLX as an explicit embedded engine via an llmtui-managed worker

Status: **Accepted (experimental).** Phase 1 passed natively (feasibility
§11). Phase 2 is implemented on the feature branch: `engine: mlx`,
`internal/provider/embedded/mlxrt` and `llmtui mlx import`. It is verified
natively through llmtui on Qwen3-4B-Instruct-2507 4-bit (feasibility §12).
The worker still uses ollama v0.40.19 with Ollama.app's MLX libraries, and
the pinned source build is open. Evidence:
[mlx-runtime-feasibility.md](../mlx-runtime-feasibility.md). User guide:
[embedded-mlx.md](../../embedded-mlx.md).

This ADR re-opens rows D (Ollama internals), E (sidecar runner) and F (MLX) of
the alternatives table in
[embedded-local-inference.md](../embedded-local-inference.md). Those rows
assumed no bindable native MLX LLM runtime existed. Ollama now ships one in
Go (`mlx/`, `mlxrunner/`, v0.40.22). The rows stay accurate for the llama.cpp
decision they were written for.

## Context

Users with Apple Silicon want to run mlx-community SafeTensors checkpoints
without operating a separate server. llama.cpp/GGUF stays the default engine
and must not change. Ollama's MLX code is application-internal: it has no
exported generation API (only an unauthenticated loopback HTTP server). It
loads only Ollama-manifest blobs, which an import that repacks tensors
produces. It needs a patched mlx-c ABI. And its `package mlx` `init()`
dlopens `libmlxc`, with a CWD-relative search, in any process that imports it.

## Decision

| Concern | Rule |
| --- | --- |
| Selection | `engine: mlx` on a `type: embedded` provider. Omitted or `llama.cpp` keeps today's behavior exactly. The engine is never inferred from paths or directory contents. Explicit `mlx` on a non-darwin/arm64 platform is an error, never a llama.cpp fallback. |
| Process model | Managed local inference: a separate `llmtui-mlx-worker` executable, started only when an MLX provider loads, speaking JSON lines over inherited stdin/stdout. No network listener. It exits when stdin closes, and shutdown is bounded. It is not in-process embedded inference, and the docs must say so. |
| Reuse | The worker is a separate Go module that requires `github.com/ollama/ollama` at a pinned stable tag (v0.40.22, `e6d2dbc`), plus a small carried additive shim exporting load, submit and cancel. Nothing Ollama-related enters llmtui's main `go.mod`. |
| Native runtime | MLX `14e9a56` + mlx-c `3a68346` + Ollama's carried mlx-c patches, built once per pin. The worker and dylibs are installed by an explicit command, SHA-256 verified before every launch, and launched with `cmd.Dir` set to the verified runtime root. They are separate from the llama.cpp runtime and its pins. |
| Models | An explicit import into an llmtui-private Ollama-format store. Source directories are read-only. No automatic download, conversion or `trust_remote_code`. |
| Authority | The worker only renders, generates and parses. Tool calls cross as data into `provider.ToolCall` or `MalformedToolCallError`. Approval, execution, recovery and duplicate prevention stay in llmtui. |
| Truthfulness | Each capability stays `unsupported` until an opt-in native test verifies it. GBNF structured output is `unsupported` for MLX. |
| Compatibility | Existing configs, the default runtime factory, GGUF fingerprints, model discovery and switching are unchanged for llama.cpp providers. |

## Alternatives

In-process import was rejected. It adds unconditional startup dlopen, cgo and
Metal in the main binary, gives up crash isolation, and has no API. A full
fork or vendoring was rejected because of churn and ABI ownership. Direct
MLX-C was rejected because it means writing an engine. Python mlx-lm is a
parity oracle only. A Swift worker on mlx-swift-lm is the documented
fallback if the import copy or the shim proves too costly. Details are in the
feasibility document, §6.

## Rollback

Remove the `mlx` engine value and the `mlxrt` package, and uninstall the worker
runtime directory. The llama.cpp path has no dependency on any of them.
