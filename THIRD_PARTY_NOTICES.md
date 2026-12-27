# Third-Party Notices

llmtui's embedded local-inference provider, the macOS setup app and the iOS
app build on the following projects.
These notices apply in addition to the licenses of llmtui's Go module
dependencies (see `go.mod`), each of which retains its own license.

## yzma (github.com/hybridgroup/yzma)

Go bindings used to load and drive llama.cpp at runtime.

License: Apache License 2.0. Copyright The Hybrid Group.
yzma incorporates definitions originating from `dianlight/gollama.cpp`
(MIT License, Copyright (c) 2025 Lucio Tarantino).

Full text: <https://github.com/hybridgroup/yzma/blob/main/LICENSE>

## jinja (github.com/ardanlabs/jinja)

Full Jinja chat-template rendering used when a valid GGUF template is outside
llama.cpp's restricted native renderer.

License: Apache License 2.0. Copyright Ardan Labs.

Full text: <https://github.com/ardanlabs/jinja/blob/main/LICENSE>

## llama.cpp / ggml (github.com/ggml-org/llama.cpp)

The native inference runtime. Self-contained llmtui release archives
redistribute a checksum-pinned, trimmed copy of the official llama.cpp binary
release for that platform under `lib/llmtui/runtime/`. The upstream `LICENSE`
file is included verbatim in every runtime directory. Bare-binary users may
obtain the same verified files with `llmtui runtime install`.

MIT License. Copyright (c) 2023-2026 The ggml authors.

Full text: <https://github.com/ggml-org/llama.cpp/blob/master/LICENSE>

## purego (github.com/ebitengine/purego) and ffi (github.com/jupiterrider/ffi)

Foreign-function-interface layers used by yzma.

purego: Apache License 2.0. Copyright the Ebitengine authors.
ffi: MIT License. Copyright (c) 2024 JupiterRider.

llmtui carries the ffi v0.6.0 source under `third_party/ffi` with one local
behavioral change: libffi symbol initialization is lazy and reports an error
at embedded-provider use instead of panicking during process startup. The
upstream copyright and MIT license files are retained unmodified in that
directory. The ffi module embeds libffi binaries on macOS and Windows.
libffi: MIT/Expat License. Copyright (c) 1996-2025 Anthony Green,
Red Hat, Inc. and others.

Full texts:
<https://github.com/ebitengine/purego/blob/main/LICENSE>
<https://github.com/jupiterrider/ffi/blob/main/LICENSE>
<https://github.com/jupiterrider/ffi/blob/main/assets/libffi/LICENSE>

## LLVM OpenMP runtime (Windows runtime archive only)

The official llama.cpp Windows CPU archive includes
`libomp140.x86_64.dll`, the LLVM/Intel OpenMP runtime required by its CPU
backend. llmtui preserves that upstream binary byte-for-byte and records its
SHA-256 in `internal/runtime/pin.json`.

License: Apache License 2.0 with LLVM exceptions, including the legacy Intel
OpenMP notices reproduced by the canonical license file.

Full text:
<https://github.com/llvm/llvm-project/blob/main/openmp/LICENSE.TXT>

## KaTeX (github.com/KaTeX/KaTeX) — macOS setup and iOS apps only

The macOS setup app (`macos/setup`, `LLMTUIGUI.app`) and the iOS app
(`LLMTUIiOS.app`) each bundle KaTeX's minified script, stylesheet and fonts to
render math in chat answers.

License: MIT License. Copyright (c) 2013-2020 Khan Academy and other
contributors. The full text ships beside the files as
`Rendering/KaTeX/KaTeX-LICENSE.txt` in `macos/setup/LLMTUIGUI` and
`macos/setup/LLMTUIiOS`.

Full text: <https://github.com/KaTeX/KaTeX/blob/main/LICENSE>

## Mermaid (github.com/mermaid-js/mermaid) — macOS setup and iOS apps only

The macOS setup app and the iOS app each bundle `mermaid.min.js` to render
Mermaid diagrams in chat answers.

License: MIT License. Copyright (c) 2014 - 2022 Knut Sveidqvist. The full
text ships beside the file as `Rendering/Mermaid/Mermaid-LICENSE.txt` in
`macos/setup/LLMTUIGUI` and `macos/setup/LLMTUIiOS`.

Full text: <https://github.com/mermaid-js/mermaid/blob/develop/LICENSE>

---

# iOS App Libraries (`macos/setup`, `LLMTUIiOS` only)

These libraries are compiled into the iOS app, to run downloaded models and to
connect to MCP servers. They are not part of the `llmtui` binary, its release archives or the macOS setup
app. Exact revisions are recorded in the Xcode project's `Package.resolved`.

## MLX Swift (github.com/ml-explore/mlx-swift)

Swift API for Apple MLX, `0.33.1`. Its sources include and compile:

- Apple MLX `v0.32.5`: MIT License. Copyright © 2023 Apple Inc.
- Apple MLX-C, commit `663004b70284a9b0dae055bd7e6391224446d7d9`: MIT License.
  Copyright (c) 2023 ml-explore.
- metal-cpp: Apache License 2.0. Copyright © 2023 Apple Inc.
- PocketFFT: BSD-3-Clause License. Copyright (C) 2010-2018 Max-Planck-Society.
- {fmt}: MIT License. Copyright (c) 2012 - present, Victor Zverovich and
  {fmt} contributors.
- JSON for Modern C++: MIT License. Copyright (c) 2013-2022 Niels Lohmann.

License: MIT License. Copyright (c) 2023 ml-explore.

Full texts:
<https://github.com/ml-explore/mlx-swift/blob/0.33.1/LICENSE>
<https://github.com/ml-explore/mlx-swift/blob/0.33.1/ACKNOWLEDGMENTS.md>
<https://github.com/ml-explore/mlx/blob/v0.32.5/LICENSE>
<https://github.com/ml-explore/mlx-c/blob/663004b70284a9b0dae055bd7e6391224446d7d9/LICENSE>
<https://github.com/fmtlib/fmt/blob/main/LICENSE>
<https://github.com/nlohmann/json/blob/develop/LICENSE.MIT>

## MLX Swift LM (github.com/ml-explore/mlx-swift-lm)

Language-model architectures and text generation, pinned at commit
`e1862000dc1abe22317b907bf56ca84e1d23ee01`. Its sources include and compile:

- XGrammar `v0.1.30`: Apache License 2.0 (with `NOTICE`). Copyright (c) 2024
  by XGrammar Contributors.
- DLPack headers, used by XGrammar: Apache License 2.0.
- PicoJSON, used by XGrammar: BSD-2-Clause License. Copyright 2009-2010
  Cybozu Labs, Inc.; Copyright 2011-2014 Kazuho Oku.

License: MIT License. Copyright (c) 2024 ml-explore.

Full texts:
<https://github.com/ml-explore/mlx-swift-lm/blob/e1862000dc1abe22317b907bf56ca84e1d23ee01/LICENSE>
<https://github.com/mlc-ai/xgrammar/blob/v0.1.30/LICENSE>
<https://github.com/mlc-ai/xgrammar/blob/v0.1.30/NOTICE>
<https://github.com/dmlc/dlpack/blob/main/LICENSE>
<https://github.com/mlc-ai/xgrammar/blob/v0.1.30/3rdparty/picojson/picojson.h>

## Hugging Face Swift libraries

Tokenizers and chat templates: swift-transformers `1.4.0`, swift-jinja `2.5.2`
and swift-huggingface `1.0.2`.

License: Apache License 2.0. Copyright 2022 Hugging Face SAS
(swift-transformers, swift-jinja) and 2025 Hugging Face SAS
(swift-huggingface).

Full texts:
<https://github.com/huggingface/swift-transformers/blob/1.4.0/LICENSE>
<https://github.com/huggingface/swift-jinja/blob/2.5.2/LICENSE>
<https://github.com/huggingface/swift-huggingface/blob/1.0.2/LICENSE>

## yyjson (github.com/ibireme/yyjson)

JSON parser used by swift-transformers, `0.13.0`.

License: MIT License. Copyright (c) 2020 YaoYuan.

Full text: <https://github.com/ibireme/yyjson/blob/0.13.0/LICENSE>

## MCP Swift SDK (github.com/modelcontextprotocol/swift-sdk)

Client for remote MCP servers, `0.12.1`.

License: Apache License 2.0 for new contributions, MIT License for earlier ones
that have not been relicensed. Copyright (c) 2024-2025 Model Context Protocol a
Series of LF Projects, LLC.

Full text: <https://github.com/modelcontextprotocol/swift-sdk/blob/0.12.1/LICENSE>

## EventSource (github.com/mattt/eventsource)

Server-sent events, used by the MCP Swift SDK, `1.5.1`.

License: MIT License. Copyright 2025 Mattt.

Full text: <https://github.com/mattt/eventsource/blob/1.5.1/LICENSE.md>

## Apple Swift packages

Used by the libraries above: Swift Crypto `4.5.2`, Swift Collections `1.7.2`,
Swift Numerics `1.1.1`, Swift Log `1.16.1` and Swift System `1.8.1`.

License: Apache License 2.0; Swift Collections, Swift Numerics and Swift System
with the Runtime Library Exception. Swift Crypto: Copyright 2019 The
SwiftCrypto Project, with a `NOTICE`. Swift Log: Copyright 2018, 2019 The
SwiftLog Project, with a `NOTICE`. Swift System: Copyright (c) 2020-2026 Apple
Inc. and the Swift System project authors. Swift Collections: Copyright (c) 2021-2026 Apple
Inc. and the Swift project authors. Swift Numerics: Copyright (c) 2019-2025
Apple Inc. and the Swift Numerics project authors.

Full texts:
<https://github.com/apple/swift-crypto/blob/4.5.2/LICENSE.txt>
<https://github.com/apple/swift-crypto/blob/4.5.2/NOTICE.txt>
<https://github.com/apple/swift-collections/blob/1.7.2/LICENSE.txt>
<https://github.com/apple/swift-numerics/blob/1.1.1/LICENSE.txt>
<https://github.com/apple/swift-log/blob/1.16.1/LICENSE.txt>
<https://github.com/apple/swift-log/blob/1.16.1/NOTICE.txt>
<https://github.com/apple/swift-system/blob/1.8.1/LICENSE.txt>

## Downloadable models

Model weights are not part of this repository or the app. The user downloads
them from Hugging Face. The license of each offered model ships in the app
and can be read there before downloading:

- Ternary Bonsai 2 2B: Apache License 2.0
  (`macos/setup/LLMTUIiOS/OnDevice/Bonsai-LICENSE.txt`, `Bonsai-NOTICE.txt`).
- LFM3 1.7B: LFM Open License v1.0, which does not cover commercial use by
  companies with yearly revenue of 10 million US dollars or more
  (`macos/setup/LLMTUIiOS/OnDevice/LFM-LICENSE.txt`).
- Qwen3.5 2B: Apache License 2.0
  (`macos/setup/LLMTUIiOS/OnDevice/Qwen-LICENSE.txt`, `Qwen-NOTICE.txt`).

The separate `LLMTUIiOSGGUF` comparison target, which is not part of the app,
downloads the official llama.cpp `b13368` XCFramework at build time. Its
license is listed under llama.cpp above.

---

# Optional Experimental MLX Worker (`workers/mlx`, Apple Silicon only)

The optional `llmtui-mlx-worker` binary lives in a separate Go module
(`workers/mlx`) and is not compiled into or bundled with standard `llmtui`
release archives. When built locally (or if ever redistributed as a standalone
MLX runtime bundle), it incorporates the following pinned upstream components.
Verbatim license and Apache-2.0 `NOTICE` texts from the exact pinned revisions
are retained in `licenses/mlx/` and staged into each runtime directory by
`workers/mlx/build-mlx-libs.sh` and `workers/mlx/build.sh`.

## Ollama (github.com/ollama/ollama)

Go MLX runner, model architectures, tokenizers, renderers, parsers, and MLX-C
CGO bindings used inside `llmtui-mlx-worker` (pinned at `v0.40.22`, commit
`e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694`). `llmtui` applies one narrow
build-time compatibility patch (`workers/mlx/patches/ollama-v0.40.22-restrict-mlx-roots.patch`)
confining dynamic library discovery to `<exe_dir>/lib/ollama`, plus one
additive shim file (`workers/mlx/shim/mlxrunner_llmtui.go`).

License: MIT License. Copyright (c) Ollama.
Local copy: `licenses/mlx/OLLAMA_LICENSE`
Full text: <https://github.com/ollama/ollama/blob/v0.40.22/LICENSE>

## Apple MLX (github.com/ml-explore/mlx)

Native C++ / Metal tensor computation runtime (`libmlx.dylib`, `mlx.metallib`),
pinned at commit `14e9a565077f0bcff9537c942ad8e83914a33eb4`.

License: MIT License. Copyright © 2023 Apple Inc.
Local copy: `licenses/mlx/MLX_LICENSE`
Full text: <https://github.com/ml-explore/mlx/blob/14e9a565077f0bcff9537c942ad8e83914a33eb4/LICENSE>

## Apple MLX-C (github.com/ml-explore/mlx-c)

C API bindings for Apple MLX (`libmlxc.dylib`), pinned at commit
`3a6834635226a4c3d72135ade8a5cbc8fd2cfd76` with Ollama's two ABI compatibility
patches (`0001-mlx-c-gated-delta-update-state-at.patch` and
`0002-mlx-c-quantized-matmul-global-scale.patch`).

License: MIT License. Copyright (c) 2023 ml-explore.
Local copy: `licenses/mlx/MLX_C_LICENSE`
Full text: <https://github.com/ml-explore/mlx-c/blob/3a6834635226a4c3d72135ade8a5cbc8fd2cfd76/LICENSE>

## MLC-AI XGrammar (github.com/mlc-ai/xgrammar)

Structured-generation grammar engine built into `libollama_xgrammar.dylib`,
pinned at `v0.2.7`.

License: Apache License 2.0 (with `NOTICE`). Copyright (c) 2024 by XGrammar
Contributors.
Local copies: `licenses/mlx/XGRAMMAR_LICENSE`, `licenses/mlx/XGRAMMAR_NOTICE`
Full texts:
<https://github.com/mlc-ai/xgrammar/blob/v0.2.7/LICENSE>
<https://github.com/mlc-ai/xgrammar/blob/v0.2.7/NOTICE>

## DLPack (github.com/dmlc/dlpack)

In-memory tensor structure headers used by XGrammar `v0.2.7` (pinned at
submodule commit `bbd2f4d32427e548797929af08cfe2a9cbb3cf12`).

License: Apache License 2.0.
Local copy: `licenses/mlx/DLPACK_LICENSE`
Full text: <https://github.com/dmlc/dlpack/blob/bbd2f4d32427e548797929af08cfe2a9cbb3cf12/LICENSE>

## PicoJSON (github.com/kazuho/picojson)

Header-only JSON parser vendored in XGrammar `v0.2.7`
(`3rdparty/picojson/picojson.h`).

License: BSD-2-Clause License. Copyright 2009-2010 Cybozu Labs, Inc.;
Copyright 2011-2014 Kazuho Oku.
Local copy: `licenses/mlx/PICOJSON_LICENSE`
Full text: <https://github.com/mlc-ai/xgrammar/blob/v0.2.7/3rdparty/picojson/picojson.h>
