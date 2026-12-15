# How LLMTUI's MLX Runtime Works (Plain-English Guide)

This is a short, non-technical explanation of what happens under the hood when LLMTUI runs an MLX model on Apple Silicon, where each piece comes from, and why it is built this way.

---

## 1. What happens when you send a prompt to an MLX model

When you configure a provider with `engine: mlx` and send a message in LLMTUI:

1. **LLMTUI stays in charge.** The `llmtui` app you run in your terminal builds the conversation history, checks your tool permissions, and decides what to ask the model.
2. **LLMTUI starts a private helper program (`llmtui-mlx-worker`).** It only launches this helper the first time you actually send a message to an MLX model—never when you start LLMTUI with another provider, and never when you run `llmtui doctor`.
3. **They talk over a private pipe.** LLMTUI sends your request to the helper over standard input/output (just text lines through an operating-system pipe). There is **no web server** and **no open network port**.
4. **The helper loads your model onto your Mac's GPU.** It reads the model weights from LLMTUI's private store (`~/.local/share/llmtui/mlx/store`) and hands the heavy math to Apple's MLX library, which runs directly on your Apple Silicon GPU using Apple Metal.
5. **Tokens stream back live.** As the GPU produces each piece of text (or a structured tool request), the helper sends it back over the pipe and LLMTUI displays it immediately.
6. **Tools still run in LLMTUI, not the helper.** If the model asks to read a file or run a command, the helper only reports the request as data. LLMTUI still asks for your approval and runs every safety check itself.
7. **Clean shutdown.** When you quit LLMTUI or switch to another provider, LLMTUI closes the pipe and the helper shuts down cleanly, freeing all GPU memory.

---

## 2. Where every piece comes from

Think of the MLX engine as **four clearly separated layers**:

| Layer | Built by | Written in | What it does |
|---|---|---|---|
| **LLMTUI app & helper shell** | LLMTUI (this project) | Go | Terminal UI, `/agent` loop, tool safety, worker supervision, integrity checks, memory-pressure guard |
| **Model logic & chat plumbing** | Ollama (`v0.40.22`, MIT license) | Go | Knows how Qwen, Gemma, Llama, etc. wire their neural network layers together, tokenize text, cache prompts, and parse tool calls |
| **Apple MLX math engine** | Apple (`ml-explore/mlx` & `mlx-c`, MIT license) | C / C++ / Metal | Turns tensor operations into GPU instructions and executes them on Apple Silicon |
| **macOS GPU drivers** | Apple (built into macOS) | macOS native | Runs compiled Metal shaders on the Apple Silicon GPU in unified memory |

### What is in Go vs. native machine code?

- **LLMTUI itself is pure Go for MLX.** Adding `engine: mlx` did not add a single C, C++, Ollama, or MLX dependency to the main `llmtui` binary.
- **The helper (`llmtui-mlx-worker`) is mostly Go**, which orchestrates the model step by step, plus a small bridge that calls into native compiled C/C++ libraries (`libmlxc.dylib` and `libmlx.dylib`) and precompiled GPU programs (`mlx.metallib`).
- **Why native libraries are required:** Apple's MLX framework and Metal GPU kernels are written in C++ and Apple's Metal Shading Language. Go cannot directly compile Metal GPU shaders, so any Go program that uses real Apple MLX must call into Apple's compiled MLX libraries—just as LLMTUI's existing `llama.cpp` engine calls into compiled `llama.cpp` libraries.

---

## 3. Do you need Ollama, Python, or Swift installed?

- **Do you need Ollama installed?** **No.**
- **Do you need an Ollama server running?** **No.**
- **Does LLMTUI talk to Ollama's API or touch `~/.ollama`?** **No.**
- **Do you need Python or Swift installed?** **No.**

**Then why does Ollama's name appear in the build?**  
Because Ollama published its open-source Go code for running MLX models under the permissive MIT license. Rather than spending months rewriting dozens of neural network architectures, tokenizers, and KV caches from scratch in Go, the LLMTUI worker compiles Ollama's open-source MLX Go packages directly into LLMTUI's own standalone helper executable—leaving out Ollama's server, app, and HTTP API.

One important nuance: Ollama adds two small compatibility patches to Apple's `mlx-c` library and loads a small C++ grammar helper (`libollama_xgrammar.dylib`). Because of those patches, the helper must be paired with libraries built from the exact pinned sources (not Homebrew's `mlx-c` or a mismatched Ollama version).

---

## 4. Why a separate worker process exists

Running MLX inside a separate LLMTUI-managed helper process (rather than inside the main `llmtui` process) is a deliberate safety and engineering choice:

- **Crash isolation:** If a GPU driver aborts or a huge model runs out of unified memory, only the helper exits. Your terminal UI, chat history, and `/agent` state survive intact, and LLMTUI tells you what happened.
- **Zero cost for everyone else:** Users on Linux, Windows, Intel Macs, or anyone using `llama.cpp` / Ollama / LM Studio never load MLX, never touch Metal, and pay zero startup cost.
- **Clean memory release:** Under critical Mac memory pressure, LLMTUI can simply stop the helper after a turn to hand all GPU memory immediately back to macOS, and restart it automatically on your next message.
- **No meaningful speed penalty:** Sending tokens across a local pipe takes microseconds, whereas generating each token on the GPU takes tens of milliseconds.

---

## 5. Is inference actually performed by Apple MLX on the GPU?

**Yes—independently verified.** During our audit of a live isolated run on your Apple M5 Mac:

- The helper opened Apple's compiled `mlx.metallib` GPU kernel library (218 MB) and mapped Apple's M5 Metal GPU driver (`AGXMetalG17G`) directly.
- Zero network sockets were opened, zero Ollama executables were in `PATH`, and zero files were created in `$HOME`.
- Model weights were loaded as native 4-bit MLX tensors (~2.14 GB in unified memory), with **no GGUF conversion** anywhere in the path.
- One trade-off to know about: `llmtui mlx import` copies the checkpoint's SafeTensors weights into LLMTUI's private store in per-tensor pieces (~1× the model's disk size). Your original download folder is never modified.

---

## 6. Is this architecture appropriate?

**Yes.** The overall design—a pure-Go LLMTUI app supervising its own isolated native MLX worker backed by Apple's MLX/Metal runtime—is the right engineering trade-off. It gives you real, local, Ollama-free Apple Silicon MLX inference without putting your existing `llama.cpp`, GGUF, remote providers, or tool safety at risk.

It is rightfully still marked **experimental** today. Following the audit remediation (2026-12-15), the core runtime safety items are now implemented and verified on Apple Silicon:

- **Hardened helper boundaries:** Protocol writes are lock-serialized, dynamic library loading is restricted before `dlopen` to the helper's own verified folder, Metal GPU use is explicitly confirmed on startup, isolated verifier requests preserve the main conversation's prompt cache, memory pressure reclaims allocator buffers with restart hysteresis, `llmtui mlx prune` safely inspects and cleans orphaned store blobs, and local builds are honestly labeled as user-built runtimes rather than publisher-signed downloads.

What still keeps it experimental before a broader or prebuilt release:

1. **End-to-end library build & broader macOS testing:** `build-mlx-libs.sh` now supports both `metal_v3` (macOS 14.0+ target) and `metal_v4` (macOS 26.2+ target) and stages all upstream license/NOTICE files, but running the full ~20-minute compile end-to-end awaits approval, and macOS 14–26.1 compatibility can only be confirmed on older macOS hardware.
2. **Prebuilt distribution & Apple signing (if ever shipped prebuilt):** Updating repository-wide `THIRD_PARTY_NOTICES.md`, adding compiled-in `pin_mlx.json` digests (`llmtui runtime install --engine mlx`), and Developer ID signing/notarization remain approval-gated (see [ADR 0020](decisions/0020-mlx-runtime-distribution.md)).
3. **More model coverage & benchmarks:** Verify a small thinking model (for reasoning separation), verify a second model family beyond Qwen3-4B Instruct, and run a controlled speed comparison against GGUF.
