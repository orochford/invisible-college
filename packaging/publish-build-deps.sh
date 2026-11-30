#!/usr/bin/env bash
# Store the installer build ingredients of green postgres.yml / helpers.yml runs in a GitHub Release, so that
# packaging does not depend on run artifacts (which expire, and vanish with their run).
#
#   packaging/publish-build-deps.sh TAG PG_RUN HELPERS_RUN [WORKDIR]
#
# TAG, e.g. build-deps-2026-11-30, becomes a PRERELEASE (never "latest": releases/latest stays the app). Each
# artifact is uploaded as NAME.zip whose contents are exactly the artifact's files (unzip into a directory gives
# what actions/download-artifact gives), plus SHA256SUMS.txt. The artifacts are fetched one at a time and deleted
# after upload. An existing TAG is refused unless FORCE=1 (assets are then replaced).
# Afterwards set BUILD_DEPS in .github/workflows/package.yml to TAG.
#
# Needs gh (logged in, with write access), python3, sha256sum or shasum. Run from the repository checkout.
set -euo pipefail

TAG=${1:?usage: publish-build-deps.sh TAG PG_RUN HELPERS_RUN [WORKDIR]}
PG_RUN=${2:?pg run id}; HELPERS_RUN=${3:?helpers run id}
WORK=${4:-$(mktemp -d)}
mkdir -p "$WORK"; WORK=$(cd "$WORK" && pwd)
HERE=$(cd "$(dirname "$0")" && pwd)

sha() { (sha256sum "$1" 2>/dev/null || shasum -a 256 "$1") | cut -c1-64; }

names() { gh api "repos/{owner}/{repo}/actions/runs/$1/artifacts" -q '.artifacts[] | select(.expired | not) | .name' | sort; }
PG_NAMES=$(names "$PG_RUN" | grep '^pgsql-' || true)
HELPERS_NAMES=$(names "$HELPERS_RUN" | grep '^helpers-' || true)
[ -n "$PG_NAMES" ] || { echo "no pgsql-* artifacts in run $PG_RUN" >&2; exit 1; }
[ -n "$HELPERS_NAMES" ] || { echo "no helpers-* artifacts in run $HELPERS_RUN" >&2; exit 1; }

if gh release view "$TAG" >/dev/null 2>&1; then
	[ "${FORCE:-}" = 1 ] || { echo "release $TAG exists (FORCE=1 replaces its assets)" >&2; exit 1; }
else
	notes="Build ingredients for the installers (.github/workflows/package.yml), not an app release.

- Postgres bundles: run $PG_RUN of postgres.yml
- Helper binaries: run $HELPERS_RUN of helpers.yml

Each NAME.zip holds the files of the workflow artifact NAME; SHA256SUMS.txt has their checksums."
	gh release create "$TAG" --prerelease --latest=false --title "Build ingredients ${TAG#build-deps-} (not an app release)" --notes "$notes"
fi

: > "$WORK/SHA256SUMS.txt"
for spec in $(for n in $PG_NAMES; do echo "$PG_RUN:$n"; done; for n in $HELPERS_NAMES; do echo "$HELPERS_RUN:$n"; done); do
	run=${spec%%:*}; name=${spec#*:}
	d=$WORK/$name
	rm -rf "$d" "$WORK/$name.zip"; mkdir -p "$d"
	echo "== $name (run $run)"
	gh run download "$run" -n "$name" -D "$d"
	python3 -I "$HERE/zipdir.py" "$d" "$WORK/$name.zip"
	echo "$(sha "$WORK/$name.zip")  $name.zip" | tee -a "$WORK/SHA256SUMS.txt"
	gh release upload "$TAG" "$WORK/$name.zip" --clobber
	rm -rf "$d" "$WORK/$name.zip"
done
gh release upload "$TAG" "$WORK/SHA256SUMS.txt" --clobber
gh release view "$TAG" --json tagName,isPrerelease,assets -q '.tagName, .isPrerelease, (.assets[] | "\(.name) \(.size)")'
echo "releases/latest: $(gh api 'repos/{owner}/{repo}/releases/latest' -q .tag_name)"
