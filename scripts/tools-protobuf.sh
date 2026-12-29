#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
case "$(go env GOHOSTOS)-$(go env GOHOSTARCH)" in
  darwin-*) platform=osx-universal_binary ;;
  linux-amd64) platform=linux-x86_64 ;;
  linux-arm64) platform=linux-aarch_64 ;;
  *) echo "Unsupported protoc platform" >&2; exit 1 ;;
esac

archive="protoc-21.12-$platform.zip"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "https://github.com/protocolbuffers/protobuf/releases/download/v21.12/$archive" -o "$tmp/$archive"
if command -v sha256sum >/dev/null; then verify=(sha256sum -c -); else verify=(shasum -a 256 -c -); fi
(cd "$tmp" && grep -F "  $archive" - | "${verify[@]}") <<'SUMS'
3a4c1e5f2516c639d3079b1586e703fc7bcfa2136d58bda24d1d54f949c315e8  protoc-21.12-linux-x86_64.zip
2dd17f75d66a682640b136e31848da9fb2eefe68d55303baf8b32617374f6711  protoc-21.12-linux-aarch_64.zip
1acab3d1f774d120d5a38bccb78fd379d35226b254dc258978bc45593478ca4c  protoc-21.12-osx-universal_binary.zip
SUMS
unzip -oq "$tmp/$archive" 'bin/protoc' 'include/*' -d build
export GOBIN="$PWD/build/bin"
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.28.1
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.2.0
