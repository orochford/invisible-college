#!/usr/bin/env bash
# Build a small LGPL ffmpeg for Dixie's media import (internal/extract: probing, audio for whisper-cli, keyframes).
#
#   scripts/build_ffmpeg.sh        # build + install ffmpeg (and ffprobe) into $BIN_DIR
#
# Result:
#   $BIN_DIR/ffmpeg, $BIN_DIR/ffprobe   (default ~/.local/share/dixie/bin; static, no shared libs)
#   $BIN_DIR/ffmpeg-buildconf.txt       (the exact configure line: what the LGPL notice refers to)
#
# LGPL-2.1-or-later: no --enable-gpl, no --enable-nonfree, no external libraries at all (--disable-autodetect), so
# only ffmpeg's own decoders, demuxers and encoders (h264/hevc/vp9/av1 software decoders, aac/mp3/opus/vorbis/flac,
# mjpeg/png/pcm encoders). No network protocols: Dixie hands it local files only. Runs on Linux, macOS and
# Windows (MSYS2 MINGW64 shell with mingw-w64 gcc; linked with -static so no libwinpthread/libgcc DLLs).
# x86-64 builds need nasm for the assembly (much faster decoding); arm64 uses the built-in NEON code.
set -euo pipefail

VER=${VER:-7.1.1}
SHA=${SHA:-733984395e0dbbe5c046abda2dc49a5544e7e0e1e2366bba849222ae9e3a03b1}
SRC=${SRC:-$HOME/.local/src}
BIN_DIR=${BIN_DIR:-$HOME/.local/share/dixie/bin}
JOBS=${JOBS:-$(nproc 2>/dev/null || sysctl -n hw.ncpu)}
EXE=; WIN=0; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=.exe; WIN=1 ;; esac
sha256() { if command -v sha256sum >/dev/null; then sha256sum < "$1"; else shasum -a 256 < "$1"; fi | cut -d' ' -f1; }

mkdir -p "$SRC"
tarball=$SRC/ffmpeg-$VER.tar.xz
if [ ! -f "$tarball" ] || [ "$(sha256 "$tarball")" != "$SHA" ]; then
  curl -fsSL --retry 3 -o "$tarball.part" "https://ffmpeg.org/releases/ffmpeg-$VER.tar.xz"
  got=$(sha256 "$tarball.part")
  [ "$got" = "$SHA" ] || { rm -f "$tarball.part"; echo "ffmpeg-$VER.tar.xz: sha256 $got, expected $SHA" >&2; exit 1; }
  mv "$tarball.part" "$tarball"
fi
rm -rf "$SRC/ffmpeg-$VER"
tar -xJf "$tarball" -C "$SRC"
cd "$SRC/ffmpeg-$VER"

ARGS=(--disable-doc --disable-ffplay --disable-network --disable-autodetect --disable-debug
      --enable-static --disable-shared --enable-pic --pkg-config-flags=--static)
case "$(uname -m)" in
  x86_64|amd64) command -v nasm >/dev/null || ARGS+=(--disable-x86asm) ;;
esac
[ "$WIN" = 1 ] && ARGS+=(--target-os=mingw32 --extra-ldflags=-static)
[ "$(uname -s)" = Linux ] && ARGS+=(--extra-ldflags="-static-libgcc")
if [ "$(uname -s)" = Darwin ]; then
  # MACOSX_DEPLOYMENT_TARGET (CI sets 12.0) as an explicit flag too, so every object agrees
  t=${MACOSX_DEPLOYMENT_TARGET:-12.0}
  ARGS+=(--extra-cflags="-mmacosx-version-min=$t" --extra-ldflags="-mmacosx-version-min=$t")
fi

./configure "${ARGS[@]}" ${FFMPEG_ARGS:-}
make -j "$JOBS"

mkdir -p "$BIN_DIR"
install -m 755 "ffmpeg$EXE" "$BIN_DIR/ffmpeg$EXE"
install -m 755 "ffprobe$EXE" "$BIN_DIR/ffprobe$EXE"
"$BIN_DIR/ffmpeg$EXE" -hide_banner -buildconf > "$BIN_DIR/ffmpeg-buildconf.txt"
"$BIN_DIR/ffmpeg$EXE" -version | head -1
grep -q -- '--enable-gpl' "$BIN_DIR/ffmpeg-buildconf.txt" && { echo "GPL build: refusing" >&2; exit 1; }
"$BIN_DIR/ffmpeg$EXE" -hide_banner -L | grep -q 'Lesser General Public License' || { echo "not an LGPL build" >&2; exit 1; }
[ "${KEEP_BUILD:-0}" = 1 ] || { cd "$SRC"; rm -rf "$SRC/ffmpeg-$VER"; }
echo "ffmpeg: $BIN_DIR/ffmpeg$EXE"
