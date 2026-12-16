#!/bin/sh
# Proof for agent_messages_find: detail full carries the whole body, and a
# message read by id names both parties with their current session names.
# Each step runs one named test against the in-memory fake daemon, with fixed
# times, home and locale. It never touches the real setup.
set -eu
export LC_ALL=C LANG=C TZ=UTC
a=$(dirname "$0")
cd "$a/.."
go_cmd=$(command -v go)
export GOMODCACHE=$("$go_cmd" env GOMODCACHE)
export GOCACHE=$("$go_cmd" env GOCACHE)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/messages-find-proof.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'step: list one message without detail, then with detail full, then over max_bytes\n'
"$go_cmd" test ./internal/mcpserver -run '^TestMessagesFindFullDetailReturnsWholeBody$' -count=1 -v
printf 'step: read the message by id after its sender was renamed\n'
"$go_cmd" test ./internal/mcpserver -run '^TestMessageReadNamesUseCurrentSessionNames$' -count=1 -v
printf 'errors seen: none\n'
