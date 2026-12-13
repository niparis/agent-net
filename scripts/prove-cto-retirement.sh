#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
printf 'build: %s\n' "$(git rev-parse HEAD)"
export LC_ALL=C TZ=UTC TERM=xterm-256color
proof_dir=$(mktemp -d)
trap 'rm -rf "$proof_dir"' EXIT
export AGENT_NET_CONFIG_DIR="$proof_dir/config" AGENT_NET_STATE_DIR="$proof_dir/state" AGENT_NET_SOCKET="$proof_dir/socket" AGENT_NET_GATEWAY_DATA="$proof_dir/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_dir/claude"
go test ./internal/tui -run '^TestCTORetiredWindowScene$' -v
