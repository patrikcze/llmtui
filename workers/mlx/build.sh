#!/bin/sh
# Build llmtui-mlx-worker into a runtime directory (darwin/arm64 only).
#
#   [MLX_BACKEND=auto|metal_v3|metal_v4] workers/mlx/build.sh OUT_DIR MLX_LIB_DIR
#
# OUT_DIR receives:
#   llmtui-mlx-worker
#   lib/ollama/mlx_<variant>/{libmlx.dylib,libmlxc.dylib,libollama_xgrammar.dylib,mlx.metallib,...}
#   licenses/{OLLAMA_LICENSE,MLX_LICENSE,MLX_C_LICENSE,XGRAMMAR_LICENSE,XGRAMMAR_NOTICE,...}
#   RUNTIME_META.json
#   SHA256SUMS
#
# MLX_LIB_DIR must hold MLX libraries built from exactly the MLX, mlx-c and
# compat patches pinned by the Ollama version in go.mod: build them with
# build-mlx-libs.sh. Libraries from another Ollama release, or Homebrew's
# mlx-c (which lacks Ollama's ABI-changing patch), must not be used.
set -eu

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) ;;
*) echo "llmtui-mlx-worker builds only on darwin/arm64" >&2; exit 1 ;;
esac

OUT=${1:?usage: build.sh OUT_DIR MLX_LIB_DIR}
LIBS=${2:?usage: build.sh OUT_DIR MLX_LIB_DIR (build it with build-mlx-libs.sh)}
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE"

ver_ge() {
	awk -v a="$1" -v b="$2" 'BEGIN {
		na = split(a, va, ".")
		nb = split(b, vb, ".")
		n = (na > nb ? na : nb)
		for (i = 1; i <= n; i++) {
			ai = (i <= na ? va[i] + 0 : 0)
			bi = (i <= nb ? vb[i] + 0 : 0)
			if (ai < bi) exit 1
			if (ai > bi) exit 0
		}
		exit 0
	}'
}

OLLAMA_VERSION=$(go list -m -f '{{.Version}}' github.com/ollama/ollama)
case "$OLLAMA_VERSION" in
v0.40.22)
	OLLAMA_COMMIT=e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694
	PATCH_FILE="$HERE/patches/ollama-v0.40.22-restrict-mlx-roots.patch"
	;;
*)
	echo "no verified patch/commit mapping for ollama $OLLAMA_VERSION" >&2
	exit 1
	;;
esac
[ -f "$PATCH_FILE" ] || { echo "missing required compatibility patch $PATCH_FILE" >&2; exit 1; }
PATCH_SHA256=$(shasum -a 256 "$PATCH_FILE" | awk '{print $1}')

# Determine variant from MLX_BACKEND, LIBS_META.json, or measured libmlx.dylib minos.
BACKEND=${MLX_BACKEND:-auto}
case "$BACKEND" in
metal_v3|metal_v4)
	VARIANT="$BACKEND"
	;;
auto)
	if [ -f "$LIBS/LIBS_META.json" ]; then
		VARIANT=$(awk -F'"' '/"variant"/ {print $4; exit}' "$LIBS/LIBS_META.json")
	elif [ -f "$LIBS/libmlx.dylib" ]; then
		lib_minos=$(vtool -show-build "$LIBS/libmlx.dylib" | awk '/minos / {print $2; exit}')
		if [ -n "$lib_minos" ] && ver_ge "$lib_minos" "26.2"; then
			VARIANT=metal_v4
		else
			VARIANT=metal_v3
		fi
	else
		echo "cannot detect MLX variant: missing $LIBS/libmlx.dylib" >&2
		exit 1
	fi
	;;
*)
	echo "unsupported MLX_BACKEND=$BACKEND (expected: auto, metal_v3, metal_v4)" >&2
	exit 1
	;;
esac

case "$VARIANT" in
metal_v3|metal_v4) ;;
*) echo "invalid detected MLX variant $VARIANT" >&2; exit 1 ;;
esac

mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
VARIANT_DIR="lib/ollama/mlx_${VARIANT}"

# Remove any stale variant directory so SHA256SUMS covers only the active build.
rm -rf "$OUT/lib/ollama" "$OUT/licenses"
mkdir -p "$OUT/$VARIANT_DIR" "$OUT/licenses"

# Upstream stays byte-for-byte what go.sum verifies: vendor it into a
# throwaway copy of this module, apply the strict library-boundary patch and
# additive shim, and build that copy.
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

# F-03: restrict mlx/dynamic.go pre-dlopen roots strictly to exe_dir/lib/ollama.
(cd "$BUILD/vendor/github.com/ollama/ollama" && patch -p1 --fuzz=0 < "$PATCH_FILE" >&2)
cp shim/mlxrunner_llmtui.go "$BUILD/vendor/github.com/ollama/ollama/mlxrunner/zz_llmtui_shim.go"

MLX_COMMIT=$(tr -d '[:space:]' < "$OLLAMA_DIR/MLX_VERSION")
MLX_C_COMMIT=$(tr -d '[:space:]' < "$OLLAMA_DIR/MLX_C_VERSION")
XGRAMMAR_VERSION=$(sed -n 's/.*set(XGRAMMAR_VERSION[[:space:]]*\([^) ]*\)).*/\1/p' "$OLLAMA_DIR/cmake/mlx/CMakeLists.txt" | head -n 1)
[ -n "$XGRAMMAR_VERSION" ] || XGRAMMAR_VERSION="unknown"

echo "building llmtui-mlx-worker against ollama $OLLAMA_VERSION (variant=$VARIANT)" >&2
(cd "$BUILD" && CGO_ENABLED=1 \
	CGO_CFLAGS="-O3 -mmacosx-version-min=14.0" \
	CGO_LDFLAGS="-framework Metal -framework Foundation -framework Accelerate -mmacosx-version-min=14.0" \
	go build -mod=vendor -trimpath -tags llmtui_mlx_shim \
	-ldflags "-X main.ollamaVersion=$OLLAMA_VERSION -X main.runtimeVariant=$VARIANT -X main.patchSHA256=$PATCH_SHA256" \
	-o "$OUT/llmtui-mlx-worker" ./cmd/llmtui-mlx-worker)

# Copy (not link) the native payload so its digests describe what will load.
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib libjaccl.dylib; do
	if [ -f "$LIBS/$f" ]; then
		cp -f "$LIBS/$f" "$OUT/$VARIANT_DIR/$f"
	fi
done
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib; do
	[ -f "$OUT/$VARIANT_DIR/$f" ] || { echo "missing $f in $LIBS" >&2; exit 1; }
done

# F-01: stage upstream licenses & NOTICE files into the runtime directory.
cp -f "$OLLAMA_DIR/LICENSE" "$OUT/licenses/OLLAMA_LICENSE"
if [ -d "$LIBS/licenses" ]; then
	for f in "$LIBS/licenses"/*; do
		[ -f "$f" ] && cp -f "$f" "$OUT/licenses/$(basename "$f")"
	done
fi
LICENSES_COMPLETE=true
for req in OLLAMA_LICENSE MLX_LICENSE MLX_C_LICENSE XGRAMMAR_LICENSE XGRAMMAR_NOTICE DLPACK_LICENSE PICOJSON_LICENSE; do
	if [ ! -f "$OUT/licenses/$req" ]; then
		LICENSES_COMPLETE=false
	fi
done
if [ "$LICENSES_COMPLETE" != "true" ]; then
	echo "warning: $LIBS/licenses is incomplete; rebuild libraries with build-mlx-libs.sh before redistributing" >&2
fi

# Measure effective minimum macOS version across the worker and every dylib.
MAX_MINOS="0.0"
for bin in "$OUT/llmtui-mlx-worker" "$OUT/$VARIANT_DIR"/*.dylib; do
	[ -f "$bin" ] || continue
	minos=$(vtool -show-build "$bin" | awk '/minos / {print $2; exit}')
	if [ -n "$minos" ] && ver_ge "$minos" "$MAX_MINOS"; then
		MAX_MINOS="$minos"
	fi
done

cat > "$OUT/RUNTIME_META.json" <<EOF
{
  "engine": "mlx",
  "variant": "$VARIANT",
  "arch": "arm64",
  "effective_min_macos": "$MAX_MINOS",
  "protocol_version": 3,
  "trust_class": "local_user_built",
  "ollama_version": "$OLLAMA_VERSION",
  "ollama_commit": "$OLLAMA_COMMIT",
  "mlx_commit": "$MLX_COMMIT",
  "mlx_c_commit": "$MLX_C_COMMIT",
  "xgrammar_version": "$XGRAMMAR_VERSION",
  "patch_sha256": "$PATCH_SHA256",
  "licenses_complete": $LICENSES_COMPLETE
}
EOF

(cd "$OUT" && find . -type f ! -name SHA256SUMS | LC_ALL=C sort | xargs shasum -a 256 >SHA256SUMS)
echo "built $OUT (variant=$VARIANT, effective_min_macos=$MAX_MINOS, licenses_complete=$LICENSES_COMPLETE)" >&2
