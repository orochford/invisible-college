#!/usr/bin/env bash
# Build llama.cpp's llama-server for Dixie's internal/localmodels (local embeddings and reranking) and fetch the
# GGUF models it serves.
#
#   scripts/build_llama.sh                  # build + install llama-server, then `dixie models fetch`
#   MODELS_ONLY=1 scripts/build_llama.sh    # just download (and verify) the models
#   BUILD_ONLY=1 scripts/build_llama.sh     # just the binary
#
# Result:
#   $BIN_DIR/llama-server                          (default ~/.local/share/dixie/bin; static, no shared libs)
#   ~/.cache/dixie/gguf/bge-m3-F16.gguf            (embeddings, CLS pooling; $DIXIE_GGUF_DIR)
#   ~/.cache/dixie/gguf/ms-marco-MiniLM-L12-v2-dixie.gguf   (the default reranker, a BERT cross-encoder)
# The models, their sources and SHA-256 pins are in internal/localmodels/catalog.go; `dixie models fetch`
# downloads and checks them (and adds the reranker's pooler, see there). The packaged app runs the same command.
#
# llama.cpp is patched (scripts/llama-bert-pair-types.patch): BERT cross-encoders get their query/passage segment
# ids, which upstream leaves at 0. Without it the MiniLM reranker's scores are off.
#
# The build is CPU-only and portable to any x86-64 with AVX2/FMA/F16C (Haswell, 2013+) unless NATIVE=1.
# VARIANT=vulkan adds ggml's Vulkan backend (NVIDIA, AMD and Intel GPUs; needs the Vulkan SDK to build and only
# the driver's vulkan-1.dll / libvulkan.so.1 to run) and installs llama-server-vulkan beside the CPU build;
# internal/gpu picks it at run time when it finds a device (docs/packaging.md, "GPU acceleration").
# On macOS, cmake turns on Metal and Accelerate by default; the Metal shaders are embedded in the binary.
# No libcurl, no OpenSSL, no OpenMP: llama-server only listens on 127.0.0.1 and reads local files.
# Build intermediates are deleted afterwards (KEEP_BUILD=1 keeps them).
set -euo pipefail

TAG=${TAG:-b12427}          # 2026-11-15
SRC=${SRC:-$HOME/.local/src/llama.cpp}
BIN_DIR=${BIN_DIR:-$HOME/.local/share/dixie/bin}
HERE=$(cd "$(dirname "$0")" && pwd)
JOBS=${JOBS:-2}             # each ggml translation unit takes ~1 GB to compile; keep it low on small machines
VARIANT=${VARIANT:-cpu}     # cpu | vulkan
case "$VARIANT" in cpu) SUFFIX= ;; vulkan) SUFFIX=-vulkan ;; *) echo "VARIANT must be cpu or vulkan" >&2; exit 1 ;; esac
BUILD=$SRC/build$SUFFIX
EXE=; WIN=0; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe; WIN=1 ;; esac

if [ "${MODELS_ONLY:-0}" != 1 ]; then
CMAKE=${CMAKE:-$(command -v cmake || true)}
if [ -z "$CMAKE" ]; then
  # no system cmake: a throwaway venv with the cmake wheel (build-time only; nothing Python ships)
  [ -x "$HOME/.local/src/cmake-venv/bin/cmake" ] || {
    python3 -m venv "$HOME/.local/src/cmake-venv"
    "$HOME/.local/src/cmake-venv/bin/pip" -q install cmake
  }
  CMAKE=$HOME/.local/src/cmake-venv/bin/cmake
fi

if [ ! -d "$SRC/.git" ]; then
  git clone -q --depth 1 --branch "$TAG" https://github.com/ggml-org/llama.cpp "$SRC"
fi
git -C "$SRC" fetch -q --depth 1 origin tag "$TAG" 2>/dev/null || true
git -C "$SRC" checkout -q -- .   # drop an earlier run's patch
git -C "$SRC" -c advice.detachedHead=false checkout -q "$TAG"
git -C "$SRC" apply "$HERE/llama-bert-pair-types.patch"
grep -q 'dixie_input_pair_types' "$SRC/src/models/bert.cpp" || { echo "pair-types patch did not apply" >&2; exit 1; }

ARGS=(-DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF
      -DLLAMA_BUILD_SERVER=ON -DLLAMA_CURL=OFF -DLLAMA_OPENSSL=OFF -DLLAMA_LLGUIDANCE=OFF
      -DLLAMA_BUILD_UI=OFF -DLLAMA_USE_PREBUILT_UI=OFF   # no web UI: only the JSON endpoints are used
      -DGGML_OPENMP=OFF)   # ggml's own thread pool: no libgomp/vcomp to ship
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64|MINGW*-x86_64|MSYS*-x86_64)
    if [ "${NATIVE:-0}" = 1 ]; then ARGS+=(-DGGML_NATIVE=ON)
    else ARGS+=(-DGGML_NATIVE=OFF -DGGML_AVX=ON -DGGML_AVX2=ON -DGGML_FMA=ON -DGGML_F16C=ON); fi ;;
  Darwin-*) ARGS+=(-DGGML_METAL=ON -DGGML_METAL_EMBED_LIBRARY=ON) ;;   # one self-contained binary
esac
[ "$(uname -s)" = Linux ] && ARGS+=(-DCMAKE_EXE_LINKER_FLAGS="-static-libgcc -static-libstdc++")
# Windows (MSVC): the static C runtime (/MT), so the exe needs no vcruntime DLLs
[ "$WIN" = 1 ] && ARGS+=(-DCMAKE_POLICY_DEFAULT_CMP0091=NEW -DCMAKE_MSVC_RUNTIME_LIBRARY=MultiThreaded)
# Vulkan: the backend and its SPIR-V shaders are compiled in (static); the loader (vulkan-1.dll) comes with
# the GPU driver and is not shipped
[ "$VARIANT" = vulkan ] && ARGS+=(-DGGML_VULKAN=ON)

"$CMAKE" -S "$SRC" -B "$BUILD" "${ARGS[@]}" ${CMAKE_ARGS:-}
"$CMAKE" --build "$BUILD" --config Release --target llama-server -j "$JOBS"

mkdir -p "$BIN_DIR"
# single-config generators put it in build/bin, Visual Studio in build/bin/Release
built=$(find "$BUILD/bin" -name "llama-server$EXE" -type f | head -1)
install -m 755 "$built" "$BIN_DIR/llama-server$SUFFIX$EXE"
if ! "$BIN_DIR/llama-server$SUFFIX$EXE" --version >/dev/null 2>&1; then
  # a Vulkan build needs the Vulkan loader to start at all; a build machine without one can't run it
  [ "$VARIANT" = vulkan ] && echo "warning: llama-server$SUFFIX does not run here (no Vulkan loader?)" >&2 ||
    { echo "built binary does not run" >&2; exit 1; }
fi
[ "${KEEP_BUILD:-0}" = 1 ] || rm -rf "$BUILD"
fi
[ "${BUILD_ONLY:-0}" = 1 ] && { echo "llama-server: $BIN_DIR/llama-server$SUFFIX$EXE"; exit 0; }

# The models: downloaded and checked by the Go side (internal/localmodels), so the app and this script agree.
cd "$HERE/.."
if [ -n "${DIXIE:-}" ]; then "$DIXIE" models fetch
elif command -v go >/dev/null; then go run ./cmd/dixie models fetch
elif [ -x "$HOME/.local/go-sdk/go/bin/go" ]; then "$HOME/.local/go-sdk/go/bin/go" run ./cmd/dixie models fetch
else echo "build dixie and run: dixie models fetch" >&2; exit 1; fi
echo "llama-server: $BIN_DIR/llama-server"
