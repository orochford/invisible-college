#!/usr/bin/env bash
# Put a starter pack into a bundle (package.yml): packaging/starter.sh DEST_DIR
# With STARTER_URL unset, nothing happens: the installers ship without a pack. With it, STARTER_SHA256 must be
# set too; the zip is downloaded, checked and copied to DEST_DIR, where the setup wizard finds it.
set -euo pipefail
DEST=${1:?usage: starter.sh DEST_DIR}
if [ -z "${STARTER_URL:-}" ]; then echo "no starter pack (STARTER_URL is empty)"; exit 0; fi
[ -n "${STARTER_SHA256:-}" ] || { echo "STARTER_URL without STARTER_SHA256" >&2; exit 1; }
name=$(basename "${STARTER_URL%%\?*}")
case "$name" in *.zip) ;; *) echo "the starter pack must be a .zip: $name" >&2; exit 1 ;; esac
tmp=$(mktemp -d)
curl -fsSL --retry 3 -o "$tmp/$name" "$STARTER_URL"
if command -v sha256sum >/dev/null; then sum=$(sha256sum "$tmp/$name" | cut -d' ' -f1); else sum=$(shasum -a 256 "$tmp/$name" | cut -d' ' -f1); fi
[ "$sum" = "$STARTER_SHA256" ] || { echo "starter pack sha256 $sum, want $STARTER_SHA256" >&2; exit 1; }
mkdir -p "$DEST"
mv "$tmp/$name" "$DEST/$name"
rm -rf "$tmp"
echo "starter pack: $DEST/$name ($(wc -c < "$DEST/$name" | tr -d ' ') bytes, sha256 $sum)"
