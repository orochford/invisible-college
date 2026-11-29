#!/usr/bin/env bash
# Build whisper.cpp's whisper-cli for Dixie's internal/asr and fetch the ggml models it needs.
#
#   scripts/build_whisper.sh            # build + install binary, download ggml-small + Silero VAD
#   MODEL=medium scripts/build_whisper.sh
#   MODELS_ONLY=1 MODEL=large-v3-turbo-q5_0 scripts/build_whisper.sh   # just download (and verify) a model
#   BUILD_ONLY=1 scripts/build_whisper.sh   # just the binary (CI, .github/workflows/helpers.yml)
#
# Result:
#   $BIN_DIR/whisper-cli                 (default ~/.local/share/dixie/bin; static, no shared libs)
#   $MODEL_DIR/ggml-$MODEL.bin           (default ~/.cache/dixie/whisper/ggml)
#   $MODEL_DIR/ggml-silero-v5.1.2.bin    (voice activity detection, as faster-whisper's vad_filter)
#
# The build is CPU-only and portable to any x86-64 with AVX2/FMA/F16C (Haswell, 2013+) unless NATIVE=1.
# VARIANT=vulkan adds ggml's Vulkan backend and installs whisper-cli-vulkan beside the CPU build (as
# build_llama.sh; internal/asr uses it when internal/gpu finds a device).
# On macOS, cmake turns on Metal and Accelerate by default (GGML_METAL=ON); on arm64 that is the fast path.
# Build intermediates are deleted afterwards (KEEP_BUILD=1 keeps them).
set -euo pipefail

TAG=${TAG:-v1.9.6}
MODEL=${MODEL:-small}
SRC=${SRC:-$HOME/.local/src/whisper.cpp}
BIN_DIR=${BIN_DIR:-$HOME/.local/share/dixie/bin}
MODEL_DIR=${MODEL_DIR:-$HOME/.cache/dixie/whisper/ggml}
VAD=ggml-silero-v5.1.2.bin
JOBS=${JOBS:-$(( $(nproc 2>/dev/null || sysctl -n hw.ncpu) ))}
VARIANT=${VARIANT:-cpu}     # cpu | vulkan
case "$VARIANT" in cpu) SUFFIX= ;; vulkan) SUFFIX=-vulkan ;; *) echo "VARIANT must be cpu or vulkan" >&2; exit 1 ;; esac
BUILD=$SRC/build$SUFFIX
EXE=; WIN=0; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe; WIN=1 ;; esac
sha256() { if command -v sha256sum >/dev/null; then sha256sum < "$1"; else shasum -a 256 < "$1"; fi | cut -d' ' -f1; }

if [ "${MODELS_ONLY:-0}" != 1 ]; then
CMAKE=${CMAKE:-$(command -v cmake || true)}
if [ -z "$CMAKE" ]; then
  # no system cmake: a throwaway venv with the cmake wheel (build-time only; nothing Python ships)
  python3 -m venv "$HOME/.local/src/cmake-venv"
  "$HOME/.local/src/cmake-venv/bin/pip" -q install cmake
  CMAKE=$HOME/.local/src/cmake-venv/bin/cmake
fi

if [ ! -d "$SRC/.git" ]; then
  git clone -q --depth 1 --branch "$TAG" https://github.com/ggml-org/whisper.cpp "$SRC"
fi
git -C "$SRC" fetch -q --depth 1 origin tag "$TAG" 2>/dev/null || true
git -C "$SRC" -c advice.detachedHead=false checkout -q "$TAG"

# Patch: whisper_full creates its VAD context with the default 4 threads whatever -t says. Silero is a tiny
# LSTM run on 7k+ 32 ms chunks per 4 minutes; with 4 threads every chunk is a thread-pool rendezvous, and on a
# busy 4-CPU machine that took 915 s of VAD for 234 s of audio. One thread does it in about a second.
git -C "$SRC" checkout -q -- src/whisper.cpp
# perl, not sed: BSD sed (macOS) has no \n in replacements
perl -pi -e 's|(struct whisper_vad_context_params vad_ctx_params = whisper_vad_default_context_params\(\);)|$1\n        vad_ctx_params.n_threads = 1;  // dixie: build_whisper.sh|' "$SRC/src/whisper.cpp"
grep -q 'dixie: build_whisper.sh' "$SRC/src/whisper.cpp" || { echo "VAD thread patch did not apply" >&2; exit 1; }

ARGS=(-DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DWHISPER_BUILD_TESTS=OFF
      -DWHISPER_BUILD_SERVER=OFF -DWHISPER_SDL2=OFF -DWHISPER_CURL=OFF -DWHISPER_FFMPEG=OFF
      -DGGML_OPENMP=OFF)   # ggml's own thread pool: no libgomp/vcomp to ship
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64|MINGW*-x86_64|MSYS*-x86_64)
    if [ "${NATIVE:-0}" = 1 ]; then ARGS+=(-DGGML_NATIVE=ON)
    else ARGS+=(-DGGML_NATIVE=OFF -DGGML_AVX=ON -DGGML_AVX2=ON -DGGML_FMA=ON -DGGML_F16C=ON); fi ;;
  Darwin-*) ARGS+=(-DGGML_METAL=ON -DGGML_METAL_EMBED_LIBRARY=ON) ;;   # one self-contained binary
esac
[ "$(uname -s)" = Linux ] && ARGS+=(-DCMAKE_EXE_LINKER_FLAGS="-static-libgcc -static-libstdc++")
[ "$WIN" = 1 ] && ARGS+=(-DCMAKE_POLICY_DEFAULT_CMP0091=NEW -DCMAKE_MSVC_RUNTIME_LIBRARY=MultiThreaded)
# Vulkan: the backend and its SPIR-V shaders are compiled in (static); the loader (vulkan-1.dll) comes with
# the GPU driver and is not shipped
[ "$VARIANT" = vulkan ] && ARGS+=(-DGGML_VULKAN=ON)

"$CMAKE" -S "$SRC" -B "$BUILD" "${ARGS[@]}" ${CMAKE_ARGS:-}
"$CMAKE" --build "$BUILD" --config Release --target whisper-cli -j "$JOBS"

mkdir -p "$BIN_DIR"
built=$(find "$BUILD/bin" -name "whisper-cli$EXE" -type f | head -1)
install -m 755 "$built" "$BIN_DIR/whisper-cli$SUFFIX$EXE"
if ! "$BIN_DIR/whisper-cli$SUFFIX$EXE" --help >/dev/null 2>&1; then
  # a Vulkan build needs the Vulkan loader to start at all; a build machine without one can't run it
  [ "$VARIANT" = vulkan ] && echo "warning: whisper-cli$SUFFIX does not run here (no Vulkan loader?)" >&2 ||
    { echo "built binary does not run" >&2; exit 1; }
fi
[ "${KEEP_BUILD:-0}" = 1 ] || rm -rf "$BUILD"
fi
[ "${BUILD_ONLY:-0}" = 1 ] && { echo "whisper-cli: $BIN_DIR/whisper-cli$SUFFIX$EXE"; exit 0; }

# Models from the official repos, checked against the SHA-256 that Hugging Face publishes for the LFS object
# (the x-linked-etag of the resolve URL is the LFS oid, i.e. the file's sha256).
fetch() {  # repo file
  local repo=$1 file=$2 url="https://huggingface.co/$1/resolve/main/$2" want got
  want=$(curl -sfI "$url" | tr -d '\r' | awk -F'"' 'tolower($1) ~ /^x-linked-etag:/ {print $2}')
  [ -n "$want" ] || { echo "no published hash for $file" >&2; return 1; }
  if [ -f "$MODEL_DIR/$file" ] && [ "$(sha256 "$MODEL_DIR/$file")" = "$want" ]; then
    echo "$file ok ($want)"; return 0
  fi
  mkdir -p "$MODEL_DIR"
  curl -fsSL --retry 3 -o "$MODEL_DIR/$file.part" "$url"
  got=$(sha256 "$MODEL_DIR/$file.part")
  if [ "$got" != "$want" ]; then rm -f "$MODEL_DIR/$file.part"; echo "$file: sha256 $got, expected $want" >&2; return 1; fi
  mv "$MODEL_DIR/$file.part" "$MODEL_DIR/$file"
  echo "$file ok ($want)"
}
fetch ggerganov/whisper.cpp "ggml-$MODEL.bin"
fetch ggml-org/whisper-vad "$VAD"
echo "whisper-cli: $BIN_DIR/whisper-cli  model: $MODEL_DIR/ggml-$MODEL.bin"
