#!/bin/sh
# Render the Graph with an agent node at 80x24 and 120x34, after the legacy
# architect kind was removed: the card says agent, n does nothing on it, and n
# opens the session form on a component.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
work="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-proof.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM
export AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state"
export AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
export AGENT_NET_PROOF_DIR="$work/frames"
go test ./internal/tui -run '^TestAgentKindProofScenario$' -count=1
for size in 80x24 120x34; do
  for frame in open refused component; do
    cat "$work/frames/agent-kind-$frame-$size.txt"
  done
done
