#!/bin/sh
# Builds the provider for one or all systems into dist/, in the folders that Terraform looks in.
# Usage: ./build.sh VERSION [OS_ARCH ...]
set -eu
cd "$(dirname "$0")"
version=${1:?"the version is missing, such as 2.0.0"}
shift
[ $# -gt 0 ] || set -- linux_amd64 linux_arm64 darwin_arm64 windows_amd64
for target in "$@"; do
  os=${target%_*} arch=${target#*_} end=
  [ "$os" = windows ] && end=.exe
  out="dist/terraform.local/dcraft/dcraft/$version/$target"
  mkdir -p "$out"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$out/terraform-provider-dcraft_v$version$end" .
  echo "$out"
done
