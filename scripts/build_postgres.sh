#!/usr/bin/env bash
# Build a relocatable PostgreSQL 16 + pgvector tree for the packaged app (Linux and macOS, from source).
# Windows: scripts/build_postgres_windows.ps1 (EDB binaries + pgvector built with MSVC).
#
#   OUT=dist scripts/build_postgres.sh      # -> dist/pgsql/{bin,lib,share,licenses,BUILDINFO.txt}
#
# The tree works from any directory (also one with spaces in its path): Postgres finds share/ and lib/ relative
# to bin/ by itself; libpq is found through $ORIGIN/../lib (Linux RPATH) or @loader_path (macOS install names,
# every Mach-O re-signed ad hoc afterwards, as arm64 runs no unsigned or modified code).
# The configure is minimal (the defaults leave out OpenSSL, LDAP, GSSAPI, lz4, zstd, libxml, PL languages beyond
# plpgsql; ICU, readline and NLS are turned off); zlib
# (pg_dump -Fc compression) is the system's (libz.so.1 / /usr/lib/libz.1.dylib).
# Only bin/ programs the app uses are kept. Build intermediates live in $WORK (a temp dir, deleted).
set -euo pipefail

PG_VERSION=${PG_VERSION:-16.16}
PG_SHA256=${PG_SHA256:-9d5cd8633043b75740d5d59749c6b7365e6aeb53c47098b1a5e80bb18f87881a}
PGVECTOR_TAG=${PGVECTOR_TAG:-v0.8.7}
OUT=${OUT:-$PWD/dist}
JOBS=${JOBS:-$(nproc 2>/dev/null || sysctl -n hw.ncpu)}
KEEP_BIN="postgres initdb pg_ctl psql pg_dump pg_restore pg_isready"

mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
PREFIX=$OUT/pgsql            # contains "pgsql": configure then uses share/ and lib/ without a postgresql/ subdir
rm -rf "$PREFIX"
WORK=${WORK:-$(mktemp -d)}
trap '[ "${KEEP_BUILD:-0}" = 1 ] || rm -rf "$WORK"' EXIT
OS=$(uname -s)
sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

if [ "$OS" = Darwin ]; then
  export MACOSX_DEPLOYMENT_TARGET=${MACOSX_DEPLOYMENT_TARGET:-12.0}
  # no Homebrew headers or libraries may leak into the build
  export PATH=/usr/bin:/bin:/usr/sbin:/sbin
fi

cd "$WORK"
PG_URL=https://ftp.postgresql.org/pub/source/v$PG_VERSION/postgresql-$PG_VERSION.tar.bz2
curl -fsSL --retry 3 -o pg.tar.bz2 "$PG_URL"
got=$(sha256 pg.tar.bz2)
[ "$got" = "$PG_SHA256" ] || { echo "postgresql-$PG_VERSION.tar.bz2: sha256 $got, expected $PG_SHA256" >&2; exit 1; }
tar xjf pg.tar.bz2
CONF=(--prefix="$PREFIX" --without-icu --without-readline --disable-nls --disable-rpath --disable-debug)
(cd postgresql-$PG_VERSION && ./configure "${CONF[@]}" CFLAGS="-O2" >configure.log && make -s -j"$JOBS" >/dev/null && make -s install >/dev/null)

git clone -q --depth 1 --branch "$PGVECTOR_TAG" https://github.com/pgvector/pgvector
PGV_COMMIT=$(git -C pgvector rev-parse HEAD)
(cd pgvector && make -s PG_CONFIG="$PREFIX/bin/pg_config" OPTFLAGS="" && make -s PG_CONFIG="$PREFIX/bin/pg_config" OPTFLAGS="" install)

# trim: only the programs the app runs, no headers, static libs, pgxs or pkg-config files, no docs
for f in "$PREFIX"/bin/*; do
  case " $KEEP_BIN " in *" $(basename "$f") "*) ;; *) rm -f "$f" ;; esac
done
rm -rf "$PREFIX/include" "$PREFIX/lib/pgxs" "$PREFIX/lib/pkgconfig" "$PREFIX/share/doc" "$PREFIX/share/man"
rm -f "$PREFIX"/lib/*.a

# relocatable library references
if [ "$OS" = Linux ]; then
  command -v patchelf >/dev/null || { echo "patchelf is required" >&2; exit 1; }
  for f in "$PREFIX"/bin/* "$PREFIX"/lib/*.so*; do
    [ -L "$f" ] && continue
    file -b "$f" | grep -q ELF || continue
    patchelf --set-rpath '$ORIGIN/../lib' "$f"
    strip --strip-unneeded "$f" 2>/dev/null || true
  done
  # every library resolves, and no RUNPATH names the build directory ($ORIGIN resolves into it here, that's fine)
  bad=$(for f in "$PREFIX"/bin/* "$PREFIX"/lib/*.so*; do [ -L "$f" ] || { ldd "$f" | grep "not found" || true;
        readelf -d "$f" | grep -E "R(UN)?PATH" | grep -v 'ORIGIN' || true; }; done)
  [ -z "$bad" ] || { echo "unresolved or absolute libraries: $bad" >&2; exit 1; }
else
  machos=()
  for f in "$PREFIX"/bin/* "$PREFIX"/lib/*.dylib "$PREFIX"/lib/*.so; do
    [ -e "$f" ] && [ ! -L "$f" ] && file -b "$f" | grep -q Mach-O && machos+=("$f")
  done
  for f in "${machos[@]}"; do
    case "$f" in "$PREFIX"/lib/*.dylib) install_name_tool -id "@rpath/$(basename "$f")" "$f" ;; esac
    for dep in $(otool -L "$f" | tail -n +2 | awk '{print $1}' | grep "^$PREFIX/lib/" || true); do
      if [ "$(dirname "$f")" = "$PREFIX/bin" ]; then
        install_name_tool -change "$dep" "@loader_path/../lib/$(basename "$dep")" "$f"
      else
        install_name_tool -change "$dep" "@loader_path/$(basename "$dep")" "$f"
      fi
    done
    strip -x "$f" 2>/dev/null || true
    codesign -f -s - "$f"
  done
  bad=$(for f in "${machos[@]}"; do otool -L "$f" | tail -n +2 | awk '{print $1}' |
        grep -vE '^(/usr/lib/|/System/|@loader_path/|@rpath/)' || true; done)
  [ -z "$bad" ] || { echo "library references outside the system or the tree: $bad" >&2; exit 1; }
fi

mkdir -p "$PREFIX/licenses"
cp "postgresql-$PG_VERSION/COPYRIGHT" "$PREFIX/licenses/PostgreSQL-COPYRIGHT.txt"
cp pgvector/LICENSE "$PREFIX/licenses/pgvector-LICENSE.txt"
cat >"$PREFIX/BUILDINFO.txt" <<EOF
PostgreSQL $PG_VERSION + pgvector ${PGVECTOR_TAG#v}, built from source on $(uname -sm) ($(date -u +%Y-%m-%dT%H:%M:%SZ))
postgresql: $PG_URL
  sha256 $PG_SHA256
pgvector: https://github.com/pgvector/pgvector tag $PGVECTOR_TAG commit $PGV_COMMIT (OPTFLAGS="" : portable, no -march=native)
configure: ${CONF[*]/--prefix=*/--prefix=<pgsql>}
${MACOSX_DEPLOYMENT_TARGET:+MACOSX_DEPLOYMENT_TARGET=$MACOSX_DEPLOYMENT_TARGET}
cc: $(cc --version 2>&1 | head -1)
bin: $KEEP_BIN
licences: licenses/PostgreSQL-COPYRIGHT.txt (PostgreSQL Licence), licenses/pgvector-LICENSE.txt (PostgreSQL Licence)
EOF
echo "pgsql: $PREFIX ($(du -sh "$PREFIX" | cut -f1))"
