#!/bin/bash
# Anvil's bootstrap installer. The guided experience lives in `anvil deploy`.
set -euo pipefail

VERSION="${ANVIL_VERSION:-latest}"
REPO="BSVanon/Anvil"
INSTALL_DIR=/opt/anvil
CONFIG_FILE=/etc/anvil/node-a.toml
if [ -n "${ANVIL_INSTALL_TEST_ROOT:-}" ]; then
  CONFIG_FILE="$ANVIL_INSTALL_TEST_ROOT/etc/anvil/node-a.toml"
  INSTALL_DIR="${ANVIL_INSTALL_DIR:-$ANVIL_INSTALL_TEST_ROOT/opt/anvil}"
fi

if [ -z "${ANVIL_INSTALL_TEST_ROOT:-}" ] && [ "$(id -u)" -ne 0 ]; then
  echo "Error: run with sudo or as root" >&2
  exit 1
fi

if [ -f "$CONFIG_FILE" ]; then
  if [ ! -x "$INSTALL_DIR/anvil" ]; then
    echo "Error: $CONFIG_FILE exists, but $INSTALL_DIR/anvil is missing or not executable." >&2
    echo "Restore the installed binary, then run: sudo $INSTALL_DIR/anvil upgrade" >&2
    exit 1
  fi
  "$INSTALL_DIR/anvil" upgrade
  exit $?
fi

ARCH=$(uname -m)
case "$ARCH" in
  x86_64) BINARY=anvil-linux-amd64 ;;
  aarch64) BINARY=anvil-linux-arm64 ;;
  *) echo "Error: unsupported architecture (need x86_64 or aarch64)" >&2; exit 1 ;;
esac

if ! command -v sha256sum >/dev/null 2>&1; then
  echo "Error: sha256sum required for binary verification" >&2
  exit 1
fi

TMPBIN=$(mktemp "${TMPDIR:-/tmp}/anvil-install.XXXXXX")
TMPCHK=
trap 'rm -f "$TMPBIN"; [ -z "$TMPCHK" ] || rm -f "$TMPCHK"' EXIT
TMPCHK=$(mktemp "${TMPDIR:-/tmp}/anvil-checksums.XXXXXX")
chmod 600 "$TMPBIN" "$TMPCHK"

download() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$1" -o "$2"
  elif command -v wget >/dev/null 2>&1; then
    wget -q "$1" -O "$2"
  else
    echo "Error: curl or wget required" >&2
    exit 1
  fi
}

resolve_latest() {
  local final
  if command -v curl >/dev/null 2>&1; then
    final=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") || return 1
  elif command -v wget >/dev/null 2>&1; then
    final=$(wget -q --server-response --spider "https://github.com/$REPO/releases/latest" 2>&1 | awk '/Location:/{url=$2} END{sub("\\r$", "", url); print url}') || return 1
  else
    return 1
  fi
  case "$final" in
    */releases/tag/*) printf '%s\n' "${final##*/}" ;;
    *) return 1 ;;
  esac
}

if [ "$VERSION" = latest ]; then
  if ! TAG=$(resolve_latest) || [ -z "$TAG" ]; then
    echo "Error: could not resolve the latest Anvil release tag; aborting." >&2
    exit 1
  fi
else
  TAG=$VERSION
fi
BASE="https://github.com/$REPO/releases/download/$TAG"

echo "  Downloading binary for $ARCH..."
download "$BASE/$BINARY" "$TMPBIN"
download "$BASE/checksums.txt" "$TMPCHK"
EXPECTED=$(awk -v name="$BINARY" '$2 == name || $2 == "*" name { print $1; exit }' "$TMPCHK")
if [ -z "$EXPECTED" ]; then
  echo "Error: no checksum for $BINARY in checksums.txt" >&2
  exit 1
fi
ACTUAL=$(sha256sum "$TMPBIN" | awk '{print $1}')
if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "Error: SHA-256 mismatch; aborting." >&2
  exit 1
fi
chmod 755 "$TMPBIN"
echo "    ✓ SHA256 verified: ${ACTUAL:0:16}..."

if "$TMPBIN" deploy --guided "$@"; then
  STATUS=0
else
  STATUS=$?
fi
exit "$STATUS"
