#!/bin/sh
# Install the pinned Rust toolchain into $REPO_BOT_TOOLS_DIR/rust.
# REPO_BOT_TOOL_VERSION and REPO_BOT_TOOLS_DIR are supplied by the installer.
set -eu

cd /
root="${REPO_BOT_TOOL_DIR:?}"
export RUSTUP_HOME="$root/rustup"
export CARGO_HOME="$root/cargo"
mkdir -p "$RUSTUP_HOME" "$CARGO_HOME"

installer="$(mktemp)"
trap 'rm -f "$installer"' EXIT
curl --proto '=https' --tlsv1.2 -fsSL https://sh.rustup.rs -o "$installer"
sh "$installer" -y --no-modify-path --profile minimal \
	--default-toolchain "${REPO_BOT_TOOL_VERSION:?}" \
	--component rustfmt --component clippy
