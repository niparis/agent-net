#!/usr/bin/env bash
# Show the session read and terminal list for a lead and a member in one repo.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
proof_tmp="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-loop-proof.XXXXXX")"
trap 'rm -rf "$proof_tmp"' EXIT
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude"
mkdir -p "$HOME"
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)" AGENT_NET_PROOF_DIR="$proof_tmp/frames"
printf 'build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf '%s\n' 'step: find both sessions with full detail; the lead has a loop and the member does not'
go test ./internal/gateway -v -run '^TestLoopViewStaysWithRepoLeadSession$'
printf '%s\n' 'step: open the session list at each fixed terminal size; sample data and UTC are fixed'
go test ./internal/tui -v -run '^TestLoopSessionProofScenario$'
for frame in "$AGENT_NET_PROOF_DIR"/*.txt; do cat "$frame"; done
printf '%s\n' 'errors seen: none'
