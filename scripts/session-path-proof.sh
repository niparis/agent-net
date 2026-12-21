#!/bin/sh
# Check session environments and orphan cleanup with fake harnesses and processes.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC COLUMNS=120 LINES=34
. scripts/gotmpdir.sh
gotmp_export
GOPATH=${GOPATH:-$(go env GOPATH)}
GOMODCACHE=${GOMODCACHE:-$(go env GOMODCACHE)}
export GOPATH GOMODCACHE
root="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-path-proof.XXXXXX")"
trap 'rm -rf "$root"' EXIT
export HOME="$root/home" AGENT_NET_CONFIG_DIR="$root/config" AGENT_NET_STATE_DIR="$root/state"
export AGENT_NET_SOCKET="$root/socket" AGENT_NET_GATEWAY_DATA="$root/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$root/claude"
mkdir -p "$HOME" "$AGENT_NET_CONFIG_DIR" "$AGENT_NET_STATE_DIR" "$AGENT_NET_GATEWAY_DATA" "$AGENT_NET_CLAUDE_SESSIONS_DIR"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'scenario: session environments and orphan cleanup, 120x34, locale C\n'
go test ./internal/daemon -run '^(TestAgySessionPATHScenario|TestSessionStartClaude|TestSweepStopsOnlyOldMarkedSessionOrphans|TestExitedSessionRecordsOrphanCleanupEnd|TestSessionResumeExitedClaudeSession|TestSweepRechecksSessionEndBeforeEscalation|TestSessionProcessMarkerTracksEndAndResume)$' -count=1 -v
