#!/bin/bash
set -e

# rr installer script
# Downloads and installs the latest release of rr (Road Runner CLI)
# Usage: curl -sSL https://raw.githubusercontent.com/rileyhilliard/rr/main/scripts/install.sh | bash
#
# The download is checked against the release's checksums.txt, and nothing is
# installed unless it matches.
#
# Environment:
#   RR_INSTALL_DIR  Directory to install rr into (default: /usr/local/bin).
#                   Created if it's missing and you have permission. sudo is
#                   used only when it exists and you can't write to it.

REPO="rileyhilliard/rr"
INSTALL_DIR="${RR_INSTALL_DIR:-/usr/local/bin}"

# Detect OS
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  darwin|linux)
    ;;
  *)
    echo "Error: Unsupported operating system: $OS"
    echo "Supported: darwin (macOS), linux"
    exit 1
    ;;
esac

# Detect architecture
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64)
    ARCH="amd64"
    ;;
  aarch64|arm64)
    ARCH="arm64"
    ;;
  *)
    echo "Error: Unsupported architecture: $ARCH"
    echo "Supported: amd64 (x86_64), arm64 (aarch64)"
    exit 1
    ;;
esac

echo "Detecting system: ${OS}/${ARCH}"

# Find a SHA-256 tool: Linux has sha256sum, and macOS has shasum
if command -v sha256sum >/dev/null 2>&1; then
  SHA256=(sha256sum)
elif command -v shasum >/dev/null 2>&1; then
  SHA256=(shasum -a 256)
else
  echo "Error: sha256sum or shasum is needed to verify the download"
  echo "Install one of them (coreutils has sha256sum) and try again"
  exit 1
fi

# Create a missing install directory as the current user. sudo is only for a
# directory that already exists, so a missing one that needs root is an error.
if [ ! -d "$INSTALL_DIR" ] && ! mkdir -p "$INSTALL_DIR"; then
  echo "Error: Could not create ${INSTALL_DIR}"
  echo "Create it, then run the installer again:"
  echo "  sudo mkdir -p \"${INSTALL_DIR}\""
  echo "Or install to a directory you can write to, by ending the command with:"
  echo "  | RR_INSTALL_DIR=~/.local/bin bash"
  exit 1
fi

# Get latest version from GitHub API
echo "Fetching latest release..."
VERSION=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | grep '"tag_name":' | cut -d'"' -f4)

if [ -z "$VERSION" ]; then
  echo "Error: Could not fetch latest version from GitHub"
  echo "Check your internet connection or try again later"
  exit 1
fi

echo "Latest version: ${VERSION}"

# Construct download URL
FILENAME="rr_${OS}_${ARCH}.tar.gz"
RELEASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
URL="${RELEASE_URL}/${FILENAME}"
CHECKSUMS_URL="${RELEASE_URL}/checksums.txt"

echo "Downloading ${URL}..."

# Create temp directory for download. STAGED is the new rr while it's being
# written to the install directory, and SUDO is the prefix for writing there.
STAGED=""
SUDO=()
TMP_DIR=$(mktemp -d)
cleanup() {
  rm -rf "$TMP_DIR"
  if [ -n "$STAGED" ]; then
    "${SUDO[@]}" rm -f "$STAGED"
  fi
}
trap cleanup EXIT

# Download the archive and the release's checksums
if ! curl -fsSL "$URL" -o "${TMP_DIR}/${FILENAME}"; then
  echo "Error: Failed to download ${URL}"
  exit 1
fi

if ! curl -fsSL "$CHECKSUMS_URL" -o "${TMP_DIR}/checksums.txt"; then
  echo "Error: Failed to download ${CHECKSUMS_URL}"
  echo "Nothing was installed, because the download can't be verified"
  exit 1
fi

# Verify the archive before anything reads it
EXPECTED=$(awk -v name="$FILENAME" '$2 == name { print $1; exit }' "${TMP_DIR}/checksums.txt")
if [ -z "$EXPECTED" ]; then
  echo "Error: checksums.txt has no entry for ${FILENAME}"
  echo "Nothing was installed, because the download can't be verified"
  exit 1
fi

ACTUAL=$("${SHA256[@]}" < "${TMP_DIR}/${FILENAME}" | cut -d' ' -f1)
if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "Error: ${FILENAME} doesn't match its checksum, so nothing was installed"
  echo "  expected: ${EXPECTED}"
  echo "  actual:   ${ACTUAL}"
  exit 1
fi

if ! tar xzf "${TMP_DIR}/${FILENAME}" -C "$TMP_DIR"; then
  echo "Error: Failed to extract archive"
  exit 1
fi

# Find the binary (could be at root or in a subdirectory)
BINARY=$(find "$TMP_DIR" -name "rr" -type f | head -1)
if [ -z "$BINARY" ]; then
  echo "Error: Could not find rr binary in archive"
  exit 1
fi

# Install to destination
echo "Installing to ${INSTALL_DIR}/rr..."
if [ ! -w "$INSTALL_DIR" ]; then
  echo "Requesting sudo to install to ${INSTALL_DIR}..."
  SUDO=(sudo)
fi

install_failed() {
  echo "Error: Could not install rr to ${INSTALL_DIR}"
  echo "Check its permissions and free disk space, then try again"
  exit 1
}

# Write a complete copy next to rr, then rename it into place. The download is
# often on another filesystem, where mv would delete the old rr and then copy.
STAGED=$("${SUDO[@]}" mktemp "${INSTALL_DIR}/.rr-install.XXXXXX") || install_failed
"${SUDO[@]}" cp "$BINARY" "$STAGED" || install_failed
if [ ${#SUDO[@]} -gt 0 ]; then
  # By number, because root's group is called wheel on macOS
  "${SUDO[@]}" chown 0:0 "$STAGED" || install_failed
fi
"${SUDO[@]}" chmod 755 "$STAGED" || install_failed
"${SUDO[@]}" mv -f "$STAGED" "${INSTALL_DIR}/rr" || install_failed
STAGED=""

echo ""
echo "Successfully installed rr ${VERSION}"
"${INSTALL_DIR}/rr" version
echo ""
case ":${PATH}:" in
  *":${INSTALL_DIR%/}:"* | *":${INSTALL_DIR%/}/:"*)
    echo "Run 'rr --help' to get started"
    ;;
  *)
    echo "${INSTALL_DIR} isn't on your PATH. Add it to your shell's startup file:"
    echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac
