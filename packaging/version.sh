#!/usr/bin/env bash
# The build's version, as KEY=VALUE lines for $GITHUB_ENV (package.yml):
#   a pushed tag vX.Y.Z[-pre]  -> VERSION=X.Y.Z[-pre]  SHORT_VERSION=X.Y.Z  GO_VERSION=X.Y.Z[-pre]
#   anything else (dispatch, branch pushes) -> VERSION=0.1.0-dev.N  SHORT_VERSION=0.1.0  GO_VERSION=0.1.0-dev.N+sha7
# VERSION goes to the Windows installer and Info.plist's CFBundleVersion, SHORT_VERSION to CFBundleShortVersionString,
# GO_VERSION to dixie's -X main.version (the tray shows and compares dixie's).
set -euo pipefail
ref=${GITHUB_REF:-}
if [[ "$ref" == refs/tags/v* ]]; then
  v=${ref#refs/tags/v}
  if ! [[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    echo "tag v$v is not vMAJOR.MINOR.PATCH[-PRE]" >&2; exit 1
  fi
  echo "VERSION=$v"; echo "SHORT_VERSION=${v%%-*}"; echo "GO_VERSION=$v"
else
  n=${GITHUB_RUN_NUMBER:?}; sha=${GITHUB_SHA:?}
  echo "VERSION=0.1.0-dev.$n"; echo "SHORT_VERSION=0.1.0"; echo "GO_VERSION=0.1.0-dev.$n+${sha::7}"
fi
