#!/bin/sh
# Build llmtui-mlx-worker into a runtime directory (darwin/arm64 only).
#
#   workers/mlx/build.sh OUT_DIR [MLX_LIB_DIR]
#
# OUT_DIR receives:
#   llmtui-mlx-worker
#   lib/ollama/mlx_metal_v4/{libmlx.dylib,libmlxc.dylib,libollama_xgrammar.dylib,mlx.metallib,...}
#   SHA256SUMS
#
# MLX_LIB_DIR must hold MLX libraries built from exactly the MLX, mlx-c and
# compat patches pinned by the Ollama version in go.mod. Phase 1 PoC uses the
# signed Ollama.app 0.40.19 bundle, which matches the v0.40.19 pin. The
# Homebrew mlx-c formula does NOT carry Ollama's ABI-changing patch and must
# not be used. Building the libraries from source is Phase 5 work.
set -eu

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) ;;
*) echo "llmtui-mlx-worker builds only on darwin/arm64" >&2; exit 1 ;;
esac

OUT=${1:?usage: build.sh OUT_DIR [MLX_LIB_DIR]}
LIBS=${2:-/Applications/Ollama.app/Contents/Resources/mlx_metal_v4}
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE"

OLLAMA_VERSION=$(go list -m -f '{{.Version}}' github.com/ollama/ollama)
mkdir -p "$OUT/lib/ollama/mlx_metal_v4"
OUT=$(cd "$OUT" && pwd)

# Upstream stays byte-for-byte what go.sum verifies: vendor it into a
# throwaway copy of this module, add the one shim file to the vendored
# mlxrunner package, and build that copy.
BUILD=$(mktemp -d "${TMPDIR:-/tmp}/llmtui-mlx-build.XXXXXX")
trap 'chmod -R u+w "$BUILD" 2>/dev/null; rm -rf "$BUILD"' EXIT
cp go.mod go.sum "$BUILD/"
cp -R cmd internal "$BUILD/"
(cd "$BUILD" && go mod vendor)
# go mod vendor keeps only Go package files; the cgo packages also need their
# C headers (mlx/include, mlxrunner/xgrammar/native). Replace the vendored
# Ollama tree with the complete go.sum-verified module from the cache.
OLLAMA_DIR=$(go list -m -f '{{.Dir}}' github.com/ollama/ollama)
rm -rf "$BUILD/vendor/github.com/ollama/ollama"
cp -R "$OLLAMA_DIR" "$BUILD/vendor/github.com/ollama/ollama"
chmod -R u+w "$BUILD/vendor/github.com/ollama/ollama"
cp shim/mlxrunner_llmtui.go "$BUILD/vendor/github.com/ollama/ollama/mlxrunner/zz_llmtui_shim.go"

echo "building llmtui-mlx-worker against ollama $OLLAMA_VERSION" >&2
(cd "$BUILD" && CGO_ENABLED=1 \
	CGO_CFLAGS="-O3 -mmacosx-version-min=14.0" \
	CGO_LDFLAGS="-framework Metal -framework Foundation -framework Accelerate -mmacosx-version-min=14.0" \
	go build -mod=vendor -trimpath -tags llmtui_mlx_shim \
	-ldflags "-X main.ollamaVersion=$OLLAMA_VERSION" \
	-o "$OUT/llmtui-mlx-worker" ./cmd/llmtui-mlx-worker)

# Copy (not link) the native payload so its digests describe what will load.
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib libjaccl.dylib; do
	if [ -f "$LIBS/$f" ]; then
		cp -f "$LIBS/$f" "$OUT/lib/ollama/mlx_metal_v4/$f"
	fi
done
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib; do
	[ -f "$OUT/lib/ollama/mlx_metal_v4/$f" ] || { echo "missing $f in $LIBS" >&2; exit 1; }
done
(cd "$OUT" && find . -type f ! -name SHA256SUMS | LC_ALL=C sort | xargs shasum -a 256 >SHA256SUMS)
echo "built $OUT" >&2
