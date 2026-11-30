#!/usr/bin/env bash
# Sign and publish a draft release that package.yml made for a tag:  packaging/publish-release.sh vX.Y.Z
#
#  1. downloads the draft's installers and SHA256SUMS.txt and checks every hash;
#  2. signs latest.json with the release key (dixie update sign), on this machine only: the key is passed by
#     path and never read, printed or uploaded by this script;
#  3. uploads latest.json, publishes the draft as the latest release (not a pre-release);
#  4. fetches releases/latest/download/latest.json and runs `dixie update check --json` against it, as an
#     installed 0.0.0 build would, to prove the published feed verifies with the compiled-in keys.
#
# Env: DIXIE_RELEASE_KEY (default ~/.config/dixie/release-keys/release-2026-12.key), DIXIE (a dixie binary;
# default: built from this checkout), REPO (default orochford/invisible-college).
# Exit codes: 0 published and verified; 1 a check failed (nothing published if it failed before step 3);
# 2 usage.
set -euo pipefail

TAG=${1:-}
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "usage: $0 vX.Y.Z" >&2; exit 2; }
VERSION=${TAG#v}
REPO=${REPO:-orochford/invisible-college}
KEY=${DIXIE_RELEASE_KEY:-$HOME/.config/dixie/release-keys/release-2026-12.key}
ASSETS=(InvisibleCollection-Setup-windows-amd64.exe InvisibleCollection-macos-arm64.dmg InvisibleCollection-macos-amd64.dmg)
BASE="https://github.com/$REPO/releases/download/$TAG"
PAGE="https://github.com/$REPO/releases/tag/$TAG"
FEED="https://github.com/$REPO/releases/latest/download/latest.json"
HERE=$(cd "$(dirname "$0")/.." && pwd)

die() { echo "publish-release: $*" >&2; exit 1; }
[ -f "$KEY" ] || die "no key file at $KEY (set DIXIE_RELEASE_KEY)"
command -v gh >/dev/null || die "gh is not installed"

# the feed URL the app checks must be the one we verify against
grep -qF "\"$FEED\"" "$HERE/internal/update/check.go" || die "internal/update/check.go's DefaultFeed is not $FEED"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/publish-$TAG.XXXXXX")
trap 'rm -rf "$WORK"' EXIT

if [ -z "${DIXIE:-}" ]; then
  echo "== building dixie from $HERE"
  DIXIE="$WORK/dixie"
  (cd "$HERE" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=0.0.0" -o "$DIXIE" ./cmd/dixie) || die "go build failed"
fi

echo "== the draft"
state=$(gh release view "$TAG" -R "$REPO" --json isDraft,isPrerelease -q '"\(.isDraft) \(.isPrerelease)"') || die "no release $TAG on $REPO"
[ "$state" = "true false" ] || die "$TAG is not a non-prerelease draft (isDraft isPrerelease = $state)"

echo "== downloading the installers and SHA256SUMS.txt"
mkdir "$WORK/dl"
pats=(-p SHA256SUMS.txt); for a in "${ASSETS[@]}"; do pats+=(-p "$a"); done
gh release download "$TAG" -R "$REPO" -D "$WORK/dl" "${pats[@]}" || die "download failed"
for a in "${ASSETS[@]}"; do
  [ -f "$WORK/dl/$a" ] || die "the draft has no $a"
  grep -qE "^[0-9a-f]{64}  $a\$" "$WORK/dl/SHA256SUMS.txt" || die "SHA256SUMS.txt has no line for $a"
done
(cd "$WORK/dl" && sha256sum --strict -c SHA256SUMS.txt) || die "a hash does not match SHA256SUMS.txt"

echo "== signing latest.json ($VERSION)"
"$DIXIE" update sign --key "$KEY" --version "$VERSION" --base-url "$BASE" \
  --asset "windows-amd64=$WORK/dl/InvisibleCollection-Setup-windows-amd64.exe" \
  --asset "darwin-arm64=$WORK/dl/InvisibleCollection-macos-arm64.dmg" \
  --asset "darwin-amd64=$WORK/dl/InvisibleCollection-macos-amd64.dmg" \
  --notes "$PAGE" --page "$PAGE" --out "$WORK/latest.json" | tee "$WORK/sign.txt" || die "signing failed"
grep -q "is not among this build's trusted keys" "$WORK/sign.txt" && die "the key is not one the app trusts"

echo "== checking the feed locally before anything is published"
check() { # check FEED: a 0.0.0 build on each platform must be offered VERSION, its asset under BASE
  local plat
  for plat in windows-amd64 darwin-arm64 darwin-amd64; do
    rm -rf "$WORK/home"
    DIXIE_HOME="$WORK/home" "$DIXIE" update check --json --feed "$1" --platform "$plat" > "$WORK/check.json" ||
      { cat "$WORK/check.json" >&2; return 1; }
    python3 -I - "$WORK/check.json" "$VERSION" "$BASE" <<'PY' || return 1
import json, sys
r = json.load(open(sys.argv[1]))["check"]
ver, base = sys.argv[2], sys.argv[3]
if r.get("latest") != ver:
    sys.exit(f"feed says {r.get('latest')}, want {ver}")
if not r.get("available") or not r.get("asset", {}).get("url", "").startswith(base + "/"):
    sys.exit(f"{r['platform']}: no {ver} asset under {base}: {r}")
print(f"ok: {r['feed']} offers {ver} to {r['platform']}: {r['asset']['url']}")
PY
  done
}
python3 -I -m http.server 18798 --bind 127.0.0.1 --directory "$WORK" >/dev/null 2>&1 & SRV=$!
trap 'kill $SRV 2>/dev/null || true; rm -rf "$WORK"' EXIT
sleep 1
check "http://127.0.0.1:18798/latest.json" || die "the signed feed does not verify locally"
kill $SRV 2>/dev/null || true

echo "== uploading latest.json and publishing $TAG"
gh release upload "$TAG" -R "$REPO" "$WORK/latest.json" --clobber || die "upload failed"
gh release edit "$TAG" -R "$REPO" --draft=false --prerelease=false --latest || die "publishing failed"

echo "== verifying the published feed: $FEED"
ok=
for i in 1 2 3 4 5 6 7 8 9 10; do
  if check "$FEED"; then ok=1; break; fi
  echo "  not yet ($i/10); retrying in 15 s"; sleep 15
done
[ -n "$ok" ] || die "$TAG is published, but $FEED does not verify: look at it now"
for a in "${ASSETS[@]}"; do
  code=$(curl -sIL -o /dev/null -w '%{http_code}' "https://github.com/$REPO/releases/latest/download/$a")
  [ "$code" = 200 ] || die "releases/latest/download/$a answers HTTP $code"
done
echo "published $TAG: $PAGE"
