#!/bin/sh
# Install the pinned Go toolchain into $REPO_BOT_TOOLS_DIR/go.
# REPO_BOT_TOOL_VERSION and REPO_BOT_TOOLS_DIR are supplied by the installer.
set -eu

cd /
root="${REPO_BOT_TOOL_DIR:?}"
machine="$(uname -m)"
case "$machine" in
	x86_64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*)
		echo "unsupported architecture: $machine" >&2
		exit 1
		;;
esac

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
archive="$tmp/go.tar.gz"
curl -fsSL "https://go.dev/dl/go${REPO_BOT_TOOL_VERSION:?}.linux-${arch}.tar.gz" -o "$archive"
tar -xzf "$archive" -C "$tmp"
rm -rf "$root"
mv "$tmp/go" "$root"
