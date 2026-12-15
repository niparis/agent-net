#!/bin/sh
set -eu
export LC_ALL=C LANG=C TZ=UTC
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
go_mod_cache=$("$go_cmd" env GOMODCACHE)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/worker-start-link-proof.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
export GOMODCACHE="$go_mod_cache"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'scenario: worker start survives gateway restart during difficulty judge\n'
if ! "$go_cmd" test ./internal/daemon -run '^(TestAcceptedWorkerStartRetriesWhenGatewayReconnects|TestAcceptedWorkerStartReportsWhenGatewayStaysDown)$' -count=1 -v >"$tmp/test.log" 2>&1; then
	cat "$tmp/test.log"
	exit 1
fi
sed -n '/step: /p; /--- PASS:/p' "$tmp/test.log"
printf 'errors seen: none\n'
