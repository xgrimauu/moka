#!/bin/sh
# Run from the repository root after building the Java worker.
set -eu
version="${1:?expected a version without the v prefix}"
mkdir -p dist
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

for target in ${2:-darwin/arm64 darwin/amd64 linux/amd64 linux/arm64}; do
    os="${target%/*}"
    arch="${target#*/}"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -C cli -trimpath \
        -ldflags "-s -w -X main.mokaVersion=$version" -o "$stage/moka" .
    COPYFILE_DISABLE=1 tar -czf "dist/moka_${version}_${os}_${arch}.tar.gz" -C "$stage" moka
done

cd dist
if command -v sha256sum >/dev/null; then
    sha256sum "moka_${version}_"*.tar.gz > checksums.txt
else
    shasum -a 256 "moka_${version}_"*.tar.gz > checksums.txt
fi
cat checksums.txt
