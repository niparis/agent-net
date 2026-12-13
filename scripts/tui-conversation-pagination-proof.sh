#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
proof_root=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-tui-proof.XXXXXX")
trap 'rm -rf "$proof_root"' EXIT HUP INT TERM
mkdir -p "$proof_root/home" "$proof_root/config" "$proof_root/state" "$proof_root/gateway" "$proof_root/claude-sessions"
go_path=$(go env GOPATH)
module_cache=$(go env GOMODCACHE)
build_cache=$(go env GOCACHE)

cd "$root"
commit=$(git rev-parse --short HEAD)
printf 'build: commit %s\n' "$commit"
printf "scenario: go test -count=1 -v -run '^(TestConversationPaginationFrames|TestFilteredMessageListLoadsOlderPages)$' ./internal/tui\n"
HOME="$proof_root/home" \
GOPATH="$go_path" \
GOMODCACHE="$module_cache" \
GOCACHE="$build_cache" \
AGENT_NET_CONFIG_DIR="$proof_root/config" \
AGENT_NET_STATE_DIR="$proof_root/state" \
AGENT_NET_SOCKET="$proof_root/agent-net.sock" \
AGENT_NET_GATEWAY_DATA="$proof_root/gateway" \
AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_root/claude-sessions" \
go test -count=1 -v -run '^(TestConversationPaginationFrames|TestFilteredMessageListLoadsOlderPages)$' ./internal/tui
printf 'errors seen: none\n'
