#!/bin/sh
# Each step uses an independent temporary socket or an in-memory daemon log.
set -eu
export LC_ALL=C LANG=C TZ=UTC
a=$(dirname "$0")
cd "$a/.."
go_cmd=$(command -v go)
export GOMODCACHE=$("$go_cmd" env GOMODCACHE)
export GOCACHE=$("$go_cmd" env GOCACHE)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/hello-scenario.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'step: open daemon log, interleave two refused clients and one accepted client\n'
"$go_cmd" test ./internal/daemon -run '^TestMCPHelloInterleavedRefusals$' -count=1 -v
printf 'step: connect a permanently refused MCP process\n'
"$go_cmd" test ./internal/mcpserver -run '^(TestReconnectStopsPermanentRefusal|TestWatchStopsPermanentRefusal)$' -count=1 -v
printf 'step: connect before session discovery completes, then accept hello\n'
"$go_cmd" test ./internal/mcpserver -run '^TestReconnectTransientRefusalConnects$' -count=1 -v
printf 'errors seen: only the expected test refusals\n'
