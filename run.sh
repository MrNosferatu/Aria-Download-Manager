#!/usr/bin/env bash
# Start Aria Download Manager from this checkout: ./bin/aria-download-manager,
# built first with Go when it is missing or older than the sources.
set -euo pipefail

cd "$(dirname "$(readlink -f "$0")")"
BIN=bin/aria-download-manager

if command -v go >/dev/null 2>&1 &&
   { [[ ! -x $BIN ]] || [[ -n "$(find cmd internal go.mod go.sum -newer "$BIN" -print -quit)" ]]; }; then
  echo "building $BIN" >&2
  mkdir -p bin
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$BIN" ./cmd/aria-download-manager
fi
if [[ ! -x $BIN ]]; then
  echo "$BIN is missing: run ./install.sh (or install Go and run this again)." >&2
  exit 1
fi

if [[ ! -f config.yaml ]]; then
  echo "config.yaml not found — creating it from config.example.yaml"
  cp config.example.yaml config.yaml
fi

if ! command -v aria2c >/dev/null 2>&1; then
  echo "warning: aria2c is not in PATH. Install it first:" >&2
  echo "  Arch:   sudo pacman -S aria2" >&2
  echo "  Debian: sudo apt install aria2" >&2
fi

if ! command -v qbittorrent-nox >/dev/null 2>&1; then
  echo "note: qbittorrent-nox is not installed, so torrents go to aria2c" >&2
  echo "      (no real per-file priorities). Install it for those." >&2
fi

exec "$BIN" "$@"
