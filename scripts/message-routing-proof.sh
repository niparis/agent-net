#!/usr/bin/env bash
# Show gateway send receipts and destinations using isolated test stores.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
proof_tmp="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-routing-proof.XXXXXX")"
trap 'rm -rf "$proof_tmp"' EXIT
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf '%s\n' 'steps: send cross-repo FYI and request; send to resuming and queued workers'
go test ./internal/gateway -v -run '^(TestLeadRouteOutsideAndCrew|TestMessageToResumingWorkerHasNoEndedNotice|TestMessageToQueuedWorkerHasNoEndedNotice)$'
