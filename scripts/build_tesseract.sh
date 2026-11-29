#!/usr/bin/env bash
# Build Tesseract (with Leptonica) for Dixie's local OCR (internal/localocr, `import --ocr local`) and fetch the
# English model.
#
#   scripts/build_tesseract.sh                 # build + install tesseract, download eng.traineddata
#   MODELS_ONLY=1 scripts/build_tesseract.sh   # just the traineddata
#
# Result:
#   $BIN_DIR/tesseract                   (default ~/.local/share/dixie/bin; static, no shared libs)
#   $TESSDATA/eng.traineddata            (default ~/.cache/dixie/tessdata; tessdata_best, LSTM)
#
# Dixie hands Tesseract greyscale PGM images on stdin, which Leptonica reads without any image library, so the
# build has no libpng/libjpeg/libtiff/zlib/libarchive/libcurl: one binary per platform, Apache-2.0 (Tesseract)
# and BSD-2 (Leptonica). CPU code paths are chosen at run time (AVX2/FMA/SSE on x86-64, NEON on arm64).
# Build intermediates are deleted afterwards (KEEP_BUILD=1 keeps them).
set -euo pipefail

LEPT_TAG=${LEPT_TAG:-1.87.0}
TESS_TAG=${TESS_TAG:-5.5.4}
SRC=${SRC:-$HOME/.local/src}
BIN_DIR=${BIN_DIR:-$HOME/.local/share/dixie/bin}
TESSDATA=${TESSDATA:-$HOME/.cache/dixie/tessdata}
JOBS=${JOBS:-2}
EXE=; WIN=0; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe; WIN=1 ;; esac
sha256() { if command -v sha256sum >/dev/null; then sha256sum < "$1"; else shasum -a 256 < "$1"; fi | cut -d' ' -f1; }
PREFIX=$SRC/tesseract-prefix   # leptonica is installed here for tesseract's build, then deleted

if [ "${MODELS_ONLY:-0}" != 1 ]; then
CMAKE=${CMAKE:-$(command -v cmake || true)}
if [ -z "$CMAKE" ]; then
  [ -x "$HOME/.local/src/cmake-venv/bin/cmake" ] || {
    python3 -m venv "$HOME/.local/src/cmake-venv"
    "$HOME/.local/src/cmake-venv/bin/pip" -q install cmake
  }
  CMAKE=$HOME/.local/src/cmake-venv/bin/cmake
fi
clone() {  # repo tag dir
  [ -d "$3/.git" ] || git clone -q --depth 1 --branch "$2" "https://github.com/$1" "$3"
  git -C "$3" fetch -q --depth 1 origin tag "$2" 2>/dev/null || true
  git -C "$3" -c advice.detachedHead=false checkout -q "$2"
}
clone DanBloomberg/leptonica "$LEPT_TAG" "$SRC/leptonica"
clone tesseract-ocr/tesseract "$TESS_TAG" "$SRC/tesseract"

COMMON=(-DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DCMAKE_INSTALL_PREFIX="$PREFIX"
        -DCMAKE_PREFIX_PATH="$PREFIX" -DCMAKE_POSITION_INDEPENDENT_CODE=ON)
[ "$(uname -s)" = Linux ] && COMMON+=(-DCMAKE_EXE_LINKER_FLAGS="-static-libgcc -static-libstdc++")
[ "$WIN" = 1 ] && COMMON+=(-DCMAKE_POLICY_DEFAULT_CMP0091=NEW -DCMAKE_MSVC_RUNTIME_LIBRARY=MultiThreaded)

"$CMAKE" -S "$SRC/leptonica" -B "$SRC/leptonica/build" "${COMMON[@]}" -DBUILD_PROG=OFF -DSW_BUILD=OFF \
  -DENABLE_ZLIB=OFF -DENABLE_PNG=OFF -DENABLE_GIF=OFF -DENABLE_JPEG=OFF -DENABLE_TIFF=OFF -DENABLE_WEBP=OFF \
  -DENABLE_OPENJPEG=OFF
"$CMAKE" --build "$SRC/leptonica/build" --config Release -j "$JOBS"
"$CMAKE" --install "$SRC/leptonica/build" --config Release

"$CMAKE" -S "$SRC/tesseract" -B "$SRC/tesseract/build" "${COMMON[@]}" -DSW_BUILD=OFF -DBUILD_TRAINING_TOOLS=OFF \
  -DBUILD_TESTS=OFF -DDISABLE_CURL=ON -DDISABLE_ARCHIVE=ON -DDISABLE_TIFF=ON -DGRAPHICS_DISABLED=ON \
  -DOPENMP_BUILD=OFF -DENABLE_NATIVE=OFF -DLeptonica_DIR="$PREFIX/lib/cmake/leptonica"
"$CMAKE" --build "$SRC/tesseract/build" --config Release --target tesseract -j "$JOBS"

mkdir -p "$BIN_DIR"
install -m 755 "$(find "$SRC/tesseract/build" -name "tesseract$EXE" -type f | head -1)" "$BIN_DIR/tesseract$EXE"
"$BIN_DIR/tesseract$EXE" --version >/dev/null 2>&1 || { echo "built binary does not run" >&2; exit 1; }
[ "${KEEP_BUILD:-0}" = 1 ] || rm -rf "$SRC/leptonica/build" "$SRC/tesseract/build" "$PREFIX"
fi

# tessdata_best eng (LSTM, float): pinned commit and sha256.
TD_COMMIT=e12c65a915945e4c28e237a9b52bc4a8f39a0cec
TD_SHA=${TD_SHA:-8280aed0782fe27257a68ea10fe7ef324ca0f8d85bd2fd145d1c2b560bcb66ba}
mkdir -p "$TESSDATA"
url="https://raw.githubusercontent.com/tesseract-ocr/tessdata_best/$TD_COMMIT/eng.traineddata"
if [ ! -f "$TESSDATA/eng.traineddata" ] || { [ -n "$TD_SHA" ] && [ "$(sha256 "$TESSDATA/eng.traineddata")" != "$TD_SHA" ]; }; then
  curl -fsSL --retry 3 -o "$TESSDATA/eng.traineddata.part" "$url"
  got=$(sha256 "$TESSDATA/eng.traineddata.part")
  if [ -n "$TD_SHA" ] && [ "$got" != "$TD_SHA" ]; then
    rm -f "$TESSDATA/eng.traineddata.part"; echo "eng.traineddata: sha256 $got, expected $TD_SHA" >&2; exit 1
  fi
  mv "$TESSDATA/eng.traineddata.part" "$TESSDATA/eng.traineddata"
fi
echo "tesseract: $BIN_DIR/tesseract$EXE  tessdata: $TESSDATA ($(sha256 "$TESSDATA/eng.traineddata"))"
