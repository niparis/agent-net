#!/bin/sh
# Render the project card from a legacy graph without the removed rule section.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT HUP INT TERM
export AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state"
export AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
export AGENT_NET_PROOF_DIR="$work/frames"
go test ./internal/tui -run '^TestProjectRulesRemovedProofScenario$' -count=1
for size in 80x24 120x34; do
 cat "$work/frames/project-rules-removed-$size.txt"
done
