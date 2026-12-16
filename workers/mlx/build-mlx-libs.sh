#!/bin/sh
# Build the MLX native libraries that llmtui-mlx-worker loads, from the exact
# sources pinned by the Ollama version in go.mod (darwin/arm64 only).
#
#   [MLX_BACKEND=auto|metal_v3|metal_v4] workers/mlx/build-mlx-libs.sh OUT_LIB_DIR
#
# Variants:
#   metal_v3 — Metal 3 backend, CMake deployment target macOS 14.0+
#   metal_v4 — Metal 4 backend, CMake deployment target macOS 26.2+
#   auto     — selects metal_v4 on macOS/SDK >= 26.2, otherwise metal_v3
#
# It clones github.com/ollama/ollama at the pinned tag, checks the tag resolves
# to the pinned commit, runs Ollama's CMake build for the selected Metal
# backend only, installs the libraries and all upstream license/NOTICE files
# (MLX, MLX-C, XGrammar, DLPack, PicoJSON, Ollama), and records measured build
# provenance (including effective minos via vtool) in LIBS_META.json.
#
# Needs Xcode with the Metal Toolchain
# (xcodebuild -downloadComponent MetalToolchain) and CMake. The compile is
# heavy; JOBS (default 4) limits its parallelism.
set -eu

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) ;;
*) echo "MLX libraries build only on darwin/arm64" >&2; exit 1 ;;
esac

OUT=${1:?usage: [MLX_BACKEND=auto|metal_v3|metal_v4] build-mlx-libs.sh OUT_LIB_DIR}
HERE=$(cd "$(dirname "$0")" && pwd)
VERSION=$(cd "$HERE" && go list -m -f '{{.Version}}' github.com/ollama/ollama)

# Pinned upstream commits per supported Ollama version.
case "$VERSION" in
v0.40.22)
	COMMIT=e6d2dbc2842c67bbb5d5c3fa84139e7c226fe694
	XGRAMMAR_VERSION=v0.2.7
	;;
*)
	echo "no pinned commit for ollama $VERSION; add one after reviewing it" >&2
	exit 1
	;;
esac

# Numeric dotted-version comparison: returns 0 if $1 >= $2, 1 otherwise.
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

export DEVELOPER_DIR=${DEVELOPER_DIR:-/Applications/Xcode.app/Contents/Developer}
HOST_OS=$(sw_vers -productVersion)
HOST_SDK=$(xcrun --sdk macosx --show-sdk-version)

BACKEND=${MLX_BACKEND:-auto}
case "$BACKEND" in
auto)
	if ver_ge "$HOST_OS" "26.2" && ver_ge "$HOST_SDK" "26.2"; then
		VARIANT=metal_v4
	elif ver_ge "$HOST_OS" "14.0" && ver_ge "$HOST_SDK" "14.0"; then
		VARIANT=metal_v3
	else
		echo "unsupported macOS/SDK ($HOST_OS / $HOST_SDK); need macOS 14.0+" >&2
		exit 1
	fi
	;;
metal_v3)
	VARIANT=metal_v3
	;;
metal_v4)
	if ! ver_ge "$HOST_OS" "26.2" || ! ver_ge "$HOST_SDK" "26.2"; then
		echo "MLX_BACKEND=metal_v4 requires macOS >= 26.2 and SDK >= 26.2 (host: $HOST_OS, sdk: $HOST_SDK); use MLX_BACKEND=metal_v3" >&2
		exit 1
	fi
	VARIANT=metal_v4
	;;
*)
	echo "unsupported MLX_BACKEND=$BACKEND (expected: auto, metal_v3, metal_v4)" >&2
	exit 1
	;;
esac

echo "building MLX native libraries: variant=$VARIANT (host macOS $HOST_OS, SDK $HOST_SDK, JOBS=${JOBS:-4})" >&2

WORK=$(mktemp -d "${TMPDIR:-/tmp}/llmtui-mlx-libs.XXXXXX")
trap 'rm -rf "$WORK"' EXIT

git clone --quiet --depth 1 --branch "$VERSION" https://github.com/ollama/ollama.git "$WORK/src"
GOT=$(git -C "$WORK/src" rev-parse HEAD)
[ "$GOT" = "$COMMIT" ] || { echo "ollama $VERSION is $GOT, expected $COMMIT" >&2; exit 1; }

MLX_COMMIT=$(tr -d '[:space:]' < "$WORK/src/MLX_VERSION")
MLX_C_COMMIT=$(tr -d '[:space:]' < "$WORK/src/MLX_C_VERSION")

cmake -S "$WORK/src" -B "$WORK/build" -DCMAKE_BUILD_TYPE=Release \
	-DOLLAMA_PAYLOAD_INSTALL_PREFIX="$WORK/install" \
	-DOLLAMA_MLX_BACKENDS="$VARIANT" -DOLLAMA_LLAMA_BACKENDS= >&2
nice -n 15 cmake --build "$WORK/build" --target ollama-mlx-backends --parallel "${JOBS:-4}" >&2

SRC_LIBS="$WORK/install/lib/ollama/mlx_${VARIANT}"
[ -d "$SRC_LIBS" ] || SRC_LIBS="$WORK/build/lib/ollama/mlx_${VARIANT}"
[ -d "$SRC_LIBS" ] || { echo "missing built libraries under $SRC_LIBS" >&2; exit 1; }

# Stage atomically inside a sibling temp dir, then move/sync into OUT.
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
STAGE=$(mktemp -d "$OUT/.stage.XXXXXX")
trap 'rm -rf "$WORK" "$STAGE"' EXIT
mkdir -p "$STAGE/licenses"

for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib libjaccl.dylib; do
	if [ -f "$SRC_LIBS/$f" ]; then
		cp -f "$SRC_LIBS/$f" "$STAGE/$f"
	fi
done
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib; do
	[ -f "$STAGE/$f" ] || { echo "missing required library $f in $SRC_LIBS" >&2; exit 1; }
done

# Collect upstream license & NOTICE files installed by Ollama's CMake.
cp -f "$WORK/src/LICENSE" "$STAGE/licenses/OLLAMA_LICENSE"
for lic_dir in "$WORK/install/lib/ollama" "$WORK/build/lib/ollama"; do
	if [ -d "$lic_dir" ]; then
		for f in "$lic_dir"/*LICENSE* "$lic_dir"/*NOTICE* "$lic_dir"/*COPYING*; do
			if [ -f "$f" ]; then
				cp -f "$f" "$STAGE/licenses/$(basename "$f")"
			fi
		done
	fi
done

# Verify every mandatory license & Apache-2.0 NOTICE file is present.
for req in OLLAMA_LICENSE MLX_LICENSE MLX_C_LICENSE XGRAMMAR_LICENSE XGRAMMAR_NOTICE DLPACK_LICENSE PICOJSON_LICENSE; do
	[ -f "$STAGE/licenses/$req" ] || { echo "missing mandatory license/notice file: $req" >&2; exit 1; }
done

# Measure the effective minimum macOS version across every built dylib.
MAX_MINOS="0.0"
for d in "$STAGE"/*.dylib; do
	[ -f "$d" ] || continue
	minos=$(vtool -show-build "$d" | awk '/minos / {print $2; exit}')
	if [ -n "$minos" ] && ver_ge "$minos" "$MAX_MINOS"; then
		MAX_MINOS="$minos"
	fi
done

cat > "$STAGE/LIBS_META.json" <<EOF
{
  "variant": "$VARIANT",
  "arch": "arm64",
  "effective_min_macos": "$MAX_MINOS",
  "sdk": "$HOST_SDK",
  "ollama_version": "$VERSION",
  "ollama_commit": "$COMMIT",
  "mlx_commit": "$MLX_COMMIT",
  "mlx_c_commit": "$MLX_C_COMMIT",
  "xgrammar_version": "$XGRAMMAR_VERSION"
}
EOF

# Publish staged libraries, licenses, and metadata into OUT.
for f in libmlx.dylib libmlxc.dylib libollama_xgrammar.dylib mlx.metallib libjaccl.dylib LIBS_META.json; do
	if [ -f "$STAGE/$f" ]; then
		mv -f "$STAGE/$f" "$OUT/$f"
	fi
done
rm -rf "$OUT/licenses"
mv "$STAGE/licenses" "$OUT/licenses"
rmdir "$STAGE" 2>/dev/null || true

echo "MLX $MLX_COMMIT, mlx-c $MLX_C_COMMIT, xgrammar $XGRAMMAR_VERSION, ollama $VERSION ($COMMIT), variant=$VARIANT, min_macos=$MAX_MINOS" >&2
echo "built $OUT" >&2
