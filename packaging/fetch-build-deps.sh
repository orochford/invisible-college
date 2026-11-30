#!/usr/bin/env bash
# Fetch the installer build ingredients (the Postgres bundle and the helper binaries) for package.yml.
#
#   packaging/fetch-build-deps.sh DEST NAME:DIR [NAME:DIR ...]
#
# Each NAME (pgsql-<target>, helpers-<target>, helpers-windows-amd64-vulkan) ends up extracted in DEST/DIR with
# the same layout actions/download-artifact gives an artifact.
#
# By default NAME comes from the GitHub Release $BUILD_DEPS (a prerelease used only as storage, see
# docs/packaging.md): asset NAME.zip, checked against that release's SHA256SUMS.txt. Every asset must be there.
#
# Override: PG_RUN_OVERRIDE (for pgsql-*) or HELPERS_RUN_OVERRIDE (for helpers-*) names a run of postgres.yml or
# helpers.yml whose artifact is taken instead. A helpers artifact missing from such a run is a warning (older
# runs have no Vulkan build), a missing pgsql artifact an error.
#
# Needs gh with GH_TOKEN (and GH_REPO outside a checkout), unzip (or 7z, or python3), sha256sum or shasum.
set -euo pipefail

DEST=${1:?usage: fetch-build-deps.sh DEST NAME:DIR...}; shift
[ $# -gt 0 ] || { echo "usage: fetch-build-deps.sh DEST NAME:DIR..." >&2; exit 2; }
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

sha() { (sha256sum "$1" 2>/dev/null || shasum -a 256 "$1") | cut -c1-64; }
extract() { # zip dir
	if command -v unzip >/dev/null; then unzip -q -o "$1" -d "$2"
	elif command -v 7z >/dev/null; then 7z x -y -bd "-o$2" "$1" >/dev/null
	else python3 -I -m zipfile -e "$1" "$2"; fi # no executable bits: the workflows install with explicit modes
}

SUMS=""
for spec in "$@"; do
	name=${spec%%:*}; dir=$DEST/${spec#*:}
	case $name in pgsql-*) run=${PG_RUN_OVERRIDE:-} ;; *) run=${HELPERS_RUN_OVERRIDE:-} ;; esac
	mkdir -p "$dir"
	if [ -n "$run" ]; then
		echo "$name: artifact of run $run"
		if ! gh run download "$run" -n "$name" -D "$dir"; then
			case $name in
			pgsql-*) echo "::error::no $name artifact in run $run" >&2; exit 1 ;;
			*) echo "::warning::no $name artifact in run $run: the build goes on without it"; rm -rf "$dir"; continue ;;
			esac
		fi
	else
		: "${BUILD_DEPS:?set BUILD_DEPS to the build-deps release tag}"
		if [ -z "$SUMS" ]; then
			gh release download "$BUILD_DEPS" -p SHA256SUMS.txt -D "$TMP"
			SUMS=$TMP/SHA256SUMS.txt
		fi
		echo "$name: release $BUILD_DEPS"
		gh release download "$BUILD_DEPS" -p "$name.zip" -D "$TMP"
		want=$(awk -v f="$name.zip" '$2 == f || $2 == "*" f { print $1 }' "$SUMS")
		got=$(sha "$TMP/$name.zip")
		[ -n "$want" ] || { echo "::error::$name.zip is not in SHA256SUMS.txt of $BUILD_DEPS" >&2; exit 1; }
		[ "$want" = "$got" ] || { echo "::error::$name.zip: sha256 $got, want $want" >&2; exit 1; }
		extract "$TMP/$name.zip" "$dir"
		rm -f "$TMP/$name.zip"
	fi
	echo "  -> $dir: $(find "$dir" -type f | wc -l) files"
done
