# Provider Capability and Context-Capacity Matrix

> Consolidated overview: [`README.md`](README.md). Earlier tri-state capability background: [`v1-provider-capabilities.md`](v1-provider-capabilities.md).

This matrix documents how `llmtui` resolves transport, protocol, tool-calling,
concurrency, and per-sequence context-window capabilities across every supported
local backend (`internal/provider`, `internal/provider/embedded`,
`internal/provider/ollama`, `internal/provider/openai`).

## 1. Capability matrix by backend

| Capability | Embedded (`llamart`) | Ollama (`/api/chat`) | LM Studio (`/v1` + `/api/v0/models`) | `llama-server` (`/v1` + `/props` + `/slots`) | vLLM / TGI (`/v1`) | Generic OpenAI-compatible (`/v1`) |
| --- | --- | --- | --- | --- | --- | --- |
| Streaming (`EventDelta`) | Supported (in-process token callback) | Supported (NDJSON; requires `"done":true` terminal frame) | Supported (SSE; requires `[DONE]` / `finish_reason`) | Supported (SSE) | Supported (SSE) | Supported (SSE) |
| Model listing | Local `.gguf` scan | `GET /api/tags` | `GET /v1/models` + `/api/v0/models` | `GET /v1/models` | `GET /v1/models` | `GET /v1/models` |
| Vision detection | GGUF `mmproj` metadata (`Authoritative`) | `/api/tags` `capabilities` (`"vision"`), fallback heuristic | `/api/v0/models` `type == "vlm"`, fallback heuristic | Model-ID heuristic or override | Model-ID heuristic or override | Model-ID heuristic or override |
| Token usage accounting | Exact native token counts | `prompt_eval_count` + `eval_count` (estimated fallback if 0) | `stream_options.include_usage` (estimated fallback) | `stream_options.include_usage` (estimated fallback) | `stream_options.include_usage` | `stream_options.include_usage` (estimated fallback) |
| Native tool calls | Supported when model grammar/family is supported; explicit `unsupported` otherwise (skips doomed probe) | `supported` for known families (e.g. GPT-OSS), `unknown` -> 1 optimistic request -> session-keyed fallback to fenced | `supported` for GPT-OSS, `unknown` -> 1 optimistic request -> fenced fallback | Same as OpenAI-compatible | Same as OpenAI-compatible | `unknown` -> 1 optimistic request -> fenced fallback |
| Fenced tool protocol (` ```tool `) | Supported fallback, budget-bounded (`boundToolResultsToBudget`) | Supported fallback, budget-bounded, response-cache bypassed | Supported fallback, budget-bounded, response-cache bypassed | Supported fallback, budget-bounded, response-cache bypassed | Supported fallback, budget-bounded, response-cache bypassed | Supported fallback, budget-bounded, response-cache bypassed |
| Multi-call batch emission | Grammar-dependent (`unsupported` on Harmony `<\|call\|>`) | Model-dependent (`unknown` unless overridden) | Model-dependent (`unknown` unless overridden) | Model-dependent | Model-dependent | Model-dependent |
| Tool execution concurrency | Controller-owned: read/web calls may share read gate; all writes/commands/MCP/personal-apps are serialized exclusively | Same single controller gate | Same single controller gate | Same single controller gate | Same single controller gate | Same single controller gate |
| Interrupted stream replay safety | Never emits tool calls on error/cancel | Emits tool calls only on terminal `"done":true`; truncated stream returns `ErrStreamInterrupted` | Emits tool calls only on terminal completion; ambiguous drop never replays a tool call | Same as OpenAI-compatible | Same as OpenAI-compatible | Same as OpenAI-compatible |
| Hard generation token cap | Enforced in-process via sampler/token loop | Requested via `options.num_predict`; conservative admission reservation enforced before send | Requested via `max_tokens`; conservative admission reservation enforced before send | Requested via `max_tokens`; conservative admission reservation enforced before send | Requested via `max_tokens` | Requested via `max_tokens`; post-hoc usage is never treated as an admission cap |
| Safe provider worker concurrency | **1** (single sequence isolation per active request; verifier uses isolated fresh sequence) | **1** default (server `OLLAMA_NUM_PARALLEL` is not advertised) | **1** default | **1** default unless `/slots` verified | **1** default | **1** default |

## 2. Context capacity semantics (`ProbeContextCapacity`)

`llmtui` separates four distinct quantities that local servers often conflate:

1. **Configured request window** (`context.max_context_tokens` or `providers.<name>.capabilities.context_window_tokens`, validated positive).
2. **Admitted per-sequence window** (`ContextCapacity.AdmittedSequenceTokens` with `Authoritative: true`).
3. **Architectural model maximum** (`ContextCapacity.ModelMaxTokens`, or `modelprofile.Profile.ContextWindow`).
4. **Server-wide multi-slot KV pool** (`ContextCapacity.TotalKVTokens` across `TotalSlots`).

| Backend & endpoint | What the server reports | How `llmtui` interprets it |
| --- | --- | --- |
| **Embedded** (`llamart`) | Loaded GGUF `ContextSize` and `NCtxTrain` | `AdmittedSequenceTokens = effectiveContextLen()`, `ModelMaxTokens = NCtxTrain`, `Authoritative = true`. |
| **Ollama** (`POST /api/show`) | `parameters` (`num_ctx <N>`) and `model_info.<arch>.context_length` | Only an explicit valid `num_ctx` (`0 < num_ctx <= context_length`) is `Authoritative = true`. When `num_ctx` is absent, `context_length` is recorded only as `ModelMaxTokens` (`Authoritative = false`), because Ollama's active `OLLAMA_CONTEXT_LENGTH` default (often 2048–4096) is not exposed. |
| **LM Studio** (`GET /api/v0/models`) | `state`, `loaded_context_length`, `max_context_length` | When `state == "loaded"` and `0 < loaded_context_length <= max_context_length`, `AdmittedSequenceTokens = loaded_context_length` (`Authoritative = true`). Unloaded models clear any cached window and report `Authoritative = false`. |
| **`llama-server`** (`GET /props`, `GET /slots`) | `total_slots`, `default_generation_settings.n_ctx` / `n_ctx`, per-slot `n_ctx` | When `total_slots == 1`, `n_ctx` is `Authoritative = true`. When `total_slots > 1` (for example a 256K server with 2 slots), `llmtui` **never** assumes 256K per sequence and **never** divides `256K / 2 = 128K`: unless `GET /slots` explicitly reports a positive `n_ctx` for every slot (in which case the minimum slot `n_ctx` is used as the guaranteed floor), `Authoritative` remains `false` and diagnostics instruct setting `context.max_context_tokens`. |
| **vLLM / TGI** (`GET /v1/models`) | `max_model_len`, optional `max_context_length` | Positive `max_model_len` (consistent with `max_context_length` when present) is `Authoritative = true`. |
| **Generic OpenAI-compatible** (`GET /v1/models`) | Model IDs only | `Authoritative = false`; falls back to `context.max_context_tokens` -> `model profile` -> `8192 fallback estimate`, with uncertainty surfaced in `llmtui doctor`, `/doctor`, and `/context`. |
