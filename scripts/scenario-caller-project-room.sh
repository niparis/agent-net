#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
GOMODCACHE=$($go_cmd env GOMODCACHE)
export GOMODCACHE
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'step: start a worker for the caller project while h1 is full and h2 has room\n'
"$go_cmd" test ./internal/gateway -run '^TestCallerProjectStartUsesMachineWithRoom$' -v
printf 'errors seen: none\n'
