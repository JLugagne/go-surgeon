#!/bin/sh
set -e

REPO="JLugagne/go-surgeon"
BINARY="go-surgeon"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"

os() {
  case "$(uname -s)" in
    Linux)  echo "linux" ;;
    Darwin) echo "darwin" ;;
    *)      echo "unsupported OS: $(uname -s)" >&2; exit 1 ;;
  esac
}

arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
  esac
}

latest_version() {
  curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
    | grep '"tag_name"' \
    | sed -E 's/.*"tag_name": *"([^"]+)".*/\1/'
}

VERSION="${VERSION:-$(latest_version)}"
OS="$(os)"
ARCH="$(arch)"
TARBALL="${BINARY}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/${REPO}/releases/download/${VERSION}/${TARBALL}"
CHECKSUMS_URL="https://github.com/${REPO}/releases/download/${VERSION}/checksums.txt"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "Installing ${BINARY} ${VERSION} (${OS}/${ARCH})..."
curl -fsSL "$URL" -o "${TMP}/${TARBALL}"
curl -fsSL "$CHECKSUMS_URL" -o "${TMP}/checksums.txt"

expected="$(awk -v file="$TARBALL" '{name=$2; sub(/^\*/, "", name)} name == file {print $1; exit}' "${TMP}/checksums.txt" | tr '[:upper:]' '[:lower:]')"
if [ -z "$expected" ]; then
  echo "checksum entry for ${TARBALL} not found in checksums.txt" >&2
  exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
  actual="$(sha256sum "${TMP}/${TARBALL}" | awk '{print $1}' | tr '[:upper:]' '[:lower:]')"
elif command -v shasum >/dev/null 2>&1; then
  actual="$(shasum -a 256 "${TMP}/${TARBALL}" | awk '{print $1}' | tr '[:upper:]' '[:lower:]')"
else
  echo "no SHA-256 tool found (need sha256sum or shasum)" >&2
  exit 1
fi
if [ "$actual" != "$expected" ]; then
  echo "checksum mismatch for ${TARBALL}: expected ${expected}, got ${actual}" >&2
  exit 1
fi

tar -xzf "${TMP}/${TARBALL}" -C "$TMP"

mkdir -p "$INSTALL_DIR"
install -m 0755 "${TMP}/${BINARY}" "${INSTALL_DIR}/${BINARY}"

echo "Installed ${INSTALL_DIR}/${BINARY}"
"${INSTALL_DIR}/${BINARY}" --version
