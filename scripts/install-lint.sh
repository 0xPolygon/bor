#!/usr/bin/env bash
set -euo pipefail

version=2.15.0
if [[ "$(build/bin/golangci-lint version 2>/dev/null)" == *"version $version "* ]]; then
  exit 0
fi
archive="golangci-lint-$version-$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "https://github.com/golangci/golangci-lint/releases/download/v$version/$archive.tar.gz" -o "$tmp/$archive.tar.gz"
if command -v sha256sum >/dev/null; then verify=(sha256sum -c -); else verify=(shasum -a 256 -c -); fi
(cd "$tmp" && grep -F "  $archive.tar.gz" - | "${verify[@]}") <<'SUMS'
767b899a28285e88ded2823d5dcc4bc5ef681173eb2d80f029a7b17ee4ece3b8  golangci-lint-2.15.0-darwin-amd64.tar.gz
d1e409481a8ca846c4bc97e781eb5cb1bd5c23353a0b3977a1cbda1b1b6447d5  golangci-lint-2.15.0-darwin-arm64.tar.gz
9b7fe6a6bf6334b98decf8d86b11415ea7889afdabdd1959fdce23af2a9ebcea  golangci-lint-2.15.0-linux-amd64.tar.gz
b4d8f17068b35ee6060cc2f69a16fb48740d706fbba81661c318649c114a6998  golangci-lint-2.15.0-linux-arm64.tar.gz
SUMS
tar -xzf "$tmp/$archive.tar.gz" -C "$tmp" "$archive/golangci-lint"
mkdir -p build/bin
install -m 755 "$tmp/$archive/golangci-lint" build/bin/golangci-lint
