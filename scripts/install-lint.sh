#!/usr/bin/env bash
set -euo pipefail

version=2.11.4
if [[ "$(build/bin/golangci-lint version 2>/dev/null)" == *"version $version "* ]]; then
  exit 0
fi
archive="golangci-lint-$version-$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "https://github.com/golangci/golangci-lint/releases/download/v$version/$archive.tar.gz" -o "$tmp/$archive.tar.gz"
if command -v sha256sum >/dev/null; then verify=(sha256sum -c -); else verify=(shasum -a 256 -c -); fi
(cd "$tmp" && grep -F "  $archive.tar.gz" - | "${verify[@]}") <<'SUMS'
c900d4048db75d1edfd550fd11cf6a9b3008e7caa8e119fcddbc700412d63e60  golangci-lint-2.11.4-darwin-amd64.tar.gz
02db2a2dae8b26812e53b0688a6f617e3ef1f489790e829ea22862cf76945675  golangci-lint-2.11.4-darwin-arm64.tar.gz
200c5b7503f67b59a6743ccf32133026c174e272b930ee79aa2aa6f37aca7ef1  golangci-lint-2.11.4-linux-amd64.tar.gz
3bcfa2e6f3d32b2bf5cd75eaa876447507025e0303698633f722a05331988db4  golangci-lint-2.11.4-linux-arm64.tar.gz
SUMS
tar -xzf "$tmp/$archive.tar.gz" -C "$tmp" "$archive/golangci-lint"
mkdir -p build/bin
install -m 755 "$tmp/$archive/golangci-lint" build/bin/golangci-lint
