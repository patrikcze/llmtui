# MLX Audit Remediation Record

**Branch:** `feat/mlx-runtime-feasibility` (draft PR `#246`)  
**Audited revision:** `966512d2cd653631dc9a2eb9503c2311751d1acc`  
**Production baseline:** `0b94049` (`v1.0.61`)  
**Hardware:** Apple Silicon MacBook Air M5, 32 GiB unified memory, macOS 27.2.1 (`darwin/arm64`)  
**Date:** 2026-12-15

This document records the remediation of findings `F-01` through `F-10` from the independent audit ([mlx-native-implementation-audit.md](mlx-native-implementation-audit.md)), following **Recommendation B — Retain the architecture with targeted improvements**.

---

## 1. Verified Pinned Upstream Revisions (Unchanged)

| Component | Pinned revision | Verified source |
|---|---|---|
| Ollama | `v0.40.22` (`e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694`) | `workers/mlx/go.mod`, `workers/mlx/build-mlx-libs.sh` |
| Apple MLX | `14e9a565077f0bcff9537c942ad8e83914a33eb4` (`0.32.5-87-g14e9a56`) | Ollama `MLX_VERSION`, native `probe` |
| Apple MLX-C | `3a6834635226a4c3d72135ade8a5cbc8fd2cfd76` (+ 2 Ollama ABI patches) | Ollama `MLX_C_VERSION` |
| MLC-AI XGrammar | `v0.2.7` | Ollama `cmake/mlx/CMakeLists.txt` |
| LLMTUI F-03 patch | `ffff08d18a61a6c2949d1a44fda37e3814478f1883ca8af1a23f613ceec7076f` | `workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch` |

No upstream pins were changed. Root `go.mod` and `go.sum` remain byte-identical to baseline `0b94049`.

---

## 2. Findings Closure Matrix

| ID | Priority | Summary | Implementation status | Test status | Remaining blocker |
|---|---|---|---|---|---|
| F-04 | P1 | Serialize worker protocol writes (`protoOut`) | **Implemented** (`workers/mlx/internal/proto/writer.go`, wired into `main.go`) | **Unit + race + native verified** (`go test -race ./internal/proto/...`, native v3 suite) | None (**Closed**) |
| F-03 | P1 | Restrict native dynamic library loading pre-`dlopen` | **Implemented** (`ollama-v0.40.22-restrict-mlx-roots.patch` + `internal/libguard` post-`dlopen` defense in depth) | **Unit + race + hardware negative test verified** (parent-dir fallback refused pre-`dlopen`) | None (**Closed**) |
| F-02 | P1 | Build variants (`auto`/`metal_v3`/`metal_v4`) & effective min macOS | **Implemented** (`build-mlx-libs.sh`, `build.sh`, `RUNTIME_META.json`, `vtool` measurement) | **Shell syntax + unit tests + temp `build.sh` verified** (`metal_v4`, `effective_min_macos: 26.2`) | **Blocked by approval & hardware:** end-to-end `build-mlx-libs.sh` compile (~20 min) requires owner approval; `metal_v3` macOS 14 runtime requires macOS 14–26.1 hardware |
| F-01 | P1 | Dependency licenses and Apache-2.0 NOTICE staging | **Partially implemented** (`build-mlx-libs.sh` & `build.sh` stage and validate all 7 mandatory files; `licenses_complete` tracked in `RUNTIME_META.json`) | **Unit-tested** (`libguard.ValidateStagedLicenses` + `build.sh` check) | **Blocked by approval:** running `build-mlx-libs.sh` to populate `$LIBS/licenses/` and updating repo-level `THIRD_PARTY_NOTICES.md` / `licenses/` require owner approval |
| F-05 | P1 (dist) | Runtime trust classification & future trust anchor | **Experimental part implemented** (`RuntimeTrustClass`, `VerifyRuntimeDetail`, ADR 0020 `pin_mlx.json` design) | **Unit + CLI/TUI `doctor`/`mlx status` + native verified** | **Open for prebuilt distribution:** compiled-in `pin_mlx.json`, `llmtui runtime install --engine mlx`, and Apple Developer ID signing/notarization await owner approval |
| F-06 | P2 | Memory pressure hysteresis, `clear_cache`, qualified `SIGKILL` | **Implemented** (`ClearCache` shim + `clear_cache` op, 60s OS-pressure recycle cooldown with self-critical override, separated explicit OOM vs `SIGKILL`) | **Unit + race + native `clear_cache` verified** | None (**Closed**) |
| F-07 | P2 | Implement `GenRequest.Isolated` semantics | **Implemented** (`CompleteIsolated` ephemeral `Runner` sharing read-only model/tokenizer/thread, protocol v3, loud refusal on v2) | **Unit + race + native hardware verified** (4-step Qwen3-4B sequence: isolated `cached=0`, Conversation A turn 3 reused `58/74` tokens) | None (**Closed**) |
| F-08 | P2 | Model-specific native tool capability verification | **Implemented** (`verifiedToolProfiles` keyed by `{Architecture, Renderer, Parser, Thinking, OllamaVersion}`, sidecar stores `OllamaVersion` & `ProtocolVersion`) | **Unit + race + native Qwen3-4B verified** | Thinking-model reasoning verification remains pending owner approval to download a small uniform Qwen3 thinking model (Phase F) |
| F-09 | P2 | Semantic allocator-cache labeling & explicit Metal confirmation | **Implemented** (`allocator cache` label, `LLMTUIOpen` asserts `mlx.MetalIsAvailable()`, `ready` includes `gpu`/`metal`/`device`/`variant`/`patch_sha256`, `doctor` lightweight) | **Unit + CLI/TUI `doctor` + native v3 verified** (`MetalActive: true`, `Device: "metal"`) | None (**Closed**) |
| F-10 | P3 | Quantization normalization, safe `llmtui mlx prune`, `CLAUDE.md` | **Code implemented** (multi-block `NormalizeAffineMode` with conflict rejection; `flock`-locked fail-closed `PruneStore` + `llmtui mlx prune` supporting `manifests-v2` blob symlinks) | **Unit + race + native `mlx import` & `mlx prune` verified** (`407` referenced blobs, `0` unreferenced) | **Blocked by approval:** `CLAUDE.md` package count update (`46` -> `47`) requires owner approval |

---

## 3. Worker Protocol Compatibility & Upgrade / Rollback

- **Protocol version:** Bumped from `2` to `3` (`workers/mlx/cmd/llmtui-mlx-worker/main.go`, `mlxrt.ProtocolVersion = 3`, `mlxrt.MinProtocolVersion = 2`).
- **v3 additions:**
  - `ready` event adds `gpu` (bool), `metal` (bool), `device` (`"metal"`), `variant` (`"metal_v3"`/`"metal_v4"`), and `patch_sha256`. `mlxrt` refuses v3 workers where `metal != true`.
  - `generate` request adds `isolated: true`, routed to `session.CompleteIsolated`.
  - New `op: "clear_cache"` request returning `event: "cache_cleared"` with refreshed `memory` counters.
  - `imported` event adds `ollama` and `variant` fields; `Sidecar` records `ollama_version` and `protocol_version`.
- **Backward compatibility with v2 workers:** Existing v2 runtimes still pass `MinProtocolVersion` for non-isolated turns, emit a deprecation/legacy note, and **explicitly refuse** `GenRequest.Isolated == true` with an actionable upgrade error (`requires worker protocol 3`).
- **Upgrade procedure:**
  1. Rebuild worker: `(cd workers/mlx && ./build.sh ~/.local/share/llmtui/mlx/runtime ~/.local/share/llmtui/mlx/libs)`.
  2. Re-import models (`llmtui mlx import <dir> --renderer ...`) — required because worker `SHA256SUMS` changed (sidecars are intentionally tied to worker digest).
  3. Optionally reclaim orphaned blobs from prior imports: `llmtui mlx prune` (dry-run), then `llmtui mlx prune --apply`.
- **Rollback procedure:** Restore the previous runtime directory (with its matching `SHA256SUMS`) and checkout the prior commit; existing untouched source checkpoints remain valid.

---

## 4. Phase F — Staged Model Verification Plan (Approval-Gated)

Only `mlx-community/Qwen3-4B-Instruct-2507-4bit` (`50d427756c6b1b2fe0c0a10f67fbda1fc8e82c1b`, `Qwen3ForCausalLM`, uniform 4-bit affine, non-thinking) is verified on hardware today.

### Stage 1 — Small Uniform Thinking Model (Recommended Next)

| Candidate | Architecture | Quantization | License | Est. Download | Est. Imported Store | Total Disk |
|---|---|---|---|---:|---:|---:|
| `Qwen/Qwen3-0.6B-MLX-4bit` *(recommended smallest)* | `Qwen3ForCausalLM` | Uniform 4-bit affine (`group_size: 64`, `mode: affine`) | Apache-2.0 | ~0.4–0.5 GB | ~0.4–0.5 GB | ~1.0 GB |
| `Qwen/Qwen3-1.7B-MLX-4bit` *(higher reasoning quality)* | `Qwen3ForCausalLM` | Uniform 4-bit affine (`group_size: 64`, `mode: affine`) | Apache-2.0 | ~1.0–1.1 GB | ~1.0–1.1 GB | ~2.2 GB |

*Pre-download check required upon approval:* verify exact HF commit SHA, confirm zero per-tensor quantization overrides in `config.json`, confirm tokenizer/chat template thinking tags (`<think>...</think>`), and confirm Ollama `qwen3` parser reasoning extraction.

**Validation checklist (Stage 1):**
1. Reasoning deltas (`EventReasoning`) vs final-answer separation (`EventDelta`).
2. Thinking enabled vs thinking disabled (`Think: false` where supported).
3. Reasoning truncation (`max_tokens` hit inside `<think>`).
4. Cancellation mid-reasoning + subsequent turn recovery.
5. Native tool calls with thinking enabled vs fenced fallback; confirm `verifiedToolProfiles` does **not** grant native tools automatically until explicitly verified and added with `Thinking: true`.
6. Truthful capability reporting (`ReasoningEvents`).

### Stage 2 — Additional Non-Qwen3 Model Family

- Candidate for inspection before download: `mlx-community/Llama-3.2-1B-Instruct-4bit` (~0.7 GB, `LlamaForCausalLM`, Llama 3.2 Community License — inspect `config.json` for uniform quantization & Ollama `llama3` renderer/parser match before approval) or a small uniform Apache-2.0 checkpoint (`mlx-community/gemma-3-1b-it-4bit` only if uniform quantization is confirmed in `config.json`).

### Stage 3 — Practical Agent Model

- Only after Stages 1–2 pass, evaluate a uniform 7B–8B checkpoint (~4–5 GB weights, < 8 GB peak on 32 GiB M5). Do **not** start with 27B–35B models.

---

## 5. Controlled MLX vs GGUF Benchmark Methodology (Approval-Gated)

No speed claim is made until controlled measurements exist.

### Pairing
- **MLX:** `mlx-community/Qwen3-4B-Instruct-2507-4bit` (4-bit affine, `group_size: 64`, already local — 2.1 GB).
- **GGUF:** `Qwen3-4B-Instruct-2507` `Q4_K_M` (~2.5 GB download, **requires owner approval**).
- *Methodological caveat:* MLX 4-bit affine (`g=64`) and GGUF `Q4_K_M` are comparable 4-bit class quantizations (~4.5–4.8 bpw effective) but are not bit-equivalent or perplexity-identical.

### Metrics & Controls
- **Controls:** Fixed prompt corpus, `temperature: 0`, `seed: 42`, fixed `max_tokens: 256`, identical system prompt, quiet machine (no concurrent builds/apps), 30 s cooldown gap between runs for passive cooling on MacBook Air M5.
- **Context ladder:** `1024`, `8192`, `32768` (plus `65536` only if peak unified memory stays `< 20 GiB` with normal OS VM pressure).
- **Measurements (3 warm + 1 cold run per cell; report raw values, median, min/max):**
  1. Cold model load time (ms) and warm model load time (ms).
  2. Time to first token (TTFT, ms).
  3. Prompt prefill throughput (tokens/s) and decode throughput (tokens/s).
  4. Prompt, cached-prompt, and completion token counts.
  5. Peak RSS and native allocator active/peak/cache bytes.
  6. Mid-stream cancellation latency (ms) and post-cancel recovery.
  7. Sustained 3-turn throughput delta (thermal throttling check on passively cooled M5).

---

## 6. Pending Protected Repository Notices (`F-01` & `F-10`)

The following repository files are ask-first under `CLAUDE.md` and were **not** modified:
1. **`CLAUDE.md`:** Update package count from `46` to `47` (verified via `go list ./... | wc -l` = `47`, or drop the hardcoded count so it does not drift).
2. **`THIRD_PARTY_NOTICES.md` & `licenses/`:** Add entries and texts for Ollama (MIT), Apple MLX (MIT), Apple MLX-C (MIT), MLC-AI XGrammar (Apache-2.0 + `NOTICE`), DLPack (Apache-2.0), and PicoJSON (BSD-2-Clause) before any redistribution of MLX runtime artifacts.
