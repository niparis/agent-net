#!/bin/sh
# Shows the task delivered to a lead whose session ID contains quotes.
set -eu
export LC_ALL=C LANG=C TZ=UTC
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
GOMODCACHE=$($go_cmd env GOMODCACHE)
export GOMODCACHE
tmp=$(mktemp -d "${TMPDIR:-/tmp}/scenario.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf '\nstep: submit a merger-owned change, then dispatch to the lead with a quoted session ID\n'
"$go_cmd" test ./internal/gateway -run '^TestMergerLeadWithQuotedSessionIDGetsTask$' -count=1 -v
printf '\nerrors seen: none\n'
