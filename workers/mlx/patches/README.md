# Compatibility patches for `llmtui-mlx-worker`

These patches are applied by `workers/mlx/build.sh` ONLY to the throwaway
vendored copy of `github.com/ollama/ollama` inside a temporary build directory.
They never modify Go's module cache (`GOMODCACHE`) or commit upstream source
files into this repository.

## `ollama-v0.40.22-restrict-mlx-roots.patch`

- **Upstream module:** `github.com/ollama/ollama`
- **Pinned revision:** `v0.40.22` (`e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694`)
- **Files modified:** `mlx/dynamic.go`
- **Reason (Audit F-03):** Upstream `package mlx` runs `init()` at process
  startup and searches `exe_dir/../lib/ollama`, `exe_dir`, CWD-relative
  `build/` directories, and ancestor `go.mod` `build/` and `dist/` trees if
  the colocated `libmlxc.dylib` fails to `dlopen`. It also accepts
  `OLLAMA_LLM_LIBRARY` overrides. That allows an unverified library outside
  `llmtui`'s `SHA256SUMS`-verified runtime directory to be loaded before
  `main()` runs. Because `mlxrunner/grammar.go` loads `libollama_xgrammar.dylib`
  from `filepath.Dir(mlx.LoadedLibraryPath())`, confining `mlx/dynamic.go` also
  confines XGrammar pre-`dlopen`.
- **Expected behavior:** `libOllamaRoots()` returns strictly
  `filepath.Join(exeDir, "lib", "ollama")`, `OLLAMA_LLM_LIBRARY` is ignored,
  and `findMLXLibrary` searches only verified `mlx_*` variant subdirectories
  under that root. macOS system frameworks (`Metal`, `Foundation`, etc.) and
  `@loader_path` sibling resolution remain unchanged.
- **Upstream compatibility assumptions:** Relies on `libOllamaRoots`, `init`, and
  `findMLXLibrary` signatures in Ollama `v0.40.22` `mlx/dynamic.go`. `build.sh`
  applies the patch with strict `patch -p1 --fuzz=0`, so any upstream drift
  fails the build loudly rather than silently misapplying.
- **Removal condition:** Remove if upstream Ollama exposes a build-time or
  pre-init mechanism to disable parent/CWD/dev search roots and env overrides.
