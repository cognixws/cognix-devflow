#!/bin/sh
# Runs this machine's prebuilt Dev flow engine, or builds one with Go once
# (cached by version) when no prebuilt binary matches.
set -eu
# Setup commands do not use the extension's Host API or page credentials.
without_credentials() (
  unset PICODE_EXT_TOKEN PICODE_EXT_PROXY_SECRET
  "$@"
)
here=$(cd "$(without_credentials dirname "$0")" && pwd)
os=$(without_credentials uname -s | without_credentials tr 'A-Z' 'a-z')
arch=$(without_credentials uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; esac
bin="$here/flow-$os-$arch"
if [ -x "$bin" ]; then exec "$bin" "$@"; fi
version=$(without_credentials cat "$here/../VERSION" 2>/dev/null || echo dev)
cache="${XDG_CACHE_HOME:-$HOME/.cache}/picode-devflow/$version"
if [ ! -x "$cache/flow" ]; then
  if ! command -v go >/dev/null 2>&1; then
    echo "Dev flow: no prebuilt engine for $os-$arch and no Go to build one" >&2
    exit 127
  fi
  without_credentials mkdir -p "$cache"
  (cd "$here/.." && without_credentials go build -trimpath -o "$cache/flow" ./cmd/flow) >&2
fi
exec "$cache/flow" "$@"
