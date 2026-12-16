// Package mlxrt implements the embedded engine "mlx" (ADR 0019): an
// embedded.Runtime that drives llmtui's managed MLX worker,
// llmtui-mlx-worker (built from workers/mlx), over JSON lines on inherited
// stdin/stdout pipes.
//
// This is managed local inference, not in-process inference. The package is
// pure Go and builds on every platform. It contains no cgo and loads no
// native library, so selecting llama.cpp, or not using an embedded provider
// at all, never touches MLX. Native MLX code runs only in the worker child
// process, which is started by Load, never by Probe or a health check.
//
// Contracts:
//
//   - The worker binary and every file under the runtime directory are
//     verified against the directory's SHA256SUMS before each launch. An
//     unlisted file or a symlink there is refused, because the worker's
//     library search would load it.
//   - The worker runs with an empty environment apart from HOME, a fixed
//     PATH and OLLAMA_MODELS (the private store), and with its working
//     directory set to the verified runtime root.
//   - Closing the worker's stdin stops it. That covers both Close and the
//     death of the llmtui process, so no worker outlives its parent.
//   - The worker never executes tools. Parsed calls become provider.ToolCall,
//     and an unparseable attempt becomes embedded.MalformedToolCallError.
//   - Models are read only from the private store, after an explicit
//     `llmtui mlx import`. The source directory is never written. An import
//     whose source files changed since it was made is refused as stale.
package mlxrt
