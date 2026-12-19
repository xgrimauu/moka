#!/bin/sh
set -eu

REPO="${MOKA_REPO:-xgrimauu/moka}"
INSTALL_DIR="${MOKA_INSTALL_DIR:-${HOME}/.local/bin}"

require_cmd() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "moka install error: required command '$1' is not installed" >&2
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
        echo "moka install error: unsupported operating system '${OS_RAW}'" >&2
        exit 1
        ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
    arm64|aarch64) ARCH="arm64" ;;
    x86_64|amd64)  ARCH="amd64" ;;
    *)
        echo "moka install error: unsupported CPU architecture '${ARCH_RAW}'" >&2
        exit 1
        ;;
esac

if [ -n "${MOKA_VERSION:-}" ]; then
    TAG="${MOKA_VERSION}"
else
    LATEST_URL="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
    case "$LATEST_URL" in
        */releases/tag/*)
            TAG="${LATEST_URL##*/releases/tag/}"
            ;;
        *)
            echo "moka install error: could not resolve latest release tag for ${REPO}." >&2
            echo "Make sure a public GitHub release exists, or set MOKA_VERSION=vX.Y.Z." >&2
            exit 1
            ;;
    esac
fi

case "$TAG" in
    v*) VERSION="${TAG#v}" ;;
    *)  VERSION="${TAG}"; TAG="v${TAG}" ;;
esac

ARCHIVE="moka_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMPDIR_MOKA="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_MOKA"; if [ -n "${STAGED_BIN:-}" ]; then rm -f "$STAGED_BIN"; fi' EXIT
STAGED_BIN=""
trap 'exit 1' INT TERM

echo "Downloading moka ${TAG} for ${OS}/${ARCH}..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR_MOKA}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR_MOKA}/checksums.txt"

EXPECTED="$(awk -v file="${ARCHIVE}" '{ sub(/^\*/, "", $2); if ($2 == file) print $1 }' "${TMPDIR_MOKA}/checksums.txt")"
if [ -z "$EXPECTED" ]; then
    echo "moka install error: checksum for ${ARCHIVE} not found in checksums.txt" >&2
    exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL="$(sha256sum "${TMPDIR_MOKA}/${ARCHIVE}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
    ACTUAL="$(shasum -a 256 "${TMPDIR_MOKA}/${ARCHIVE}" | awk '{ print $1 }')"
else
    echo "moka install error: neither sha256sum nor shasum is installed" >&2
    exit 1
fi

if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "moka install error: SHA-256 mismatch for ${ARCHIVE}" >&2
    echo "  expected: ${EXPECTED}" >&2
    echo "  actual:   ${ACTUAL}" >&2
    exit 1
fi

tar -C "${TMPDIR_MOKA}" -xzf "${TMPDIR_MOKA}/${ARCHIVE}" moka
mkdir -p "${INSTALL_DIR}"
STAGED_BIN="$(mktemp "${INSTALL_DIR}/.moka.XXXXXX")"
install -m 755 "${TMPDIR_MOKA}/moka" "$STAGED_BIN"
case "$TAG" in
    v0.4.0) ;; # The old release predates setup.
    *) "$STAGED_BIN" setup >/dev/null ;;
esac
mv -f "$STAGED_BIN" "${INSTALL_DIR}/moka"
STAGED_BIN=""

echo "Installed $("${INSTALL_DIR}/moka" version) to ${INSTALL_DIR}/moka"

case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
        echo ""
        echo "Add ${INSTALL_DIR} to your PATH:"
        echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
        ;;
esac
