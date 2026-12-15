#!/bin/sh
# Build the MLX native libraries that llmtui-mlx-worker loads, from the exact
# sources pinned by the Ollama version in go.mod (darwin/arm64 only).
#
#   workers/mlx/build-mlx-libs.sh OUT_LIB_DIR
#
# It clones github.com/ollama/ollama at that tag, checks the tag resolves to
# the commit pinned below, and runs Ollama's own CMake build for the
# metal_v4 backend only. That build fetches github.com/ml-explore/mlx and
# github.com/ml-explore/mlx-c at the commits in Ollama's MLX_VERSION and
# MLX_C_VERSION files and applies Ollama's carried mlx-c patches.
#
# Needs Xcode with the Metal Toolchain
# (xcodebuild -downloadComponent MetalToolchain) and CMake. The compile is
# heavy; JOBS (default 4) limits its parallelism.
set -eu

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) ;;
*) echo "MLX libraries build only on darwin/arm64" >&2; exit 1 ;;
esac

OUT=${1:?usage: build-mlx-libs.sh OUT_LIB_DIR}
HERE=$(cd "$(dirname "$0")" && pwd)
VERSION=$(cd "$HERE" && go list -m -f '{{.Version}}' github.com/ollama/ollama)

# Pinned upstream commits per supported Ollama version.
case "$VERSION" in
v0.40.22) COMMIT=e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694 ;;
*) echo "no pinned commit for ollama $VERSION; add one after reviewing it" >&2; exit 1 ;;
esac

export DEVELOPER_DIR=${DEVELOPER_DIR:-/Applications/Xcode.app/Contents/Developer}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/llmtui-mlx-libs.XXXXXX")
trap 'rm -rf "$WORK"' EXIT

git clone --quiet --depth 1 --branch "$VERSION" https://github.com/ollama/ollama.git "$WORK/src"
GOT=$(git -C "$WORK/src" rev-parse HEAD)
[ "$GOT" = "$COMMIT" ] || { echo "ollama $VERSION is $GOT, expected $COMMIT" >&2; exit 1; }

cmake -S "$WORK/src" -B "$WORK/build" -DCMAKE_BUILD_TYPE=Release \
	-DOLLAMA_MLX_BACKENDS=metal_v4 -DOLLAMA_LLAMA_BACKENDS= >&2
nice -n 15 cmake --build "$WORK/build" --target ollama-mlx-backends --parallel "${JOBS:-4}" >&2

mkdir -p "$OUT"
cp -f "$WORK/build/lib/ollama/mlx_metal_v4/"* "$OUT/"
echo "MLX $(cat "$WORK/src/MLX_VERSION"), mlx-c $(cat "$WORK/src/MLX_C_VERSION"), ollama $VERSION ($COMMIT)" >&2
echo "built $OUT" >&2
