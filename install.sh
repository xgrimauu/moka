#!/bin/sh
set -eu

REPO="${JA_REPO:-xgrimauu/ja}"
INSTALL_DIR="${JA_INSTALL_DIR:-${HOME}/.local/bin}"

require_cmd() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "ja install error: required command '$1' is not installed" >&2
        exit 1
    fi
}

require_cmd curl
require_cmd tar
require_cmd uname
require_cmd awk
require_cmd mktemp
require_cmd install

OS_RAW="$(uname -s)"
case "$OS_RAW" in
    Darwin) OS="darwin" ;;
    Linux)  OS="linux" ;;
    *)
        echo "ja install error: unsupported operating system '${OS_RAW}'" >&2
        exit 1
        ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
    arm64|aarch64) ARCH="arm64" ;;
    x86_64|amd64)  ARCH="amd64" ;;
    *)
        echo "ja install error: unsupported CPU architecture '${ARCH_RAW}'" >&2
        exit 1
        ;;
esac

if [ -n "${JA_VERSION:-}" ]; then
    TAG="${JA_VERSION}"
else
    LATEST_URL="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
    case "$LATEST_URL" in
        */releases/tag/*)
            TAG="${LATEST_URL##*/releases/tag/}"
            ;;
        *)
            echo "ja install error: could not resolve latest release tag for ${REPO}." >&2
            echo "Make sure a public GitHub release exists, or set JA_VERSION=vX.Y.Z." >&2
            exit 1
            ;;
    esac
fi

case "$TAG" in
    v*) VERSION="${TAG#v}" ;;
    *)  VERSION="${TAG}"; TAG="v${TAG}" ;;
esac

ARCHIVE="ja_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMPDIR_JA="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_JA"' EXIT INT TERM

echo "Downloading ja ${TAG} for ${OS}/${ARCH}..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR_JA}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR_JA}/checksums.txt"

EXPECTED="$(awk -v file="${ARCHIVE}" '{ sub(/^\*/, "", $2); if ($2 == file) print $1 }' "${TMPDIR_JA}/checksums.txt")"
if [ -z "$EXPECTED" ]; then
    echo "ja install error: checksum for ${ARCHIVE} not found in checksums.txt" >&2
    exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL="$(sha256sum "${TMPDIR_JA}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
    ACTUAL="$(shasum -a 256 "${TMPDIR_JA}/${ARCHIVE}" | awk '{ print $1 }')"
else
    echo "ja install error: neither sha256sum nor shasum is installed" >&2
    exit 1
fi

if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "ja install error: SHA-256 mismatch for ${ARCHIVE}" >&2
    echo "  expected: ${EXPECTED}" >&2
    echo "  actual:   ${ACTUAL}" >&2
    exit 1
fi

tar -C "${TMPDIR_JA}" -xzf "${TMPDIR_JA}/${ARCHIVE}" ja
mkdir -p "${INSTALL_DIR}"
rm -f "${INSTALL_DIR}/ja"
install -m 755 "${TMPDIR_JA}/ja" "${INSTALL_DIR}/ja"

echo "Installed $("${INSTALL_DIR}/ja" version) to ${INSTALL_DIR}/ja"

case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
        echo ""
        echo "Add ${INSTALL_DIR} to your PATH:"
        echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
        ;;
esac
