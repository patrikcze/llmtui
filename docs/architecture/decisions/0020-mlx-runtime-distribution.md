# ADR 0020: MLX Runtime Distribution, Integrity Trust Anchor, and macOS Signing

**Status:** Proposed (experimental user-built model retained; prebuilt distribution pending owner approval)  
**Date:** 2026-12-15  
**Supersedes / extends:** [ADR 0019](0019-mlx-embedded-engine.md)  
**Context:** Audit findings F-01, F-02, F-05, and remediation phases D (§18–§19).

---

## 1. Decision

1. **Retain the independent user-built MLX worker for the experimental phase.**  
   `llmtui` release archives will **not** bundle ~245 MB of MLX native libraries (`libmlx.dylib`, `libmlxc.dylib`, `libollama_xgrammar.dylib`, `libjaccl.dylib`, `mlx.metallib`). Non-MLX users pay zero download, storage, CGO, or dependency cost.
2. **Preserve full runtime isolation.**  
   The worker stays in its own Go module (`workers/mlx`), installs into its own directory (`~/.local/share/llmtui/mlx/runtime`), remains strictly opt-in (`engine: mlx`), and requires no installed Ollama binary, no Ollama daemon, no Python, no Swift, and no external server.
3. **Target opt-in managed distribution as the long-term path (not yet implemented):**  
   When the owner approves prebuilt distribution, `llmtui` will add an explicit opt-in command:
   ```bash
   llmtui runtime install --engine mlx
   ```
   backed by a compiled-in trust anchor (`internal/provider/embedded/mlxrt/pin_mlx.json`, separate from `internal/runtime/pin.json`) mirroring the established `llama.cpp` verification architecture without modifying `internal/runtime/`.

---

## 2. Trust Classification Model

`mlxrt.VerifyRuntimeDetail` explicitly distinguishes two trust levels rather than presenting local checksums as publisher provenance:

| Trust class | Label reported in CLI/TUI `doctor` and `mlx status` | What it guarantees | What it does NOT guarantee |
|---|---|---|---|
| `local_user_built` (current) | `local user-built runtime (local checksums verified; publisher provenance not independently established)` | Local integrity against accidental corruption, unexpected symlinks, unlisted files, or drift since `build.sh` ran (`SHA256SUMS`) | Publisher identity — anyone with write access to the runtime directory can replace both binaries and `SHA256SUMS` together |
| `official_pinned` (future) | `official LLMTUI-managed runtime (archive and native digests verified against compiled-in pin)` | Archive SHA-256 + every worker/dylib/metallib/license digest matched against compiled-in `pin_mlx.json` embedded in `llmtui` | Still relies on the authenticity of the `llmtui` binary itself and macOS signing/notarization |

---

## 3. Proposed `pin_mlx.json` Schema (Future, Approval-Gated)

No fabricated digests or downloader code are included in the experimental branch. When official prebuilt artifacts are produced from pinned sources in CI, `pin_mlx.json` should record:

```json
{
  "schema_version": 1,
  "engine": "mlx",
  "runtime_version": "mlx-v0.40.22-r1",
  "protocol_version": 3,
  "upstream": {
    "ollama_version": "v0.40.22",
    "ollama_commit": "e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694",
    "mlx_commit": "14e9a565077f0bcff9537c942ad8e83914a33eb4",
    "mlx_c_commit": "3a6834635226a4c3d72135ade8a5cbc8fd2cfd76",
    "xgrammar_version": "v0.2.7",
    "llmtui_patch_sha256": "ffff08d18a61a6c2949d1a44fda37e3814478f1883ca8af1a23f613ceec7076f"
  },
  "artifacts": [
    {
      "goos": "darwin",
      "goarch": "arm64",
      "variant": "metal_v3",
      "effective_min_macos": "14.0",
      "archive_url": "<release asset URL>",
      "archive_sha256": "<64-hex>",
      "team_id": "<Apple Developer Team ID>",
      "files": {
        "llmtui-mlx-worker": "<64-hex>",
        "lib/ollama/mlx_metal_v3/libmlx.dylib": "<64-hex>",
        "lib/ollama/mlx_metal_v3/libmlxc.dylib": "<64-hex>",
        "lib/ollama/mlx_metal_v3/libollama_xgrammar.dylib": "<64-hex>",
        "lib/ollama/mlx_metal_v3/mlx.metallib": "<64-hex>",
        "licenses/OLLAMA_LICENSE": "<64-hex>",
        "licenses/MLX_LICENSE": "<64-hex>",
        "licenses/MLX_C_LICENSE": "<64-hex>",
        "licenses/XGRAMMAR_LICENSE": "<64-hex>",
        "licenses/XGRAMMAR_NOTICE": "<64-hex>",
        "licenses/DLPACK_LICENSE": "<64-hex>",
        "licenses/PICOJSON_LICENSE": "<64-hex>"
      }
    }
  ]
}
```

Key design rules:
- `llmtui runtime install --engine mlx` must be strictly opt-in (never triggered automatically during startup, `doctor`, or `chat`).
- Reuse traversal-safe archive extraction (`0o700` install dir, atomic rename staging, reject symlinks/path traversal, rollback on failed verification).
- Never modify `internal/runtime/pin.json` or llama.cpp runtime resolution.
- Support both `metal_v3` (macOS 14.0+ target, once validated on macOS 14–26.1) and `metal_v4` (macOS 26.2+ target) as separate archives so users never download both ~245 MB payloads.

---

## 4. macOS Code Signing, Hardened Runtime, and Notarization Analysis

Current locally built artifacts are **ad-hoc linker-signed** (`TeamIdentifier=not set`, not notarized). Ad-hoc signatures work on the local build machine only; they are **not** equivalent to Developer ID signing or notarization and will be blocked by Gatekeeper when downloaded from the internet (`com.apple.quarantine`).

Shipping a standalone prebuilt macOS MLX runtime requires:

1. **Signing identity:** An Apple Developer account with a **Developer ID Application** certificate (`TeamIdentifier` set).
2. **Sign bottom-up (inside-out):**
   - Sign every dynamic library first (`libmlx.dylib`, `libmlxc.dylib`, `libollama_xgrammar.dylib`, and `libjaccl.dylib` if present) with `--options runtime --timestamp`.
   - `mlx.metallib` is a Metal shader library data resource (not a Mach-O executable); it is integrity-covered by `SHA256SUMS` / `pin_mlx.json` (and bundle seal if packaged as a `.bundle`/`.app`).
   - Sign `llmtui-mlx-worker` last with `--options runtime --timestamp`.
3. **Hardened Runtime & Library Validation compatibility:**
   - `llmtui-mlx-worker` dynamically loads `libmlxc.dylib` and `libollama_xgrammar.dylib` via `dlopen` from `<exe_dir>/lib/ollama/mlx_<variant>/`, and `libmlxc.dylib` references `@rpath/libmlx.dylib` (resolved via `@loader_path`).
   - Because all shipped `.dylib` files and `llmtui-mlx-worker` will be signed with the **same Developer ID Team ID**, macOS Hardened Runtime **Library Validation succeeds WITHOUT** adding `com.apple.security.cs.disable-library-validation`!
   - Do **not** enable `disable-library-validation`, `allow-dyld-environment-variables`, or recommend disabling Gatekeeper/SIP. Retaining strict library validation reinforces F-03 at the OS level: even if an attacker swapped a dylib signed by a different team, dyld would reject it.
   - Verify whether Go runtime / Metal JIT shader compilation requires `com.apple.security.cs.allow-jit` under Hardened Runtime during real notarized testing; add no entitlements unless empirically required.
4. **Notarization:**
   - Package the signed worker + `lib/ollama/mlx_<variant>/` + `licenses/` + `RUNTIME_META.json` + `SHA256SUMS` into a `.zip` (or `.tar.gz` after notarizing a `.zip` staging copy), submit via `xcrun notarytool submit --wait`, and verify Gatekeeper acceptance on a clean quarantined download (`spctl -a -vvv`).
   - Because standalone CLI binaries / `.tar.gz` archives cannot carry a stapled ticket directly, either distribute as a signed `.pkg`/`.dmg` or rely on online Gatekeeper ticket lookup (standard for Developer ID notarized CLI tools).
5. **Effective OS compatibility:**
   - Every artifact must report `effective_min_macos = max(minos(worker), minos(all dylibs))` measured via `vtool -show-build`.
   - `metal_v4` artifacts (`minos 26.2`) cannot run on macOS 14–26.1. `metal_v3` artifacts targeting macOS 14.0 must be tested on actual macOS 14/15 hardware before claiming macOS 14 support.

**Prerequisite status:** Actual signing and notarization remain **pending owner approval** and an Apple Developer ID signing identity.

---

## 5. Consequences

- **Positive:** Zero bloat or risk for non-MLX users; clear path to publisher-authenticated installation; strict Hardened Runtime library validation complements F-03.
- **Negative:** Experimental users currently need Go + Xcode Metal Toolchain + CMake to build `workers/mlx` locally.
- **Neutral:** `internal/runtime/` and existing llama.cpp releases remain untouched.
